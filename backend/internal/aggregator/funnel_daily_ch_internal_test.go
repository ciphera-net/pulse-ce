package aggregator

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PUL-17 Phase 2 — the funnels rollup writer's write to pulse.funnel_daily (its only store), its
// ORDER and its failure, with a fake writer (Postgres only; the real write is internal/database's
// TestFunnelDailyCHWriteMatchesTheDay).

// recordingFunnelDailyWriter records the call and, at the instant of the call, what a SECOND
// connection sees: whether the day's rollup_state stamp is already visible.
type recordingFunnelDailyWriter struct {
	db        *database.Client
	siteID    string
	date      string
	fail      error
	calls     int
	got       []database.FunnelDailyCHFunnelDay
	readStart time.Time
	// seen from another connection during the call
	stateVisible bool
}

func (w *recordingFunnelDailyWriter) WriteFunnelDailyDay(ctx context.Context, siteID string, day, readStart time.Time, funnels []database.FunnelDailyCHFunnelDay) (database.FunnelDailyCHWrite, error) {
	w.calls++
	w.got, w.readStart = funnels, readStart
	var computed sql.NullTime
	_ = w.db.DB().QueryRow(`SELECT computed_at FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`, w.siteID, w.date).Scan(&computed)
	w.stateVisible = computed.Valid
	if w.fail != nil {
		return database.FunnelDailyCHWrite{}, w.fail
	}
	return database.FunnelDailyCHWrite{Upserted: len(funnels)}, nil
}
func (w *recordingFunnelDailyWriter) DeleteFunnelDailySite(context.Context, string) (int64, error) {
	return 0, nil
}
func (w *recordingFunnelDailyWriter) DeleteFunnelDailyFunnel(context.Context, string, string) error {
	return nil
}
func (w *recordingFunnelDailyWriter) FunnelDailyFunnels(context.Context) ([]database.FunnelDailyCHRef, error) {
	return nil, nil
}

func funnelDailyCHFixture(t *testing.T) (*database.Client, string, *database.Funnel, time.Time) {
	t.Helper()
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureFunnelRollupPartitions(t, c)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})
	f, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), site.ID, "ch-order", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)
	insertFunnelRollupPageview(t, c, site.ID, "s1", "/", day.Add(9*time.Hour))
	insertFunnelRollupPageview(t, c, site.ID, "s1", "/pricing", day.Add(9*time.Hour+2*time.Minute))
	return c, site.ID, f, day
}

// TestWriteFunnelsDayWritesClickHouseInsideTheTransactionBeforeCommit: the writer hands ClickHouse
// exactly the day the live primitive computes, at its transaction's read start, while the day's
// rollup_state stamp is still invisible to any other connection — ClickHouse first, inside the
// transaction (database/funnel_daily_ch.go's header).
//
// MUTATION CHECKS: move the ClickHouse write after the commit (or call it from outside the
// transaction) → the stamp is visible during the call; never call it → calls == 0.
func TestWriteFunnelsDayWritesClickHouseInsideTheTransactionBeforeCommit(t *testing.T) {
	c, siteID, f, day := funnelDailyCHFixture(t)
	date := day.Format("2006-01-02")
	w := &recordingFunnelDailyWriter{db: c, siteID: siteID, date: date}
	database.SetFunnelDailyCHWriter(w)
	t.Cleanup(func() { database.SetFunnelDailyCHWriter(nil) })

	if _, err := WriteKindRollupForDay(context.Background(), c, RollupKindFunnels, siteID, day, day.AddDate(0, 0, 1), DayKindBackfill); err != nil {
		t.Fatal(err)
	}
	if w.calls != 1 {
		t.Fatalf("ClickHouse writer called %d times, want 1", w.calls)
	}
	if w.stateVisible {
		t.Fatal("during the ClickHouse write another connection already saw the day's rollup_state stamp: it ran after the commit")
	}
	if len(w.got) != 1 || w.got[0].FunnelID != f.ID || len(w.got[0].Steps) != 2 {
		t.Fatalf("ClickHouse got %+v, want the one funnel's 2 steps", w.got)
	}
	wantTx, err := c.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := database.QueryFunnelDayStatsTx(context.Background(), wantTx, siteID, f.Steps, nil, day, day.AddDate(0, 0, 1), time.Now().UTC())
	_ = wantTx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	if want.Reached[1] != 1 {
		t.Fatalf("fixture self-check: the live day reaches step 2 %d times, want 1", want.Reached[1])
	}
	for i, s := range w.got[0].Steps {
		if s.StepNo != i+1 || s.Reached != int64(want.Reached[i]) || !floatSlicesEqual(s.FromPrev, orEmptyFloat64(want.FromPrevTimes[i])) || !floatSlicesEqual(s.FromEntry, orEmptyFloat64(want.FromEntryTimes[i])) {
			t.Fatalf("step %d: ClickHouse got %+v, the live day is reached %d prev %v entry %v", i+1, s, want.Reached[i], want.FromPrevTimes[i], want.FromEntryTimes[i])
		}
	}
	var computed time.Time
	if err := c.DB().QueryRow(`SELECT computed_at FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`, siteID, date).Scan(&computed); err != nil {
		t.Fatal(err)
	}
	if w.readStart.IsZero() || w.readStart.After(computed.Add(time.Second)) {
		t.Fatalf("read start %v, want the transaction's own clock (computed_at %v)", w.readStart, computed)
	}
}

// TestWriteFunnelsDayFailsTheDayWhenClickHouseRefuses: a refused ClickHouse write fails the day and
// rolls the whole transaction back — rollup_state not stamped, a dirty mark still in place — so the
// readers never confirm a day ClickHouse does not hold, and the day is offered again.
//
// MUTATION CHECK: return nil instead of the error in WriteFunnelDailyDayCH → the day commits and is
// stamped computed.
func TestWriteFunnelsDayFailsTheDayWhenClickHouseRefuses(t *testing.T) {
	c, siteID, _, day := funnelDailyCHFixture(t)
	date := day.Format("2006-01-02")
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, dirty_since) VALUES ($1, $2::date, 'funnels', NOW())`, siteID, date); err != nil {
		t.Fatal(err)
	}
	w := &recordingFunnelDailyWriter{db: c, siteID: siteID, date: date, fail: errors.New("injected clickhouse refusal")}
	database.SetFunnelDailyCHWriter(w)
	t.Cleanup(func() { database.SetFunnelDailyCHWriter(nil) })

	if _, err := WriteKindRollupForDay(context.Background(), c, RollupKindFunnels, siteID, day, day.AddDate(0, 0, 1), DayKindBackfill); err == nil {
		t.Fatal("the day succeeded although the ClickHouse write failed")
	}
	if w.calls != 1 {
		t.Fatalf("ClickHouse writer called %d times, want 1", w.calls)
	}
	assertFunnelsDayUnstampedAndDirty(t, c, siteID, date)

	// The next attempt, with ClickHouse back, writes the day and clears the mark.
	w.fail = nil
	if _, err := WriteKindRollupForDay(context.Background(), c, RollupKindFunnels, siteID, day, day.AddDate(0, 0, 1), DayKindBackfill); err != nil {
		t.Fatal(err)
	}
	if w.calls != 2 {
		t.Fatalf("ClickHouse writer called %d times after the retry, want 2", w.calls)
	}
	var computed, dirty sql.NullTime
	if err := c.DB().QueryRow(`SELECT computed_at, dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`, siteID, date).Scan(&computed, &dirty); err != nil {
		t.Fatal(err)
	}
	if !computed.Valid || dirty.Valid {
		t.Fatalf("after the retry rollup_state computed_at %v dirty_since %v, want stamped and clean", computed, dirty)
	}
}

// assertFunnelsDayUnstampedAndDirty fails unless (siteID, date)'s funnels rollup_state row is still
// dirty and has never been stamped computed.
func assertFunnelsDayUnstampedAndDirty(t *testing.T, c *database.Client, siteID, date string) {
	t.Helper()
	var computed, dirty sql.NullTime
	if err := c.DB().QueryRow(`SELECT computed_at, dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`, siteID, date).Scan(&computed, &dirty); err != nil {
		t.Fatal(err)
	}
	if computed.Valid || !dirty.Valid {
		t.Fatalf("rollup_state computed_at %v dirty_since %v, want unstamped and still dirty", computed, dirty)
	}
}

// TestWriteFunnelsDayFailsTheDayWithNoStore: with no funnel_daily writer installed (no
// CLICKHOUSE_WRITER_*), a day with a funnel to store fails with database.ErrFunnelDailyCHUnconfigured
// and rollup_state is not stamped — pulse.funnel_daily is the only store, so a day "computed" into
// nowhere would be confirmed to the readers with nothing behind it. A site with no funnel has
// nothing to store, and its day is stamped as before.
//
// MUTATION CHECK: make WriteFunnelDailyDayCH return nil when no writer is installed → the day with a
// funnel is stamped computed and this fails.
func TestWriteFunnelsDayFailsTheDayWithNoStore(t *testing.T) {
	database.SetFunnelDailyCHWriter(nil)
	c, siteID, _, day := funnelDailyCHFixture(t)
	date := day.Format("2006-01-02")
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, dirty_since) VALUES ($1, $2::date, 'funnels', NOW())`, siteID, date); err != nil {
		t.Fatal(err)
	}
	_, err := WriteKindRollupForDay(context.Background(), c, RollupKindFunnels, siteID, day, day.AddDate(0, 0, 1), DayKindBackfill)
	if !errors.Is(err, database.ErrFunnelDailyCHUnconfigured) {
		t.Fatalf("a day with a funnel and no store: error %v, want ErrFunnelDailyCHUnconfigured", err)
	}
	assertFunnelsDayUnstampedAndDirty(t, c, siteID, date)

	empty := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, empty.ID) })
	if _, err := WriteKindRollupForDay(context.Background(), c, RollupKindFunnels, empty.ID, day, day.AddDate(0, 0, 1), DayKindBackfill); err != nil {
		t.Fatalf("a site with no funnel: %v, want its day written (there is nothing to store)", err)
	}
	var computed sql.NullTime
	if err := c.DB().QueryRow(`SELECT computed_at FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`, empty.ID, date).Scan(&computed); err != nil || !computed.Valid {
		t.Fatalf("a site with no funnel: computed_at %v (%v), want stamped", computed, err)
	}
}

// TestWriteFunnelsDayStoresTheOtherFunnelsWhenOneFails: a funnel whose day cannot be computed no longer stops the
// site's other funnels. The writer goes on past it (it is listed first here, by name) and stores every funnel it
// computed, then fails the day: rollup_state is not stamped, because a stamp would confirm the failed funnel's day to
// the readers, which would read its missing rows as zero, and the dirty mark stays for the next pass.
//
// MUTATION CHECKS: return on the first failure (as before) and the healthy funnel is never computed or stored; drop the
// error after the store and the day is stamped with the failed funnel's day missing.
func TestWriteFunnelsDayStoresTheOtherFunnelsWhenOneFails(t *testing.T) {
	c, siteID, healthy, day := funnelDailyCHFixture(t)
	failing, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "a-failing", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Docs", Value: "/docs", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	date := day.Format("2006-01-02")
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, dirty_since) VALUES ($1, $2::date, 'funnels', NOW())`, siteID, date); err != nil {
		t.Fatal(err)
	}
	w := &recordingFunnelDailyWriter{db: c, siteID: siteID, date: date}
	database.SetFunnelDailyCHWriter(w)
	// The day reads go to a ClickHouse arm (CH_READ_FUNNEL_DAILY on) that fails for the failing funnel alone.
	var computed []string
	database.SetCHReadModeResolver(cutResolver{database.CHFunnelDailySurface: true})
	database.SetFunnelDailyCHArm(func(_ context.Context, _ string, steps []database.FunnelStep, _ []database.DimensionFilter, _, _, _ time.Time) (*database.FunnelDayRollup, error) {
		if steps[1].Value == "/docs" {
			return nil, errors.New("injected: this funnel's day query failed")
		}
		computed = append(computed, steps[1].Value)
		return &database.FunnelDayRollup{Reached: []int{1, 1}, FromPrevTimes: [][]float64{nil, {120}}, FromEntryTimes: [][]float64{nil, {120}}}, nil
	})
	t.Cleanup(func() {
		database.SetFunnelDailyCHWriter(nil)
		database.SetFunnelDailyCHArm(nil)
		database.SetCHReadModeResolver(nil)
	})

	_, err = WriteKindRollupForDay(context.Background(), c, RollupKindFunnels, siteID, day, day.AddDate(0, 0, 1), DayKindBackfill)
	if err == nil || !strings.Contains(err.Error(), failing.ID) {
		t.Fatalf("the day: err = %v, want it failed and naming funnel %s", err, failing.ID)
	}
	if len(computed) != 1 || computed[0] != "/pricing" {
		t.Fatalf("days computed after the failure: %v, want the healthy funnel's", computed)
	}
	if w.calls != 1 || len(w.got) != 1 || w.got[0].FunnelID != healthy.ID {
		t.Fatalf("ClickHouse got %+v in %d call(s), want the healthy funnel's day alone", w.got, w.calls)
	}
	assertFunnelsDayUnstampedAndDirty(t, c, siteID, date)
}

// funnelSweepRecordingWriter is a ClickHouse funnel_daily writer whose table holds a fixed set of
// funnels: it records every listing and deletion and can fail its next listing.
type funnelSweepRecordingWriter struct {
	mu       sync.Mutex
	refs     []database.FunnelDailyCHRef
	failList bool
	listed   int
	deleted  []string
}

func (w *funnelSweepRecordingWriter) WriteFunnelDailyDay(context.Context, string, time.Time, time.Time, []database.FunnelDailyCHFunnelDay) (database.FunnelDailyCHWrite, error) {
	return database.FunnelDailyCHWrite{}, nil
}
func (w *funnelSweepRecordingWriter) DeleteFunnelDailySite(context.Context, string) (int64, error) {
	return 0, nil
}
func (w *funnelSweepRecordingWriter) DeleteFunnelDailyFunnel(_ context.Context, _, funnelID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deleted = append(w.deleted, funnelID)
	return nil
}
func (w *funnelSweepRecordingWriter) FunnelDailyFunnels(context.Context) ([]database.FunnelDailyCHRef, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.listed++
	if w.failList {
		w.failList = false
		return nil, errors.New("dial tcp: connection refused")
	}
	return slices.Clone(w.refs), nil
}
func (w *funnelSweepRecordingWriter) snapshot() (int, []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.listed, slices.Clone(w.deleted)
}

// TestFunnelDailyCHOrphanSweepRunsInTheCycle drives the aggregator's REAL cycle: the funnel_daily
// orphan sweep runs at its end on its own gate, removes exactly the funnel Postgres no longer has
// (never a live funnel, never a soft-deleted site's), runs again on the very next cycle after a
// failure, and otherwise at most hourly.
//
// MUTATION CHECKS: drop the sweep call from aggregateAt → nothing is listed; share the page_daily
// gate → the page_daily sweep's success holds this one back.
func TestFunnelDailyCHOrphanSweepRunsInTheCycle(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	live, soft := dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org)
	mk := func(site string) string {
		f, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), site, "cycle", "", []database.FunnelStep{{Value: "/", Type: "exact"}})
		if err != nil {
			t.Fatal(err)
		}
		return f.ID
	}
	liveF, softF := mk(live.ID), mk(soft.ID)
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, soft.ID); err != nil {
		t.Fatal(err)
	}
	orphan := uuid.NewString()
	ensureLegacyAggregatorPartitions(t, c)

	w := &funnelSweepRecordingWriter{
		refs:     []database.FunnelDailyCHRef{{SiteID: live.ID, FunnelID: liveF}, {SiteID: soft.ID, FunnelID: softF}, {SiteID: live.ID, FunnelID: orphan}},
		failList: true,
	}
	database.SetFunnelDailyCHWriter(w)
	t.Cleanup(func() { database.SetFunnelDailyCHWriter(nil) })
	agg := NewAggregator(c, time.Hour)
	now := time.Now().UTC()

	agg.RunOnceAt(context.Background(), now)
	if listed, deleted := w.snapshot(); listed != 1 || len(deleted) != 0 {
		t.Fatalf("cycle 1 (ClickHouse down): listed %d, deleted %v; want one attempt and no deletion", listed, deleted)
	}
	agg.RunOnceAt(context.Background(), now.Add(time.Minute))
	if listed, deleted := w.snapshot(); listed != 2 || !slices.Equal(deleted, []string{orphan}) {
		t.Fatalf("cycle 2: listed %d, deleted %v; want a second attempt deleting exactly the orphan %s", listed, deleted, orphan)
	}
	agg.RunOnceAt(context.Background(), now.Add(2*time.Minute))
	if listed, _ := w.snapshot(); listed != 2 {
		t.Fatalf("cycle 3 (within the hour): listed %d in total, want still 2", listed)
	}
	agg.RunOnceAt(context.Background(), now.Add(time.Minute+pageDailyOrphanSweepInterval))
	if listed, _ := w.snapshot(); listed != 3 {
		t.Fatalf("cycle 4 (an hour after the success): listed %d in total, want 3", listed)
	}
}
