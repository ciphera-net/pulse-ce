package aggregator

// The rollup writer after the ingest cut (an internal note §4A.14,
// "The funnels rollup kind after the cut"): it keeps running for the funnels kind, so its site discovery
// follows its own read surface, its conviction derivation is the cut-aware one, and its first pass
// after a stretch of not running catches up on what changed meanwhile. Postgres only (the ClickHouse
// half is internal/database's TestFunnelRollupKindRunsOnClickHouseAfterTheCut).

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestRollupWriterDiscoveryFollowsItsSurface: the writer's site discovery read Postgres `events`, which
// receives nothing after the ingest cut, so after it the writer would find no site and confirm no
// funnel day. It is routed under CH_READ_ROLLUP_DISCOVERY: on, the ClickHouse arm's sites for the
// writer's OWN window ([now - (recomputeDays+1) days, now + 1 day)), filtered to `sites`; off, the
// Postgres probe as before; after the cut, off is refused. The arm here answers from the fixture's own
// Postgres rows (the same traffic) plus a site whose rows are only in ClickHouse and one `sites` no
// longer has; the arm's statement is TestEventSiteIDsCHHonoursTheWindow (internal/database), and the
// real arm on both engines is TestRollupWriterDiscoveryIsTheSameOnBothEngines.
//
// MUTATION CHECKS: discoverActiveSiteIDsForRollups calling the Postgres probe only (the post-cut site
// is missing); another surface (the writer follows the wrong flag: off here, so Postgres); the window
// not passed through (the arm sees another window).
func TestRollupWriterDiscoveryFollowsItsSurface(t *testing.T) {
	c := dbtesting.OpenDB(t)
	fx := buildDiscoveryFixture(t, c)
	ctx := context.Background()
	postCut := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	gone := uuid.NewString()
	now := fx.end.AddDate(0, 0, -1)
	wantFrom, wantTo := now.AddDate(0, 0, -(recomputeDays+1)), now.AddDate(0, 0, 1)

	var sawFrom, sawTo time.Time
	database.SetEventSitesCHArm(func(_ context.Context, from, to time.Time) (map[string]bool, error) {
		sawFrom, sawTo = from, to
		out := oldDistinctSiteIDsInWindow(t, c, from, to)
		out[postCut], out[gone] = true, true
		return out, nil
	})
	t.Cleanup(func() { database.SetEventSitesCHArm(nil); database.SetCHReadModeResolver(nil) })

	oracle := oldDistinctSiteIDsInWindow(t, c, wantFrom, wantTo)
	database.SetCHReadModeResolver(cutResolver{database.CHRollupDiscoverySurface: true})
	got, err := discoverActiveSiteIDsForRollups(ctx, c, now)
	if err != nil {
		t.Fatalf("on ClickHouse: %v", err)
	}
	if !sawFrom.Equal(wantFrom) || !sawTo.Equal(wantTo) {
		t.Fatalf("the ClickHouse arm read [%s, %s); want the writer's window [%s, %s)", sawFrom, sawTo, wantFrom, wantTo)
	}
	set := map[string]bool{}
	for _, id := range got {
		set[id] = true
	}
	for _, id := range []string{fx.normal, fx.excludedAndConvicted, fx.softDeleted, fx.outsideWindow, fx.noEvents, fx.twoPartitions} {
		if set[id] != oracle[id] {
			t.Errorf("site %s: ClickHouse discovery %v, Postgres oracle %v on the same traffic", id, set[id], oracle[id])
		}
	}
	if !set[postCut] {
		t.Error("a site whose rows are only in ClickHouse was not discovered: none of its funnel days would be confirmed")
	}
	if set[gone] {
		t.Error("a site no longer in `sites` was discovered")
	}

	database.SetCHReadModeResolver(cutResolver{})
	got, err = discoverActiveSiteIDsForRollups(ctx, c, now)
	if err != nil {
		t.Fatalf("on Postgres: %v", err)
	}
	assertSameSiteSet(t, "discoverActiveSiteIDsForRollups (surface off)", got, oracle, fx)

	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	if _, err := discoverActiveSiteIDsForRollups(ctx, c, now); !errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("after the cut with the surface off: %v; want the Postgres probe refused", err)
	}
}

// TestRollupWriterFirstPassCatchesUpOnWhatChangedWhileItWasOff: the ingest cut may flip with the writer
// off (ROLLUP_WRITER_ENABLED=false) and turn it on later. Its first pass must then pick up everything
// that changed meanwhile:
//   - a day marked dirty while it was off (here a page-rule reprocess on the Postgres path,
//     MarkRollupsDirtyForRange, 75 hours ago), however far outside today/yesterday/the day before:
//     rollup_state's dirty rows are read whole, every pass;
//   - a conviction decided while it was off, 72 hours ago — older than the 48-hour window an ordinary
//     pass derives convictions over, and marked by nothing else, because the conviction-driven marks are
//     derived by the writer itself. Its first derivation reaches back to its last write
//     (convictionCatchUpSince), so the convicted session's day is marked and recomputed: the stored
//     funnel day changes.
//
// The writer runs the funnels kind alone (the only kind there is since the dashboard kind went with
// dashboard_daily, migration 242), on the Postgres day read, with an in-memory pulse.funnel_daily.
//
// MUTATION CHECKS: the first derivation over the ordinary 48 hours only (the conviction's day is not
// recomputed: its stored reach stays 2); dirty rows not read on the first pass (the dirtied day keeps
// its old stamp).
func TestRollupWriterFirstPassCatchesUpOnWhatChangedWhileItWasOff(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureFunnelRollupPartitions(t, c)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})
	mem := dbtesting.UseMemFunnelDaily(t)
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "catch-up", "", []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	dirtied := today.AddDate(0, 0, -10)  // a page-rule reprocess marks it while the writer is off
	convicted := today.AddDate(0, 0, -8) // a session on it is convicted while the writer is off
	for _, d := range []time.Time{dirtied, convicted} {
		insertFunnelRollupPageview(t, c, site.ID, "keep-"+d.Format("0102"), "/", d.Add(9*time.Hour))
		insertFunnelRollupPageview(t, c, site.ID, "keep-"+d.Format("0102"), "/pricing", d.Add(9*time.Hour+time.Minute))
	}
	insertFunnelRollupPageview(t, c, site.ID, "bot", "/", convicted.Add(10*time.Hour))
	insertFunnelRollupPageview(t, c, site.ID, "bot", "/pricing", convicted.Add(10*time.Hour+time.Minute))

	// Before the writer stopped, 80 hours ago: both days written and clean.
	for _, d := range []time.Time{dirtied, convicted} {
		if _, err := WriteKindRollupForDay(ctx, c, RollupKindFunnels, site.ID, d, d.AddDate(0, 0, 1), DayKindBackfill); err != nil {
			t.Fatal(err)
		}
	}
	lastWrite := now.Add(-80 * time.Hour)
	if _, err := c.DB().Exec(`UPDATE rollup_state SET computed_at = $2 WHERE site_id = $1 AND kind = 'funnels'`, site.ID, lastWrite); err != nil {
		t.Fatal(err)
	}
	reached := func(d time.Time) int64 {
		t.Helper()
		steps := mem.Funnel(site.ID, funnel.ID, d.Format("2006-01-02"))
		if len(steps) != 2 {
			t.Fatalf("stored day %s: %d steps, want 2", d.Format("2006-01-02"), len(steps))
		}
		return steps[2].Reached
	}
	if got := reached(convicted); got != 2 {
		t.Fatalf("fixture self-check: the convicted day reaches step 2 %d times before the conviction, want 2", got)
	}

	// While the writer is off: the reprocess mark (75 h ago) and the conviction (72 h ago).
	if err := MarkRollupsDirtyForRange(ctx, c, site.ID, dirtied, dirtied); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB().Exec(`UPDATE rollup_state SET dirty_since = $2 WHERE site_id = $1 AND date = $3::date AND kind = 'funnels'`,
		site.ID, now.Add(-75*time.Hour), dirtied.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	dbtesting.ConvictPrevious(t, c, site.ID, "bot")
	if _, err := c.DB().Exec(`UPDATE cerberus_decisions SET decided_at = $2 WHERE site_id = $1`, site.ID, now.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// The writer is turned on: its first pass.
	w := NewRollupWriter(c, time.Hour)
	w.lastRollupWriteForTest = func(context.Context) (sql.NullTime, error) { return sql.NullTime{Time: lastWrite, Valid: true}, nil }
	w.RunOnceAt(ctx, now)

	for _, d := range []time.Time{dirtied, convicted} {
		var computed sql.NullTime
		var dirty sql.NullTime
		if err := c.DB().QueryRow(`SELECT computed_at, dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
			site.ID, d.Format("2006-01-02")).Scan(&computed, &dirty); err != nil {
			t.Fatal(err)
		}
		if !computed.Valid || computed.Time.Before(now.Add(-time.Minute)) || dirty.Valid {
			t.Errorf("day %s after the first pass: computed_at %v, dirty_since %v; want rewritten by it and clean",
				d.Format("2006-01-02"), computed.Time, dirty)
		}
	}
	if got := reached(convicted); got != 1 {
		t.Errorf("the convicted day reaches step 2 %d times after the first pass, want 1: the conviction made while the writer was off was never derived", got)
	}
	if got := reached(dirtied); got != 1 {
		t.Errorf("the dirtied day reaches step 2 %d times, want 1", got)
	}
}

// TestConvictionCatchUpReachesBackToTheLastWrite: the first derivation starts 48 hours before the last
// write (before now when nothing was written), never more than rollupConvictionCatchUpMax back.
//
// MUTATION CHECKS: the last write ignored (the 80-hour row); the floor dropped (the 20-day row).
func TestConvictionCatchUpReachesBackToTheLastWrite(t *testing.T) {
	now := time.Date(2026, 10, 11, 20, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) sql.NullTime { return sql.NullTime{Time: now.Add(-ago), Valid: true} }
	for _, tc := range []struct {
		name string
		last sql.NullTime
		want time.Time
	}{
		{"never written", sql.NullTime{}, now.Add(-selfHealLookback)},
		{"running (written a minute ago)", at(time.Minute), now.Add(-time.Minute - selfHealLookback)},
		{"off for 80 hours", at(80 * time.Hour), now.Add(-80*time.Hour - selfHealLookback)},
		{"off for 20 days", at(20 * 24 * time.Hour), now.Add(-rollupConvictionCatchUpMax)},
	} {
		if got := convictionCatchUpSince(now, tc.last); !got.Equal(tc.want) {
			t.Errorf("%s: since %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestConvictionCatchUpSurvivesAFailedFirstDerivation: the catch-up's reference is the last write as it
// stood before the writer's first pass. Under the cut the first derivation after a boot can fail (the
// spans source is installed late in cmd/server's boot) while the same pass goes on to write today's
// days; the retry must reach back from the ORIGINAL last write, not from those writes, or the catch-up
// collapses to the ordinary 48 hours. After the first success the derivations are ordinary.
//
// MUTATION CHECK: the reference re-read on every attempt (the retry starts 48 h before now, and the
// last write is read twice).
func TestConvictionCatchUpSurvivesAFailedFirstDerivation(t *testing.T) {
	now := time.Date(2026, 10, 11, 20, 0, 0, 0, time.UTC)
	off := now.Add(-80 * time.Hour)
	reads := 0
	var sinces []time.Time
	failOnce := true
	w := &RollupWriter{
		lastRollupWriteForTest: func(context.Context) (sql.NullTime, error) {
			reads++
			if reads == 1 {
				return sql.NullTime{Time: off, Valid: true}, nil
			}
			return sql.NullTime{Time: now, Valid: true}, nil // the failed pass's own writes
		},
		deriveConvictionsForTest: func(_ context.Context, since time.Time) error {
			sinces = append(sinces, since)
			if failOnce {
				failOnce = false
				return errors.New("conviction-changed spans: no ClickHouse spans source installed")
			}
			return nil
		},
	}
	ctx := context.Background()
	if err := w.captureCatchUpRef(ctx); err != nil { // what a pass does first
		t.Fatal(err)
	}
	if err := w.markConvictionDirtyRollupsThrottled(ctx, now); err == nil {
		t.Fatal("fixture: the first derivation was meant to fail")
	}
	if err := w.markConvictionDirtyRollupsThrottled(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := w.markConvictionDirtyRollupsThrottled(ctx, now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	want := []time.Time{off.Add(-selfHealLookback), off.Add(-selfHealLookback), now.Add(7*time.Minute - selfHealLookback)}
	if len(sinces) != len(want) {
		t.Fatalf("derivations from %v, want %v", sinces, want)
	}
	for i := range want {
		if !sinces[i].Equal(want[i]) {
			t.Errorf("derivation %d from %s, want %s", i+1, sinces[i], want[i])
		}
	}
	if reads != 1 {
		t.Errorf("the last write was read %d times, want once", reads)
	}
}

// TestRollupWriterPassWritesNothingWithoutItsCatchUpReference: a pass that cannot read the last write
// before its first write stops there; going on would move the reference with its own writes.
//
// MUTATION CHECK: the capture at the top of runOnceAt removed (the pass goes on to discovery, here on a
// nil database).
func TestRollupWriterPassWritesNothingWithoutItsCatchUpReference(t *testing.T) {
	w := &RollupWriter{lastRollupWriteForTest: func(context.Context) (sql.NullTime, error) {
		return sql.NullTime{}, errors.New("rollup_state unreachable")
	}}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("the pass went on after it could not read its last write: %v", r)
		}
	}()
	w.RunOnceAt(context.Background(), time.Now())
	if w.catchUpRefRead {
		t.Fatal("a failed read was recorded as the reference")
	}
}
