package database

// White-box tests (package database, not database_test) for the PULSE-182 lane-F saved-funnel
// rollup+live reader (funnels_rollup_read.go) — internal because readFunnelStatsMerged and
// funnelRollupConfirmedDates are unexported. Cannot import dbtesting here (cycle — see
// funnels_day_internal_test.go's header for the full reasoning); reuses that file's
// openInternalTestClient / seedInternalSite / ensureInternalEventsPartitions /
// insertInternalFunnelPageview helpers, already in this package.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
)

// addFunnelRollupKindColumn simulates the dashboard-writer lane's (W) migration 207 revision —
// `rollup_state` gaining `kind TEXT NOT NULL DEFAULT 'dashboard'` with PRIMARY KEY
// (site_id, date, kind) — per the PULSE-182 lanes contract. Verified directly against this
// build's shared test databases (pulse_test_v2, pulse_test_visits) that this column does NOT
// exist yet as of this lane's build; funnelRollupConfirmedDates' own doc comment names this
// dependency and its fail-open behaviour when the column is absent. This helper lets the
// saved-funnel reader's DISPATCH LOGIC be verified end-to-end ahead of that migration landing,
// against the exact shape the contract specifies — it is NOT a replacement for migration 207's
// real revision, which the orchestrator must confirm matches before merging this lane in.
//
// 🔴 REGISTERS ITS OWN t.Cleanup to put rollup_state back EXACTLY as migration 207 (today's
// version, without kind) left it. Measured the hard way: the first version of this helper left
// the widened schema in place after the test finished, and every OTHER internal/aggregator test
// sharing this same physical test database then failed with "no unique or exclusion constraint
// matching the ON CONFLICT specification" — WriteRollupForDay's own `ON CONFLICT (site_id, date)`
// no longer matched anything once this ALTER had widened the primary key. A schema mutation a
// test makes to a database other tests share MUST be undone by that same test, not left for the
// next run to trip over — this is that undo.
func addFunnelRollupKindColumn(t *testing.T, c *Client) {
	t.Helper()
	var hadKindAlready bool
	if err := c.DB().QueryRow(`
		SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                WHERE table_name = 'rollup_state' AND column_name = 'kind')`).Scan(&hadKindAlready); err != nil {
		t.Fatalf("check existing kind column: %v", err)
	}
	if hadKindAlready {
		// The real migration 207 revision has landed in this database (lane
		// W's work merged ahead of this test running) — nothing to simulate
		// or clean up; use what is actually there.
		return
	}

	if _, err := c.DB().Exec(`ALTER TABLE rollup_state ADD COLUMN kind TEXT NOT NULL DEFAULT 'dashboard'`); err != nil {
		t.Fatalf("add kind column: %v", err)
	}
	if _, err := c.DB().Exec(`ALTER TABLE rollup_state DROP CONSTRAINT rollup_state_pkey`); err != nil {
		t.Fatalf("drop old PK: %v", err)
	}
	if _, err := c.DB().Exec(`ALTER TABLE rollup_state ADD PRIMARY KEY (site_id, date, kind)`); err != nil {
		t.Fatalf("add new PK: %v", err)
	}

	t.Cleanup(func() {
		if _, err := c.DB().Exec(`ALTER TABLE rollup_state DROP CONSTRAINT rollup_state_pkey`); err != nil {
			t.Errorf("cleanup: drop widened PK: %v", err)
			return
		}
		if _, err := c.DB().Exec(`ALTER TABLE rollup_state DROP COLUMN kind`); err != nil {
			t.Errorf("cleanup: drop kind column: %v", err)
			return
		}
		if _, err := c.DB().Exec(`ALTER TABLE rollup_state ADD PRIMARY KEY (site_id, date)`); err != nil {
			t.Errorf("cleanup: restore original PK: %v", err)
		}
	})
}

func markFunnelRollupConfirmed(t *testing.T, c *Client, siteID, date string) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO rollup_state (site_id, date, kind, computed_at, dirty_since)
		VALUES ($1, $2::date, 'funnels', NOW(), NULL)
		ON CONFLICT (site_id, date, kind) DO UPDATE SET computed_at = NOW(), dirty_since = NULL`,
		siteID, date,
	); err != nil {
		t.Fatalf("mark funnel rollup confirmed: %v", err)
	}
}

// insertFakeFunnelDailyRow stores one funnel_daily step for the saved-funnel readers to find.
// funnel_daily is a ClickHouse table only (pulse.funnel_daily), so the row goes into an in-memory
// stand-in for that table, installed as the readers' ClickHouse arm with CH_READ_FUNNEL_ROLLUP on
// (fakeFunnelRollupFor) — the only setting production allows with a writer installed. The real
// read is proven against ClickHouse by TestFunnelRollupCHEquivalenceAcrossDSTWindowsAndVersions.
// c is unused since then; the signature is kept for the callers.
func insertFakeFunnelDailyRow(t *testing.T, _ *Client, siteID, funnelID, date string, stepNo, reached int) {
	t.Helper()
	fakeFunnelRollupFor(t).put(FunnelDailyStoredRow{Date: date, StepNo: stepNo, Reached: int64(reached)}, siteID, funnelID)
}

// fakeFunnelRollupStore is pulse.funnel_daily in memory: every stored step, keyed (site, funnel,
// date, step).
type fakeFunnelRollupStore struct {
	mu   sync.Mutex
	rows map[[4]any]FunnelDailyStoredRow
}

// fakeFunnelRollups holds each running test's store, so a test's helpers share one.
var fakeFunnelRollups sync.Map // *testing.T -> *fakeFunnelRollupStore

// fakeFunnelRollupFor returns t's store, installing it on first use as the readers' ClickHouse arm
// with a router that sends CH_READ_FUNNEL_ROLLUP (and nothing else) to it; both are uninstalled
// when t ends.
func fakeFunnelRollupFor(t *testing.T) *fakeFunnelRollupStore {
	t.Helper()
	if s, ok := fakeFunnelRollups.Load(t); ok {
		return s.(*fakeFunnelRollupStore)
	}
	s := &fakeFunnelRollupStore{rows: map[[4]any]FunnelDailyStoredRow{}}
	fakeFunnelRollups.Store(t, s)
	SetFunnelRollupCHArm(s.read)
	SetCHReadModeResolver(&fakeCHReadResolver{modes: map[string]config.CHReadMode{CHFunnelRollupSurface: config.CHReadOn}, available: true})
	t.Cleanup(func() {
		SetFunnelRollupCHArm(nil)
		SetCHReadModeResolver(nil)
		fakeFunnelRollups.Delete(t)
	})
	return s
}

func (s *fakeFunnelRollupStore) put(r FunnelDailyStoredRow, siteID, funnelID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.FromPrev, r.FromEntry = []float64{}, []float64{}
	s.rows[[4]any{siteID, funnelID, r.Date, r.StepNo}] = r
}

func (s *fakeFunnelRollupStore) read(_ context.Context, siteID, funnelID string, dates []string, samples bool) ([]FunnelDailyStoredRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := map[string]bool{}
	for _, d := range dates {
		want[d] = true
	}
	var out []FunnelDailyStoredRow
	for k, r := range s.rows {
		if k[0] == siteID && k[1] == funnelID && want[r.Date] {
			if !samples {
				r.FromPrev, r.FromEntry = nil, nil
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// TestReadFunnelStatsMergedUsesConfirmedRollupLiveForTheRest proves readFunnelStatsMerged's core
// dispatch: a CLOSED day with a WRITER-CONFIRMED funnel_daily row is summed from STORAGE (proven
// by seeding it with a deliberately WRONG count no live computation could produce), a closed day
// with NO confirmed row is computed LIVE from real events, and "today" is ALWAYS live regardless
// of whether a confirmed (and, here, also deliberately wrong) row exists for it.
//
// MUTATION CHECK: change the `w.start.Before(today)` test in readFunnelStatsMerged to
// `!w.start.After(today)` (off-by-one: today itself becomes eligible for the rollup path) and this
// test's "today must ignore its planted fake row" assertion goes red.
func TestReadFunnelStatsMergedUsesConfirmedRollupLiveForTheRest(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	addFunnelRollupKindColumn(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "merged-reader-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	loc := time.UTC
	today := time.Date(time.Now().In(loc).Year(), time.Now().In(loc).Month(), time.Now().In(loc).Day(), 0, 0, 0, 0, loc)
	dayMinus2 := today.AddDate(0, 0, -2)
	dayMinus1 := today.AddDate(0, 0, -1)

	// dayMinus2: TWO real conversions, but marked CONFIRMED with a FAKE stored
	// count of 99 at step 1 — if the reader reads live instead of from
	// storage here, the test catches it immediately (99 is not a count any
	// live computation over 2 real entrants could produce).
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/", dayMinus2.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/pricing", dayMinus2.Add(1*time.Hour+5*time.Minute))
	insertInternalFunnelPageview(t, c, siteID, "d2-b", "/", dayMinus2.Add(2*time.Hour))
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus2.Format("2006-01-02"), 1, 99)
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus2.Format("2006-01-02"), 2, 99)
	markFunnelRollupConfirmed(t, c, siteID, dayMinus2.Format("2006-01-02"))

	// dayMinus1: real conversions, NO rollup_state row at all (never
	// backfilled) — must be computed LIVE, matching the real events.
	insertInternalFunnelPageview(t, c, siteID, "d1-a", "/", dayMinus1.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d1-a", "/pricing", dayMinus1.Add(1*time.Hour+5*time.Minute))

	// today: real conversions, PLUS a planted fake confirmed row of 99 —
	// today must NEVER be read from storage, confirmed or not.
	insertInternalFunnelPageview(t, c, siteID, "t0-a", "/", today.Add(10*time.Minute))
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, today.Format("2006-01-02"), 1, 99)
	markFunnelRollupConfirmed(t, c, siteID, today.Format("2006-01-02"))

	from := dayMinus2
	to := time.Now().In(loc) // includes today, partially elapsed — matches real caller shape

	got, err := c.readFunnelStatsMerged(ctx, siteID, funnel, from, to)
	if err != nil {
		t.Fatalf("readFunnelStatsMerged: %v", err)
	}

	// Expected: dayMinus2 contributes its FAKE 99/99 (storage), dayMinus1
	// contributes its REAL 1/1 (live), today contributes its REAL 1/0 (live
	// — the single today entrant has not reached step 2). Total: step1 =
	// 99+1+1=101, step2 = 99+1+0=100.
	if got.counts[0] != 101 {
		t.Errorf("step1 total: got %d, want 101 (99 from the confirmed fake rollup day + 1 live day-before + 1 live today)", got.counts[0])
	}
	if got.counts[1] != 100 {
		t.Errorf("step2 total: got %d, want 100 (99 from the confirmed fake rollup day + 1 live day-before + 0 live today)", got.counts[1])
	}
}

// TestReadFunnelTrendsMergedUsesConfirmedRollupLiveForTheRest is
// TestReadFunnelStatsMergedUsesConfirmedRollupLiveForTheRest's sibling for the trend reader:
// same three-day shape (a CONFIRMED closed day with a deliberately WRONG stored count, an
// UNCONFIRMED closed day computed live, and "today" always live regardless of a planted
// confirmed row), but checked PER DAY rather than summed into one range total — the shape
// GetFunnelTrends actually needs.
//
// MUTATION CHECK: change `w.start.Before(today)` to `!w.start.After(today)` (today becomes
// rollup-eligible) and this test's "today must ignore its planted fake row" assertion goes red,
// the same mutation TestReadFunnelStatsMergedUsesConfirmedRollupLiveForTheRest pins for the
// stats reader.
func TestReadFunnelTrendsMergedUsesConfirmedRollupLiveForTheRest(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	addFunnelRollupKindColumn(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "merged-trend-reader-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	loc := time.UTC
	today := time.Date(time.Now().In(loc).Year(), time.Now().In(loc).Month(), time.Now().In(loc).Day(), 0, 0, 0, 0, loc)
	dayMinus2 := today.AddDate(0, 0, -2)
	dayMinus1 := today.AddDate(0, 0, -1)

	// dayMinus2: ONE real conversion (would be 1/1 live), stored as a
	// deliberately wrong CONFIRMED 99/99 — must be read from storage.
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/", dayMinus2.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/pricing", dayMinus2.Add(1*time.Hour+5*time.Minute))
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus2.Format("2006-01-02"), 1, 99)
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus2.Format("2006-01-02"), 2, 99)
	markFunnelRollupConfirmed(t, c, siteID, dayMinus2.Format("2006-01-02"))

	// dayMinus1: real conversions, NO rollup_state row at all — must be live.
	insertInternalFunnelPageview(t, c, siteID, "d1-a", "/", dayMinus1.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d1-a", "/pricing", dayMinus1.Add(1*time.Hour+5*time.Minute))
	insertInternalFunnelPageview(t, c, siteID, "d1-b", "/", dayMinus1.Add(2*time.Hour))

	// today: real conversion, PLUS a planted fake confirmed row of 50 — must
	// never be read from storage.
	insertInternalFunnelPageview(t, c, siteID, "t0-a", "/", today.Add(10*time.Minute))
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, today.Format("2006-01-02"), 1, 50)
	markFunnelRollupConfirmed(t, c, siteID, today.Format("2006-01-02"))

	from := dayMinus2
	to := time.Now().In(loc) // includes today, partially elapsed — matches a real caller's shape

	got, err := c.readFunnelTrendsMerged(ctx, siteID, funnel, from, to)
	if err != nil {
		t.Fatalf("readFunnelTrendsMerged: %v", err)
	}

	d2 := got[dayMinus2.Format("2006-01-02")]
	if d2 == nil || d2.entered != 99 || d2.completed != 99 {
		t.Errorf("dayMinus2 = %+v, want entered=99 completed=99 (the confirmed fake rollup row, not the real 1/1)", d2)
	}
	d1 := got[dayMinus1.Format("2006-01-02")]
	if d1 == nil || d1.entered != 2 || d1.completed != 1 {
		t.Errorf("dayMinus1 = %+v, want entered=2 completed=1 (live — no rollup row exists)", d1)
	}
	t0 := got[today.Format("2006-01-02")]
	if t0 == nil || t0.entered != 1 || t0.completed != 0 {
		t.Errorf("today = %+v, want entered=1 completed=0 (live — must ignore the planted fake confirmed row of 50)", t0)
	}
}

// TestGetFunnelTrendsReadsConfirmedRollupDayFromStorage proves the dispatch wiring end-to-end
// through the PUBLIC GetFunnelTrends entry point (not just the internal reader) — a
// day-exact-boundary, unfiltered range must route through readFunnelTrendsMerged rather than
// the original unconditional whole-range chained scan.
//
// MUTATION CHECK: delete the `if funnelRangeIsRollupEligible(...)` branch in GetFunnelTrends
// (reverting to the unconditional raw scan this fix replaces) and this test goes red — the
// dayMinus3 bucket would report the REAL live count (1) instead of the planted, storage-only
// 77, because the raw scan has no notion of funnel_daily at all.
func TestGetFunnelTrendsReadsConfirmedRollupDayFromStorage(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	addFunnelRollupKindColumn(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "trend-public-dispatch-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	loc := time.UTC
	today := time.Date(time.Now().In(loc).Year(), time.Now().In(loc).Month(), time.Now().In(loc).Day(), 0, 0, 0, 0, loc)
	dayMinus3 := today.AddDate(0, 0, -3)
	dayMinus2 := today.AddDate(0, 0, -2)

	// dayMinus3: ONE real conversion, stored CONFIRMED as a deliberately wrong 77/77.
	insertInternalFunnelPageview(t, c, siteID, "d3-a", "/", dayMinus3.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d3-a", "/pricing", dayMinus3.Add(1*time.Hour+5*time.Minute))
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus3.Format("2006-01-02"), 1, 77)
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus3.Format("2006-01-02"), 2, 77)
	markFunnelRollupConfirmed(t, c, siteID, dayMinus3.Format("2006-01-02"))

	// dayMinus2: real conversions, no rollup row — live. 2 entrants, 1 completes.
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/", dayMinus2.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/pricing", dayMinus2.Add(1*time.Hour+5*time.Minute))
	insertInternalFunnelPageview(t, c, siteID, "d2-b", "/", dayMinus2.Add(2*time.Hour))

	// today: real conversion (1 entrant, 0 complete) — always live.
	insertInternalFunnelPageview(t, c, siteID, "t0-a", "/", today.Add(10*time.Minute))

	// Exact day-boundary range: from=dayMinus3's midnight, to=one microsecond
	// before tomorrow's midnight — funnelRangeIsRollupEligible's own
	// eligibility test (this is the SAME convention parseDateRange/ResolvePeriod
	// use for every whole-day period, per that function's doc).
	from := dayMinus3
	to := today.AddDate(0, 0, 1).Add(-time.Microsecond)
	if !funnelRangeIsRollupEligible(from, to, PageFilters{}) {
		t.Fatalf("fixture self-check: range must be rollup-eligible for this test to mean anything")
	}

	trends, err := c.GetFunnelTrends(ctx, funnel.ID, siteID, from, to, "day", PageFilters{})
	if err != nil {
		t.Fatalf("get funnel trends: %v", err)
	}
	if len(trends.Dates) != 4 {
		t.Fatalf("got %d buckets, want 4 (%v)", len(trends.Dates), trends.Dates)
	}
	wantEntered := []int{77, 2, 0, 1}
	for i, want := range wantEntered {
		if trends.Entered[i] != want {
			t.Errorf("bucket %s: entered %d, want %d", trends.Dates[i], trends.Entered[i], want)
		}
	}
	// Completed is the numerator of each bucket's rate, from the same source as its entrants.
	wantCompleted := []int{77, 1, 0, 0}
	if len(trends.Completed) != len(wantCompleted) {
		t.Fatalf("got %d completed buckets, want %d (%v)", len(trends.Completed), len(wantCompleted), trends.Completed)
	}
	for i, want := range wantCompleted {
		if trends.Completed[i] != want {
			t.Errorf("bucket %s: completed %d, want %d", trends.Dates[i], trends.Completed[i], want)
		}
	}
	if trends.Overall[0] == nil || *trends.Overall[0] != 100.0 {
		t.Errorf("dayMinus3 overall: got %v, want 100 (77/77 from storage)", trends.Overall[0])
	}
	if trends.Overall[1] == nil || *trends.Overall[1] != 50.0 {
		t.Errorf("dayMinus2 overall: got %v, want 50 (1/2 live)", trends.Overall[1])
	}
	if trends.Overall[2] != nil {
		t.Errorf("empty day overall: got %v, want nil", *trends.Overall[2])
	}
	if trends.Overall[3] == nil || *trends.Overall[3] != 0.0 {
		t.Errorf("today overall: got %v, want 0 (1 entrant, 0 completed, live)", trends.Overall[3])
	}
}

// TestGetFunnelTrendsWeekBucketSumsMergedDaysAcrossRollupAndLive proves the week-interval fold
// (a Go-side sum of 7 member days) still agrees when some of those member days are answered from
// funnel_daily and others live — the fold logic in GetFunnelTrends' step 4 is unchanged by this
// fix, but this is the first test to exercise it with a MIXED-source week.
func TestGetFunnelTrendsWeekBucketSumsMergedDaysAcrossRollupAndLive(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	addFunnelRollupKindColumn(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "trend-week-bucket-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	loc := time.UTC
	today := time.Date(time.Now().In(loc).Year(), time.Now().In(loc).Month(), time.Now().In(loc).Day(), 0, 0, 0, 0, loc)
	weekStart := today.AddDate(0, 0, -7) // 7 full days before today, all closed

	// Day 0 of the week: confirmed rollup, fake 10/5.
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, weekStart.Format("2006-01-02"), 1, 10)
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, weekStart.Format("2006-01-02"), 2, 5)
	markFunnelRollupConfirmed(t, c, siteID, weekStart.Format("2006-01-02"))

	// Day 3 of the week: real live conversions, no rollup row. 2 entrants, 2 complete.
	liveDay := weekStart.AddDate(0, 0, 3)
	insertInternalFunnelPageview(t, c, siteID, "w-a", "/", liveDay.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "w-a", "/pricing", liveDay.Add(1*time.Hour+5*time.Minute))
	insertInternalFunnelPageview(t, c, siteID, "w-b", "/", liveDay.Add(2*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "w-b", "/pricing", liveDay.Add(2*time.Hour+5*time.Minute))

	from := weekStart
	to := weekStart.AddDate(0, 0, 7).Add(-time.Microsecond) // exactly 7 days, one week bucket
	if !funnelRangeIsRollupEligible(from, to, PageFilters{}) {
		t.Fatalf("fixture self-check: range must be rollup-eligible for this test to mean anything")
	}

	trends, err := c.GetFunnelTrends(ctx, funnel.ID, siteID, from, to, "week", PageFilters{})
	if err != nil {
		t.Fatalf("get funnel trends: %v", err)
	}
	if len(trends.Dates) != 1 {
		t.Fatalf("got %d week buckets, want 1 (%v)", len(trends.Dates), trends.Dates)
	}
	if trends.Entered[0] != 12 {
		t.Errorf("week entered: got %d, want 12 (10 from the confirmed rollup day + 2 live)", trends.Entered[0])
	}
	if len(trends.Completed) != 1 || trends.Completed[0] != 7 {
		t.Errorf("week completed: got %v, want [7] (5 from the confirmed rollup day + 2 live)", trends.Completed)
	}
	if trends.Overall[0] == nil || *trends.Overall[0] != (7.0/12.0)*100.0 {
		t.Errorf("week overall: got %v, want %v (5+2=7 completed of 12 entered)", trends.Overall[0], (7.0/12.0)*100.0)
	}
}

// TestFunnelRollupConfirmedDatesFailsOpenWhenKindColumnIsMissing proves the SHARED gate
// (rollupConfirmedDays, rollup_confirmed.go) degrades to live the same way this lane's own
// pre-integration funnelRollupConfirmedDates did, now that the two are the same function: against
// a rollup_state WITHOUT the kind column, the query errors, and readFunnelStatsMerged (the only
// caller) treats every closed date as unconfirmed rather than propagating a 500 — see
// rollupConfirmedDays' own doc for why failing open to the slower live path is deliberate.
func TestFunnelRollupConfirmedDatesFailsOpenWhenKindColumnIsMissing(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ctx := context.Background()

	// Guard: this test only means something while rollup_state has NOT yet
	// been given the kind column by another test in this run (addFunnelRollupKindColumn
	// is additive and never removes it) — Go test packages run sequentially
	// within one process by default, but skip cleanly rather than giving a
	// false pass if a kind column is somehow already present.
	var hasKind bool
	if err := c.DB().QueryRow(`
		SELECT EXISTS (SELECT 1 FROM information_schema.columns
		                WHERE table_name = 'rollup_state' AND column_name = 'kind')`).Scan(&hasKind); err != nil {
		t.Fatalf("check kind column: %v", err)
	}
	if hasKind {
		t.Skip("rollup_state already has the kind column in this test run (another test added it) — nothing to prove here")
	}

	_, err := c.rollupConfirmedDays(ctx, siteID, rollupKindFunnels, []string{"2026-01-01"}, time.UTC)
	if err == nil {
		t.Fatalf("expected an error querying rollup_state.kind before it exists, got nil")
	}
}

// TestFunnelRollupConfirmedDatesDirtyDayStillConfirmed pins the lane contract's integration
// ruling: a day marked dirty_since (a conviction/restore/reprocess touched it AFTER the writer
// last finished it) is STILL confirmed — a complete aggregate exists, merely some minutes stale —
// unlike this lane's own pre-integration funnelRollupConfirmedDates, which additionally required
// dirty_since IS NULL and would have wrongly pushed a dirty-but-computed day onto the slow live
// path. Proven the same way TestReadFunnelStatsMergedUsesConfirmedRollupLiveForTheRest proves a
// CONFIRMED day is read from storage: plant a stored count no live computation could produce,
// mark the row dirty, and confirm it is still served from storage.
//
// MUTATION CHECK: reintroducing `AND dirty_since IS NULL` to rollupConfirmedDays' query makes this
// red — the dirty day would no longer appear in the confirmed set, and readFunnelStatsMerged would
// fall back to computing it live (the real, correct count), silently passing the FAKE-count
// assertion below for the wrong reason unless this test's dirty row is distinguishable from a
// live-computed one — which it is, by construction (99 is not a count any live computation over
// one real entrant could produce).
func TestFunnelRollupConfirmedDatesDirtyDayStillConfirmed(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	addFunnelRollupKindColumn(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "dirty-day-still-confirmed-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	loc := time.UTC
	today := time.Date(time.Now().In(loc).Year(), time.Now().In(loc).Month(), time.Now().In(loc).Day(), 0, 0, 0, 0, loc)
	dayMinus2 := today.AddDate(0, 0, -2)

	// One real conversion (would count 1/1 if computed live), but the stored row is a
	// deliberately wrong 99/99, confirmed AND dirty.
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/", dayMinus2.Add(1*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "d2-a", "/pricing", dayMinus2.Add(1*time.Hour+5*time.Minute))
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus2.Format("2006-01-02"), 1, 99)
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus2.Format("2006-01-02"), 2, 99)
	markFunnelRollupConfirmed(t, c, siteID, dayMinus2.Format("2006-01-02"))
	if _, err := c.DB().Exec(`UPDATE rollup_state SET dirty_since = NOW() WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		siteID, dayMinus2.Format("2006-01-02")); err != nil {
		t.Fatalf("mark day dirty: %v", err)
	}

	confirmed, err := c.rollupConfirmedDays(ctx, siteID, rollupKindFunnels, []string{dayMinus2.Format("2006-01-02")}, loc)
	if err != nil {
		t.Fatalf("rollupConfirmedDays: %v", err)
	}
	if !confirmed[dayMinus2.Format("2006-01-02")] {
		t.Fatalf("dirty-but-computed day was NOT reported confirmed; got %v", confirmed)
	}

	got, err := c.readFunnelStatsMerged(ctx, siteID, funnel, dayMinus2, dayMinus2)
	if err != nil {
		t.Fatalf("readFunnelStatsMerged: %v", err)
	}
	if got.counts[0] != 99 || got.counts[1] != 99 {
		t.Errorf("counts = %v, want [99 99] — the dirty-but-confirmed day must still be served from storage, not recomputed live", got.counts)
	}
}
