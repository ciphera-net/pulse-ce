package journeys

// White-box tests (package journeys) for PULSE-284 / pulse-backend#992's forward-aggregator resume
// logic: run()/buildJobsForSite's use of database.GetLastCompletedFlowDate, and worker()'s per-site
// ordering. CommitFlowDay's own all-or-nothing contract and migration 225's backfill are covered in
// internal/database (journeys_atomic_test.go), where those live.

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ensureJourneyEventPartitions creates the events partitions this file's "now"-relative fixtures
// need, the same -2..0 months-ahead range discovery_test.go uses.
func ensureJourneyEventPartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

// seedJourneyPageview inserts one real pageview event, the input computeDay reads.
func seedJourneyPageview(t *testing.T, c *database.Client, siteID, sessionID, path string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, false)`,
		id, siteID, sessionID, path, ts); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// seedRawCompletedDay inserts a journey_day_state completion marker directly (bypassing
// CommitFlowDay), for fixtures that need a day to already look "done" without needing real events
// to compute it from.
func seedRawCompletedDay(t *testing.T, c *database.Client, siteID string, day time.Time, sessions int) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO journey_day_state (site_id, day, completed_at, sessions) VALUES ($1, $2::date, NOW(), $3)`,
		siteID, day.Format("2006-01-02"), sessions); err != nil {
		t.Fatalf("seed raw journey_day_state: %v", err)
	}
}

func cleanupJourneyTables(t *testing.T, c *database.Client, siteID string) {
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = $1`, siteID)
	})
}

// dayWriter is a chjourneys.Writer that records, in order, every day it is asked to write for ONE
// site ("YYYY-MM-DD"), and refuses the days in fail. Writes for any other site (run() processes
// every site with events in the shared test database) succeed and are not recorded.
type dayWriter struct {
	recordingWriter
	site string
	mu   sync.Mutex
	days []string
	fail map[string]bool
}

func (w *dayWriter) WriteDay(_ context.Context, siteID string, day time.Time, _ []database.SessionFlowRecord, _ map[database.TransitionKey]int) error {
	if siteID != w.site {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	d := day.Format("2006-01-02")
	w.days = append(w.days, d)
	if w.fail[d] {
		return fmt.Errorf("forced failure for %s", d)
	}
	return nil
}

func (w *dayWriter) written() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.days...)
}

func installDayWriter(t *testing.T, siteID string) *dayWriter {
	t.Helper()
	w := &dayWriter{site: siteID, fail: map[string]bool{}}
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })
	return w
}

// TestRunDoesNotReprocessACompletedDay: a day already marked complete — even one whose events
// would compute differently now — is never offered again. run()'s resume point starts strictly
// AFTER the last completed day, and nothing behind it is re-queued (the gap scan over the retired
// session_flows went with that table).
//
// MUTATION CHECK: changing buildJobsForSite's resume to `lastCompleted` instead of
// `lastCompleted+1` day makes this test FAIL — the completed day is written again.
func TestRunDoesNotReprocessACompletedDay(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureJourneyEventPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyTables(t, c, site.ID)

	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)

	// * Real events say this session visited two pages — but the completion marker deliberately
	// * says 7 sessions, so a reprocess would be visible as a change.
	session := uuid.New().String()
	seedJourneyPageview(t, c, site.ID, session, "/", yesterday.Add(10*time.Hour))
	seedJourneyPageview(t, c, site.ID, session, "/about", yesterday.Add(10*time.Hour+time.Minute))
	seedRawCompletedDay(t, c, site.ID, yesterday, 7)
	w := installDayWriter(t, site.ID)

	NewFlowAggregator(c, time.Hour).run(ctx)

	if got := w.written(); len(got) != 0 {
		t.Errorf("run() wrote %v for a site whose last completed day is yesterday — a completed day must not be reprocessed", got)
	}
	var sessions int
	if err := c.DB().QueryRow(`SELECT sessions FROM journey_day_state WHERE site_id=$1 AND day=$2::date`,
		site.ID, yesterday.Format("2006-01-02")).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 7 {
		t.Errorf("journey_day_state.sessions = %d, want the untouched seeded 7", sessions)
	}
}

// TestRunStopsASitesQueueAtTheFirstFailingDay (PULSE-284 round 2, pulse-backend#992): the worker
// pool used to dispatch every pending day of a site independently, with no ordering between two
// days of the SAME site, so a LATER day could complete before an EARLIER one that failed outright —
// advancing database.GetLastCompletedFlowDate's bare MAX(day) past a day that was never finished,
// with nothing able to find it again.
//
// This test forces exactly that shape within ONE run() call: a site with an EARLIER pending day
// whose store write fails and a LATER pending day for the SAME site that would otherwise succeed.
// It asserts the later day is never even ATTEMPTED in that cycle — proof of serialization, not
// merely proof the later day "didn't win a race" — and that a second run(), once the forced
// failure is lifted, retries the earlier day first and then reaches the later one, in order.
//
// MUTATION CHECK: reverting worker()/run() to a flat per-day dispatch (one shared channel of
// individual flowJobs, no per-site ordering) makes this test FAIL at the first assertion: a second
// goroutine picks up the later day independently of the first one's failure.
func TestRunStopsASitesQueueAtTheFirstFailingDay(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureJourneyEventPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyTables(t, c, site.ID)

	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)
	earlier := yesterday.AddDate(0, 0, -1)     // * forced to fail outright.
	completedBase := earlier.AddDate(0, 0, -1) // * the resume watermark before this test's run.

	seedRawCompletedDay(t, c, site.ID, completedBase, 1)
	// * Real pageviews for BOTH days, so a successful run writes each — the only thing stopping
	// * `earlier` is the forced failure, and the only thing that should stop `yesterday` is the
	// * serialization itself.
	seedJourneyPageview(t, c, site.ID, uuid.New().String(), "/", earlier.Add(10*time.Hour))
	seedJourneyPageview(t, c, site.ID, uuid.New().String(), "/", yesterday.Add(10*time.Hour))

	w := installDayWriter(t, site.ID)
	w.fail[earlier.Format("2006-01-02")] = true
	f := NewFlowAggregator(c, time.Hour)
	failuresBefore := testutil.ToFloat64(metrics.FlowDayCommitFailures)

	// * First run(): `earlier` fails; `yesterday` must NEVER be attempted.
	f.run(ctx)

	completed := func(day time.Time) bool {
		t.Helper()
		var exists bool
		if err := c.DB().QueryRow(`SELECT EXISTS(SELECT 1 FROM journey_day_state WHERE site_id = $1 AND day = $2::date)`,
			site.ID, day.Format("2006-01-02")).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		return exists
	}
	if got, want := w.written(), []string{earlier.Format("2006-01-02")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first run() wrote %v, want only %v — the later day was attempted before the earlier one finished, which is exactly the race this test exists to close", got, want)
	}
	if completed(earlier) || completed(yesterday) {
		t.Fatalf("after the failed run: earlier completed %v, yesterday completed %v; want neither", completed(earlier), completed(yesterday))
	}
	last, err := c.GetLastCompletedFlowDate(ctx, site.ID)
	if err != nil {
		t.Fatalf("GetLastCompletedFlowDate: %v", err)
	}
	if !last.Equal(completedBase) {
		t.Errorf("GetLastCompletedFlowDate after the blocked run = %v, want unchanged at %v", last, completedBase)
	}
	if got := testutil.ToFloat64(metrics.FlowDayCommitFailures) - failuresBefore; got != 1 {
		t.Errorf("FlowDayCommitFailures increased by %v, want exactly 1", got)
	}

	// * Second run(): lift the forced failure; `earlier` is retried — not skipped — and `yesterday`
	// * is THEN reached, in order.
	delete(w.fail, earlier.Format("2006-01-02"))
	f.run(ctx)

	if got, want := w.written(), []string{earlier.Format("2006-01-02"), earlier.Format("2006-01-02"), yesterday.Format("2006-01-02")}; !reflect.DeepEqual(got, want) {
		t.Errorf("writes over both runs = %v, want %v (the earlier day retried first, then the later one)", got, want)
	}
	if !completed(earlier) || !completed(yesterday) {
		t.Errorf("after the second run: earlier completed %v, yesterday completed %v; want both", completed(earlier), completed(yesterday))
	}
	last, err = c.GetLastCompletedFlowDate(ctx, site.ID)
	if err != nil {
		t.Fatalf("GetLastCompletedFlowDate after retry: %v", err)
	}
	if !last.Equal(yesterday) {
		t.Errorf("GetLastCompletedFlowDate after the second run = %v, want %v (both days now complete, in order)", last, yesterday)
	}
}

// TestBuildJobsForSiteResumesAcrossASiteLocalDSTTransition is test (e): a site's resume point,
// and the [dayStart, dayEnd) window the resumed day is computed with, are correct for a non-UTC
// site crossing a DST transition — never a UTC-shifted approximation of the site's own calendar.
// Europe/Brussels, 2026-10-25 is the same fixture date internal/database's visitor-rollup
// equivalence tests use: the EU fall-back transition (CEST->CET at 03:00->02:00), a 25-hour
// site-local day.
//
// MUTATION CHECK: computing the resumed day as `lastCompleted.AddDate(0, 0, 1)` directly (treating
// the DATE value scanned back from Postgres, UTC midnight, as if it were already a wall-clock
// instant in the site's own zone) instead of reconstructing it from Y/M/D in loc makes this test
// FAIL — the resulting dayStart lands at Oct 25 00:00 UTC (Oct 25 02:00 Brussels, CEST), not Oct 25
// 00:00 Brussels, and the exact-instant assertions below catch the difference. Verified by hand.
func TestBuildJobsForSiteResumesAcrossASiteLocalDSTTransition(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyTables(t, c, site.ID)

	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}
	beforeDST := time.Date(2026, 10, 24, 0, 0, 0, 0, loc)
	dstDay := time.Date(2026, 10, 25, 0, 0, 0, 0, loc) // * 25-hour day: CEST->CET at 03:00->02:00.
	afterDST := time.Date(2026, 10, 26, 0, 0, 0, 0, loc)

	seedRawCompletedDay(t, c, site.ID, beforeDST, 1)

	jobs, err := buildJobsForSite(ctx, c, site.ID, loc, afterDST)
	if err != nil {
		t.Fatalf("buildJobsForSite: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs = %+v, want exactly 2 (the DST day and the day after it)", jobs)
	}

	dst, after := jobs[0], jobs[1]
	if dst.dayString != "2026-10-25" || after.dayString != "2026-10-26" {
		t.Fatalf("jobs = %+v, want dayString 2026-10-25 then 2026-10-26", jobs)
	}

	if !dst.dayStart.Equal(dstDay) {
		t.Errorf("DST day dayStart = %v, want exactly %v (local midnight, not a UTC-shifted approximation)", dst.dayStart, dstDay)
	}
	if !dst.dayEnd.Equal(afterDST) {
		t.Errorf("DST day dayEnd = %v, want exactly %v", dst.dayEnd, afterDST)
	}
	if got, want := dst.dayEnd.Sub(dst.dayStart), 25*time.Hour; got != want {
		t.Errorf("DST day span = %v, want %v (the fall-back day is 25 real hours)", got, want)
	}

	if !after.dayStart.Equal(afterDST) {
		t.Errorf("day-after dayStart = %v, want exactly %v", after.dayStart, afterDST)
	}
	if got, want := after.dayEnd.Sub(after.dayStart), 24*time.Hour; got != want {
		t.Errorf("day-after span = %v, want %v (an ordinary day once DST has settled)", got, want)
	}
}
