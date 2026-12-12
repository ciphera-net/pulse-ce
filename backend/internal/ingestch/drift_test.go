package ingestch

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The drift check's decisions with its Postgres side and ClickHouse faked (the SQL itself is
// TestIngestDriftStoreScopesTheSpoolToTheDayAndKeepsVerdicts and TestIngestDriftCheckComparesEveryStoredRow).
// Review findings, 11-10: a stuck spooled batch must not silence the check, and a loss once found must
// stay reported until the day compares whole.

// fakeDriftStore keeps DriftStore's contract in memory, keyed by DayKey.
type fakeDriftStore struct {
	mu       sync.Mutex
	accepted map[string]map[string]uint64 // day → site → accepted
	spooled  map[string]bool              // day → a spooled batch may carry its rows
	verdicts map[string]DriftVerdict
}

func newFakeDriftStore() *fakeDriftStore {
	return &fakeDriftStore{accepted: map[string]map[string]uint64{}, spooled: map[string]bool{}, verdicts: map[string]DriftVerdict{}}
}

func (f *fakeDriftStore) Accepted(_ context.Context, day, _ time.Time) (map[string]uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]uint64{}
	for site, n := range f.accepted[DayKey(day)] {
		out[site] = n
	}
	return out, nil
}

func (f *fakeDriftStore) Spooled(_ context.Context, _ string, day, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spooled[DayKey(day)], nil
}

func (f *fakeDriftStore) Verdicts(_ context.Context, _ string, from, to time.Time) (map[string]DriftVerdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]DriftVerdict{}
	for k, v := range f.verdicts {
		if !v.Day.Before(from) && v.Day.Before(to) {
			out[k] = v
		}
	}
	return out, nil
}

func (f *fakeDriftStore) Record(_ context.Context, _ string, v DriftVerdict) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, ok := f.verdicts[DayKey(v.Day)]; ok && old.ComparedAt.After(v.ComparedAt) {
		return nil
	}
	f.verdicts[DayKey(v.Day)] = v
	return nil
}

func (f *fakeDriftStore) set(day time.Time, site string, accepted uint64, spooled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.accepted[DayKey(day)] == nil {
		f.accepted[DayKey(day)] = map[string]uint64{}
	}
	f.accepted[DayKey(day)][site] = accepted
	f.spooled[DayKey(day)] = spooled
}

func (f *fakeDriftStore) setSpooled(day time.Time, spooled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spooled[DayKey(day)] = spooled
}

// fakeRowCounter is the target table's rows per day and site.
type fakeRowCounter struct {
	mu     sync.Mutex
	stored map[string]map[string]uint64
}

func (f *fakeRowCounter) CountRowsPerSite(_ context.Context, _ string, from, _ time.Time) (map[string]uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]uint64{}
	for site, n := range f.stored[DayKey(from)] {
		out[site] = n
	}
	return out, nil
}

func (f *fakeRowCounter) set(day time.Time, site string, n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stored == nil {
		f.stored = map[string]map[string]uint64{}
	}
	if f.stored[DayKey(day)] == nil {
		f.stored[DayKey(day)] = map[string]uint64{}
	}
	f.stored[DayKey(day)][site] = n
}

func fakeDrift(target string, since time.Time, store DriftStore, ch RowCounter) (*DriftChecker, *time.Time) {
	d := &DriftChecker{store: store, ch: ch, cfg: DriftConfig{Target: target, Since: since}.withDefaults()}
	clock := new(time.Time)
	d.now = func() time.Time { return *clock }
	return d, clock
}

func dayOf(res DriftResult, day time.Time) (DriftDay, bool) {
	for _, dd := range res.Days {
		if dd.Day.Equal(day) {
			return dd, true
		}
	}
	return DriftDay{}, false
}

func mustCheck(t *testing.T, d *DriftChecker) DriftResult {
	t.Helper()
	res, err := d.Check(context.Background())
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return res
}

// TestDriftStuckSpooledDayIsReportedPastGraceAndOtherDaysAreStillCompared: a batch that may carry one
// day's rows and never drains (ClickHouse refuses it) holds back THAT day only — the days around it
// are compared, and a loss on one of them is found — and only for Grace: past it the day is
// unverifiable, in its own gauge, while the run still completes. Before the fix one stuck batch
// skipped every later day forever and the check reported "0 missing, last success now".
//
// Mutations: drop the Grace bound (a held-back day stays "spooled" forever) and the unverifiable
// count is 0; publish nothing for it in RunOnce and the gauge stays 0: this fails each way.
func TestDriftStuckSpooledDayIsReportedPastGraceAndOtherDaysAreStillCompared(t *testing.T) {
	const target = "drift-unit-stuck"
	today := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	d1, d2, d3 := today.AddDate(0, 0, -1), today.AddDate(0, 0, -2), today.AddDate(0, 0, -3)
	store, ch := newFakeDriftStore(), &fakeRowCounter{}
	store.set(d3, "site-a", 10, false)
	ch.set(d3, "site-a", 10)
	store.set(d2, "site-a", 10, true) // the stuck batch carries d2's rows
	store.set(d1, "site-a", 10, false)
	ch.set(d1, "site-a", 7) // and three of d1's were lost
	d, clock := fakeDrift(target, d3, store, ch)

	// Within the grace: d2 waits ("spooled"), nothing unverifiable.
	*clock = d2.AddDate(0, 0, 1).Add(time.Hour + 2*time.Hour)
	res := mustCheck(t, d)
	if dd, _ := dayOf(res, d2); dd.Skipped != DriftSpooled || res.Unverifiable != 0 {
		t.Fatalf("2 h after it settled, the held-back day is %+v (unverifiable %d); want spooled, 0", dd, res.Unverifiable)
	}

	// Past the grace: d2 is unverifiable; d3 and d1 are compared and d1's loss is found.
	*clock = today.Add(2 * time.Hour)
	res = mustCheck(t, d)
	if dd, _ := dayOf(res, d2); dd.Skipped != DriftUnverifiable {
		t.Fatalf("a day held back %v after it settled is %+v; want unverifiable", today.Add(2*time.Hour).Sub(d2.AddDate(0, 0, 1).Add(time.Hour)), dd)
	}
	if dd, _ := dayOf(res, d1); dd.Skipped != "" || dd.Missing != 3 {
		t.Fatalf("the day after the stuck batch's day is %+v; want compared with 3 missing", dd)
	}
	if res.Checked != 2 || res.Unverifiable != 1 || res.Missing != 3 {
		t.Fatalf("run: checked %d, unverifiable %d, missing %d; want 2, 1, 3", res.Checked, res.Unverifiable, res.Missing)
	}

	// The gauges a run publishes: the check completed (last success now), AND a day is unverifiable,
	// AND the loss is there — none of them reads as an all-clear.
	d.RunOnce(context.Background())
	if got := testutil.ToFloat64(metrics.IngestDriftDaysUnverifiable.WithLabelValues(target)); got != 1 {
		t.Fatalf("pulse_ingest_drift_days_unverifiable = %v; want 1", got)
	}
	if got := testutil.ToFloat64(metrics.IngestDriftMissingRows.WithLabelValues(target)); got != 3 {
		t.Fatalf("pulse_ingest_drift_missing_rows = %v; want 3", got)
	}
	if got := testutil.ToFloat64(metrics.IngestDriftLastSuccess.WithLabelValues(target)); got != float64(clock.Unix()) {
		t.Fatalf("pulse_ingest_drift_last_success = %v; want the run's instant %d", got, clock.Unix())
	}
	if got := testutil.ToFloat64(metrics.IngestDriftDaysChecked.WithLabelValues(target)); got != 2 {
		t.Fatalf("pulse_ingest_drift_days_checked = %v; want 2", got)
	}

	// Every day held back past its grace: nothing compared, and still not an all-clear.
	store.setSpooled(d3, true)
	store.setSpooled(d1, true)
	*clock = today.Add(8 * time.Hour)
	d.RunOnce(context.Background())
	if got := testutil.ToFloat64(metrics.IngestDriftDaysUnverifiable.WithLabelValues(target)); got != 3 {
		t.Fatalf("with every day held back past its grace, unverifiable = %v; want 3", got)
	}
	if got := testutil.ToFloat64(metrics.IngestDriftMissingRows.WithLabelValues(target)); got != 3 {
		t.Fatalf("with every day held back, missing = %v; want d1's recorded 3", got)
	}
}

// TestDriftKeepsALossReportedUntilTheDayComparesWhole: a day found short stays in the loss gauge while
// a spooled batch holds it back, after it leaves the 3-day window, and until a comparison finds it
// whole — then it leaves the run. Before the fix the gauge was rebuilt from the days compared that run,
// so the loss vanished the first hour the day was skipped, and for good once the window moved on.
//
// Mutations: stop carrying a skipped day's recorded loss (or stop recording verdicts), or drop the
// recorded-loss days older than the window from dueDays, and this fails.
func TestDriftKeepsALossReportedUntilTheDayComparesWhole(t *testing.T) {
	const target = "drift-unit-carry"
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	end := day.AddDate(0, 0, 1)
	store, ch := newFakeDriftStore(), &fakeRowCounter{}
	store.set(day, "site-a", 10, false)
	ch.set(day, "site-a", 5)
	d, clock := fakeDrift(target, day, store, ch)

	*clock = end.Add(2 * time.Hour)
	if res := mustCheck(t, d); res.Missing != 5 {
		t.Fatalf("first comparison: missing %d; want 5", res.Missing)
	}

	// A batch that may carry the day's rows appears in the spool: the day is not compared, its loss stays.
	store.setSpooled(day, true)
	*clock = end.Add(3 * time.Hour)
	res := mustCheck(t, d)
	if dd, _ := dayOf(res, day); dd.Skipped != DriftSpooled || !dd.Carried || dd.Missing != 5 || res.Missing != 5 {
		t.Fatalf("held back within the grace: %+v, run missing %d; want spooled, carried 5", dd, res.Missing)
	}
	*clock = end.Add(8 * time.Hour)
	res = mustCheck(t, d)
	if dd, _ := dayOf(res, day); dd.Skipped != DriftUnverifiable || dd.Missing != 5 || res.Missing != 5 || res.Unverifiable != 1 {
		t.Fatalf("held back past the grace: %+v, run missing %d, unverifiable %d; want unverifiable, carried 5", dd, res.Missing, res.Unverifiable)
	}

	// Ten days later the day is far outside the window and still held back: still reported.
	*clock = end.AddDate(0, 0, 10).Add(2 * time.Hour)
	res = mustCheck(t, d)
	if dd, ok := dayOf(res, day); !ok || dd.Missing != 5 || res.Missing < 5 {
		t.Fatalf("ten days on, the short day is %+v (in run: %v), run missing %d; want it still reported with 5", dd, ok, res.Missing)
	}

	// The batch drains and ClickHouse holds every row: the day compares whole, and leaves the run.
	store.setSpooled(day, false)
	ch.set(day, "site-a", 10)
	res = mustCheck(t, d)
	if dd, _ := dayOf(res, day); dd.Skipped != "" || dd.Missing != 0 || res.Missing != 0 {
		t.Fatalf("after the drain: %+v, run missing %d; want compared whole, 0", dd, res.Missing)
	}
	*clock = clock.Add(time.Hour)
	if _, ok := dayOf(mustCheck(t, d), day); ok {
		t.Fatal("a day outside the window found whole is still compared every run")
	}
}

// TestDriftComparesADayThatLeftTheWindowUncompared: a day held back by the spool for longer than the
// window lasts is compared once the batch drains, even though it is no longer one of the last three
// days, and a loss on it is found. Before the fix it was never compared at all.
//
// Mutation: drop the catch-up of never-compared days from dueDays and this fails.
func TestDriftComparesADayThatLeftTheWindowUncompared(t *testing.T) {
	const target = "drift-unit-catchup"
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	store, ch := newFakeDriftStore(), &fakeRowCounter{}
	store.set(day, "site-a", 4, true)
	ch.set(day, "site-a", 1)
	d, clock := fakeDrift(target, day, store, ch)
	for h := 0; h < 6*24; h += 6 {
		*clock = day.AddDate(0, 0, 1).Add(time.Duration(h) * time.Hour)
		mustCheck(t, d)
	}
	store.setSpooled(day, false)
	*clock = day.AddDate(0, 0, 7).Add(time.Hour)
	res := mustCheck(t, d)
	dd, ok := dayOf(res, day)
	if !ok || dd.Skipped != "" || dd.Missing != 3 {
		t.Fatalf("seven days on, after the drain, the never-compared day is %+v (in run: %v); want compared with 3 missing", dd, ok)
	}
}
