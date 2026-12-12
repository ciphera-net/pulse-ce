package sitereset_test

// A site reset against both databases (Phase 4 cut gate 2, §4A.13). Postgres through dbtesting
// (TEST_DATABASE_URL), ClickHouse as the write identity (eventstoretest.Install), fixtures as the admin
// login. These run in CI's chdash-equivalence step (.woodpecker/cdc-test.yml), where both exist.

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
	"github.com/ciphera/pulse-backend/internal/sitereset"
)

var analytics = []database.ResetModule{database.ResetModuleAnalytics}

// fixture is one site with a row in Postgres `events`, a pre-reset and a post-reset row in pulse.events,
// a per-day state pointer and its data rows.
type fixture struct {
	t               *testing.T
	c               *database.Client
	site            string
	pgEvent         string
	preRow, postRow string
	day             time.Time
	stateGen        uint64
}

func eventstoreCurrent(t *testing.T) *eventstore.Store {
	t.Helper()
	s := eventstore.Current()
	if s == nil {
		t.Fatal("ClickHouse is not the system of record in this test")
	}
	return s
}

func applyDaystateSchema(t *testing.T) {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping a site reset test that needs ClickHouse")
	}
	db := clickhouse.OpenDB(&clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
	})
	defer db.Close()
	if err := daystate.ApplySchema(context.Background(), db); err != nil {
		t.Fatalf("apply the per-day state schema: %v", err)
	}
}

func adminExec(t *testing.T, q string, args ...any) {
	t.Helper()
	if err := eventstoretest.Admin(t).Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func seedCH(t *testing.T, site, path string, ts time.Time, version uint64) string {
	t.Helper()
	id := uuid.NewString()
	adminExec(t, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, excluded, device_type, timestamp, _version, _deleted)
		VALUES ({id:UUID}, {s:UUID}, {sess:String}, 'pageview', {p:String}, false, 'desktop', {ts:DateTime64(6, 'UTC')}, {v:UInt64}, 0)`,
		clickhouse.Named("id", id), clickhouse.Named("s", site), clickhouse.Named("sess", uuid.NewString()),
		clickhouse.Named("p", path), clickhouse.Named("ts", ts.UTC()), clickhouse.Named("v", version))
	return id
}

// newFixture seeds a site. postVersion is the post-reset row's version: above any bound the test uses.
func newFixture(t *testing.T, c *database.Client) *fixture {
	t.Helper()
	applyDaystateSchema(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	f := &fixture{t: t, c: c, site: site.ID, day: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), stateGen: 10}
	eventstoretest.CleanupSite(t, f.site)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, table := range daystate.PhysicalTables() {
			_ = eventstoretest.Admin(t).Exec(ctx, `ALTER TABLE pulse.`+table+` DELETE WHERE site_id = {s:UUID} SETTINGS mutations_sync = 2`, clickhouse.Named("s", f.site))
		}
		_, _ = c.DB().Exec(`DELETE FROM event_deletions WHERE site_id = $1`, f.site)
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, f.site)
	})
	for _, monthsAhead := range []int{-1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition: %v", err)
		}
	}
	f.pgEvent = uuid.NewString()
	if _, err := c.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/pg', 'desktop', $4, false)`, f.pgEvent, f.site, uuid.NewString(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed postgres event: %v", err)
	}
	ts := time.Now().UTC().Add(-time.Hour)
	f.preRow = seedCH(t, f.site, "/blog/post-1", ts, 1_500_000_000_000)                                        // a CDC-era version
	f.postRow = seedCH(t, f.site, "/after", ts.Add(time.Minute), uint64(time.Now().Add(time.Hour).UnixNano())) // accepted after any bound below
	adminExec(t, `INSERT INTO pulse.ds_meta (site_id, day, generation, tz) VALUES ({s:UUID}, {d:Date}, {g:UInt64}, 'UTC')`,
		clickhouse.Named("s", f.site), clickhouse.Named("d", f.day.Format("2006-01-02")), clickhouse.Named("g", f.stateGen))
	adminExec(t, `INSERT INTO pulse.ds_total (site_id, day, generation, pageviews) VALUES ({s:UUID}, {d:Date}, {g:UInt64}, 3)`,
		clickhouse.Named("s", f.site), clickhouse.Named("d", f.day.Format("2006-01-02")), clickhouse.Named("g", f.stateGen))
	adminExec(t, `INSERT INTO pulse.ds_visit (site_id, day, generation, vkey, vmonth, session_id, visit_no, started_at, ended_at, pageviews, events, has_duration_signal, device_type)
		VALUES ({s:UUID}, {d:Date}, {g:UInt64}, 'vk', '2026-09', 'sess', 1, now64(6), now64(6), 1, 1, false, 'desktop')`,
		clickhouse.Named("s", f.site), clickhouse.Named("d", f.day.Format("2006-01-02")), clickhouse.Named("g", f.stateGen))
	return f
}

func (f *fixture) count(table string) uint64 {
	f.t.Helper()
	var n uint64
	if err := eventstoretest.Admin(f.t).QueryRow(context.Background(), `SELECT count() FROM pulse.`+table+` WHERE site_id = {s:UUID}`,
		clickhouse.Named("s", f.site)).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (f *fixture) visible(id string) bool {
	f.t.Helper()
	_, ok := eventstoretest.Path(f.t, f.site, id)
	return ok
}

func (f *fixture) pgEvents() int {
	f.t.Helper()
	var n int
	if err := f.c.DB().QueryRow(`SELECT count(*) FROM events WHERE site_id = $1`, f.site).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) records() (pending, completed int) {
	f.t.Helper()
	if err := f.c.DB().QueryRow(`SELECT count(*) FILTER (WHERE completed_at IS NULL), count(*) FILTER (WHERE completed_at IS NOT NULL)
		FROM event_deletions WHERE site_id = $1`, f.site).Scan(&pending, &completed); err != nil {
		f.t.Fatal(err)
	}
	return pending, completed
}

func (f *fixture) pending() *database.SiteResetRecord {
	f.t.Helper()
	rec, err := f.c.PendingSiteReset(context.Background(), f.site)
	if err != nil {
		f.t.Fatal(err)
	}
	return rec
}

// After phase 1: events through the bound gone, the post-reset row kept, Postgres `events` untouched,
// the pointer gone and the data rows waiting for phase 2.
func (f *fixture) assertPhaseOne(versionThrough uint64) {
	f.t.Helper()
	if f.visible(f.preRow) {
		f.t.Error("the pre-reset row is still visible after phase 1")
	}
	if !f.visible(f.postRow) {
		f.t.Error("the row accepted after the reset was deleted")
	}
	if n := f.pgEvents(); n != 1 {
		f.t.Errorf("Postgres events of the site = %d, want 1: one path per mode, ClickHouse is the system of record", n)
	}
	if n := f.count("ds_meta"); n != 0 {
		f.t.Errorf("%d state pointers left after phase 1, want 0", n)
	}
	if n := f.count("ds_total") + f.count("ds_visit"); n != 2 {
		f.t.Errorf("%d state data rows after phase 1, want 2: they go in phase 2, after the grace", n)
	}
	rec := f.pending()
	if rec == nil || rec.EventsDoneAt == nil || rec.VersionThrough != versionThrough || rec.StateGenerationThrough != f.stateGen {
		f.t.Fatalf("record after phase 1 = %+v; want phase 1 done, bound %d, fence %d", rec, versionThrough, f.stateGen)
	}
}

func (f *fixture) assertCompleted() {
	f.t.Helper()
	if n := f.count("ds_total") + f.count("ds_visit"); n != 0 {
		f.t.Errorf("%d state data rows after phase 2, want 0", n)
	}
	if !f.visible(f.postRow) {
		f.t.Error("phase 2 deleted the row accepted after the reset")
	}
	if p, done := f.records(); p != 0 || done != 1 {
		f.t.Errorf("records: %d pending, %d completed; want the reset completed", p, done)
	}
}

func resume(t *testing.T, c *database.Client, site string) sitereset.Outcome {
	t.Helper()
	out, err := sitereset.Resume(context.Background(), c, eventstoreCurrent(t), site, time.Minute)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	return out
}

// One path per call. Postgres mode is database.ResetSiteData: the Postgres events go (pulse-cdc
// carries them), ClickHouse is not touched and no record is written. ClickHouse mode never deletes from
// Postgres `events`, records first, and runs phase 1 before it answers and phase 2 after the grace.
//
// MUTATION CHECKS (11-10-2026): inverting the switch in ResetSiteData fails both subtests; dropping the
// `_version <=` bound deletes the post-reset row; dropping phase 1 from the request leaves the
// pre-reset row visible when the reset answers.
func TestResetTakesExactlyOneSystemOfRecord(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	t.Run("postgres", func(t *testing.T) {
		_ = eventstoretest.Admin(t) // skips without ClickHouse: the point is that ClickHouse stays untouched
		f := newFixture(t, c)
		if _, err := sitereset.ResetSiteData(ctx, c, f.site, analytics); err != nil {
			t.Fatalf("ResetSiteData: %v", err)
		}
		if n := f.pgEvents(); n != 0 {
			t.Errorf("Postgres events of the site = %d, want 0", n)
		}
		if !f.visible(f.preRow) || f.count("ds_meta") != 1 || f.count("ds_total") != 1 {
			t.Error("a Postgres-mode reset changed ClickHouse: pulse-cdc carries the deletes before the cut")
		}
		if p, done := f.records(); p+done != 0 {
			t.Errorf("a Postgres-mode reset wrote %d record(s); a site_reset row before the cut would delete every CDC row", p+done)
		}
	})

	t.Run("clickhouse", func(t *testing.T) {
		eventstoretest.Install(t)
		f := newFixture(t, c)
		base := time.Now()
		defer sitereset.SetClock(func() time.Time { return base })()
		if _, err := sitereset.ResetSiteData(ctx, c, f.site, analytics); err != nil {
			t.Fatalf("ResetSiteData: %v", err)
		}
		bound := uint64(base.Add(time.Second).UnixNano())
		f.assertPhaseOne(bound)

		if out := resume(t, c, f.site); out != sitereset.Waiting {
			t.Fatalf("Resume inside the grace = %v, want Waiting", out)
		}
		if n := f.count("ds_total"); n != 1 {
			t.Fatalf("phase 2 ran inside the grace (%d ds_total rows left)", n)
		}
		defer sitereset.SetClock(func() time.Time { return base.Add(sitereset.StateGrace + time.Second) })()
		if out := resume(t, c, f.site); out != sitereset.Completed {
			t.Fatalf("Resume after the grace = %v, want Completed", out)
		}
		f.assertCompleted()
	})
}

// A crash at any point after the reset's transaction committed is finished by the next holder of the
// lock: the record is pending with phase 1 not done, Resume runs it, and phase 2 follows after the grace.
//
// MUTATION CHECK (11-10-2026): marking phase 1 done in the reset's transaction (before its steps) leaves
// Resume nothing to do after a crash, and the pre-reset row stays visible.
func TestResetResumesAfterACrashAtEveryStep(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	crash := errors.New("simulated crash")
	for step := 0; step <= 5; step++ {
		t.Run(stepName(step), func(t *testing.T) {
			f := newFixture(t, c)
			base := time.Now()
			defer sitereset.SetClock(func() time.Time { return base })()
			restore := sitereset.CrashAfter(step, crash)
			_, err := sitereset.ResetSiteData(ctx, c, f.site, analytics)
			restore()
			if !errors.Is(err, sitereset.ErrPhaseOneIncomplete) || !errors.Is(err, crash) {
				t.Fatalf("ResetSiteData with a crash after step %d = %v; want ErrPhaseOneIncomplete wrapping the crash", step, err)
			}
			if rec := f.pending(); rec == nil || rec.EventsDoneAt != nil {
				t.Fatalf("after the crash the record is %+v; want it pending with phase 1 not done", rec)
			}
			if out := resume(t, c, f.site); out != sitereset.PhaseOneDone {
				t.Fatalf("Resume after the crash = %v, want PhaseOneDone", out)
			}
			f.assertPhaseOne(uint64(base.Add(time.Second).UnixNano()))
			defer sitereset.SetClock(func() time.Time { return base.Add(sitereset.StateGrace + time.Second) })()
			if out := resume(t, c, f.site); out != sitereset.Completed {
				t.Fatalf("Resume after the grace = %v, want Completed", out)
			}
			f.assertCompleted()
		})
	}
}

// Phase 2's grace is read on the reset's own clock, from the instant phase 1 finished on that clock,
// however long phase 1 took. events_done_at was stamped by the database (now()) while the grace was
// read from the package clock, so with the clock pinned a reset completed only when phase 1 ran inside
// the one-second margin the tests above allow: under a second locally, 4-6 s on a loaded CI node, where
// two of them stayed Waiting after the grace.
//
// MUTATION CHECK (11-10-2026): stamping events_done_at with the database's now() again leaves the reset
// Waiting after the grace.
func TestPhaseTwoGraceRunsOnTheResetsClock(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	f := newFixture(t, c)
	base := time.Now()
	defer sitereset.SetClock(func() time.Time { return base })()
	restore := sitereset.DelayAfter(5, 1500*time.Millisecond) // a phase 1 longer than the margin below
	_, err := sitereset.ResetSiteData(ctx, c, f.site, analytics)
	restore()
	if err != nil {
		t.Fatalf("ResetSiteData: %v", err)
	}
	rec := f.pending()
	if rec == nil || rec.EventsDoneAt == nil {
		t.Fatalf("record after phase 1 = %+v; want phase 1 done", rec)
	}
	if d := rec.EventsDoneAt.Sub(base); d.Abs() > time.Millisecond {
		t.Errorf("events_done_at is %v after the reset's clock when phase 1 finished; want that instant", d)
	}
	defer sitereset.SetClock(func() time.Time { return base.Add(sitereset.StateGrace + time.Second) })()
	if out := resume(t, c, f.site); out != sitereset.Completed {
		t.Fatalf("Resume after the grace = %v, want Completed", out)
	}
	f.assertCompleted()
}

func stepName(k int) string {
	return [...]string{"after_commit", "after_fence", "after_pointers", "after_events", "after_page_daily", "after_holds"}[k]
}

// A reset waits for the site's events lock, which a page-rule rewrite window, a retention delete, a
// whole-site delete and every per-day state build also take: past LockWait it answers busy with
// NOTHING changed (no record, Postgres untouched); within it, it runs once the holder lets go.
//
// MUTATION CHECK (11-10-2026): running the reset outside the lock fails the busy step.
func TestResetWaitsForTheSiteEventsLock(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	f := newFixture(t, c)
	if _, err := c.DB().Exec(`INSERT INTO legacy_aggregator_state (site_id, date) VALUES ($1, CURRENT_DATE - 5)`, f.site); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, f.site) })

	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- c.WithSiteEventsLock(ctx, f.site, 0, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	prev := sitereset.LockWait
	sitereset.LockWait = 300 * time.Millisecond
	_, err := sitereset.ResetSiteData(ctx, c, f.site, analytics)
	sitereset.LockWait = prev
	if !errors.Is(err, database.ErrSiteEventsBusy) {
		t.Fatalf("reset while the lock is held = %v, want ErrSiteEventsBusy", err)
	}
	var derived int
	if err := c.DB().QueryRow(`SELECT count(*) FROM legacy_aggregator_state WHERE site_id = $1`, f.site).Scan(&derived); err != nil || derived != 1 {
		t.Errorf("legacy_aggregator_state = %d (%v) after a busy reset, want 1 (nothing changed)", derived, err)
	}
	if p, done := f.records(); p+done != 0 || !f.visible(f.preRow) {
		t.Fatalf("a busy reset changed something: %d records, pre-reset row visible %v", p+done, f.visible(f.preRow))
	}

	done := make(chan error, 1)
	go func() {
		_, err := sitereset.ResetSiteData(ctx, c, f.site, analytics)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the reset finished (%v) while another holder had the site's events lock", err)
	case <-time.After(time.Second):
	}
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the reset after the lock was released: %v", err)
	}
	if f.visible(f.preRow) {
		t.Error("the pre-reset row is visible after the reset ran")
	}
}

// Phase 2 deletes again what landed at or below the bound after phase 1 (a batch in flight during the
// mask, a spool replay), and waits while the spool still holds such a batch.
//
// MUTATION CHECKS (11-10-2026): dropping the spool wait completes the reset with the batch still
// spooled; dropping phase 2's events delete leaves the late row visible.
func TestPhaseTwoWaitsForTheSpoolAndDeletesLateRows(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	f := newFixture(t, c)
	base := time.Now()
	defer sitereset.SetClock(func() time.Time { return base })()
	if _, err := sitereset.ResetSiteData(ctx, c, f.site, analytics); err != nil {
		t.Fatal(err)
	}
	bound := uint64(base.Add(time.Second).UnixNano())
	late := seedCH(t, f.site, "/late", base.Add(-30*time.Second), bound-1)
	var spoolID int64
	if err := c.DB().QueryRow(`
		INSERT INTO ingest_spool (target, format, batch_version, dedup_token, row_count, oldest_created_at, payload)
		VALUES ('events', 1, $1, 'site-reset-test', 1, now(), '\x00') RETURNING id`, int64(bound-5)).Scan(&spoolID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM ingest_spool WHERE id = $1`, spoolID) })

	defer sitereset.SetClock(func() time.Time { return base.Add(sitereset.StateGrace + time.Second) })()
	if out := resume(t, c, f.site); out != sitereset.Waiting {
		t.Fatalf("Resume with a spooled batch at or below the bound = %v, want Waiting", out)
	}
	if !f.visible(late) || f.count("ds_total") != 1 {
		t.Fatal("phase 2 ran while the spool held a batch the reset covers")
	}
	if _, err := c.DB().Exec(`DELETE FROM ingest_spool WHERE id = $1`, spoolID); err != nil {
		t.Fatal(err)
	}
	if out := resume(t, c, f.site); out != sitereset.Completed {
		t.Fatalf("Resume after the drain = %v, want Completed", out)
	}
	if f.visible(late) {
		t.Error("a row at or below the bound that landed after phase 1 survived the reset")
	}
	f.assertCompleted()
}

// A page-rule rewrite window finishes a reset a crash left before phase 1, before it reads. Otherwise
// it re-inserts the pre-reset row with its job version, above the reset's bound, and the row outlives
// the reset for good.
//
// MUTATION CHECK (11-10-2026): removing sitereset.FinishPhaseOneLocked from the rewrite's lock leaves
// the rewritten pre-reset row visible.
func TestRewriteFinishesAPendingResetFirst(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	f := newFixture(t, c)
	// The reset committed an hour ago and its process died before phase 1.
	bound := uint64(time.Now().Add(-time.Hour).UnixNano())
	if _, _, err := c.ResetSiteDataOnClickHouse(ctx, f.site, analytics, bound); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if ran, err := reprocess.Trigger(ctx, c, f.site, []pagerules.Rule{{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"}}, nil, false, 6, &now); err != nil || !ran {
		t.Fatalf("Trigger = %v, %v", ran, err)
	}
	if f.visible(f.preRow) {
		t.Fatal("the pre-reset row is visible after the rewrite: it was rewritten above the reset's bound")
	}
	if rec := f.pending(); rec == nil || rec.EventsDoneAt == nil {
		t.Fatalf("record after the rewrite = %+v; want phase 1 done by the rewrite window", rec)
	}
	if _, err := sitereset.Resume(ctx, c, eventstoreCurrent(t), f.site, time.Minute); err != nil {
		t.Fatal(err)
	}
	if f.visible(f.preRow) {
		t.Error("the pre-reset row reappeared")
	}
}
