package aggregator_test

// PR-3 (L4) end-to-end: the closed-day throttle against the REAL cycle (agg.RunOnce), not just
// the pure filterDueJobs/legacyAggregatorDuePolicy unit tests. Two properties, each load-bearing
// on its own:
//
//  1. A closed day written inside legacyClosedDayInterval is NOT rewritten on the next cycle —
//     the throttle actually skips, not just "would skip" in a pure function.
//  2. Once the interval has elapsed, the SAME closed day converges to the exact value
//     unthrottled code would have written immediately (D3's "yesterday's values may be up to 30
//     min stale" bound, never a permanently wrong value) — and a self-heal-flagged day
//     overrides the throttle entirely, converging on the VERY NEXT cycle regardless of age.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// seedLegacyAggregatorState plants a legacy_aggregator_state row at a chosen age, standing in
// for "this site-day was written `age` ago" without waiting for real time to pass.
func seedLegacyAggregatorState(t *testing.T, c *database.Client, siteID, date string, age time.Duration) {
	t.Helper()
	if _, err := c.DB().Exec(`
		INSERT INTO legacy_aggregator_state (site_id, date, computed_at)
		VALUES ($1, $2::date, NOW() - $3::interval)
		ON CONFLICT (site_id, date) DO UPDATE SET computed_at = EXCLUDED.computed_at`,
		siteID, date, age.String()); err != nil {
		t.Fatalf("seed legacy_aggregator_state: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, siteID) })
}

// TestClosedDayThrottleSkipsThenConvergesToTheCorrectValue is the direct behavioural pin for D3:
// "yesterday's daily_stats/page_daily values may be up to 30 min stale" — stale for a bounded
// time, never forever.
//
// MUTATION CHECK: delete the `lastWrite, err := loadLegacyAggregatorStates(...)` /
// `filterDueJobs` wiring in aggregate() (aggregator.go) and the FIRST assertion below fails —
// every cycle rewrites immediately again, same as before PR-3.
func TestClosedDayThrottleSkipsThenConvergesToTheCorrectValue(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	date := yesterday.Format("2006-01-02")

	// Real traffic on the closed day: 3 pageviews.
	for i := 0; i < 3; i++ {
		seedPageview(t, c, site.ID, yesterday.Add(12*time.Hour), false)
	}
	// A stale row AND a fresh (seconds-old) legacy_aggregator_state entry — exactly the shape
	// "events changed after the last write, but the write itself was recent" produces.
	freezePageDaily(t, pd, site.ID, date, 99)
	seedLegacyAggregatorState(t, c, site.ID, date, 10*time.Second)

	agg.RunOnce(ctx)
	if got := storedPageviews(t, pd, site.ID, date); got != 99 {
		t.Fatalf("after a cycle 10s inside the throttle window: pageviews = %d, want the untouched sentinel 99 — the closed day was rewritten despite being well inside legacyClosedDayInterval", got)
	}

	// Elapse the throttle window without waiting for it: push the last-write time back past
	// legacyClosedDayInterval, as real time would eventually do on its own.
	seedLegacyAggregatorState(t, c, site.ID, date, 31*time.Minute)

	agg.RunOnce(ctx)
	if got := storedPageviews(t, pd, site.ID, date); got != 3 {
		t.Fatalf("after the throttle interval elapsed: pageviews = %d, want 3 — the day must converge to exactly what an unthrottled cycle would have written, not stay stale forever", got)
	}
}

// TestClosedDayHealOverridesThrottleOnTheVeryNextCycle pins the other half of D3: a conviction
// landing on a day the throttle would otherwise hold is NOT delayed, even when that day was
// written moments ago — the scenario legacyAggregatorDuePolicy's isHeal branch exists for, run
// here against the real cycle and the real cerberus_decisions ledger (not a fabricated
// convictionSpan).
//
// The day is 20 days back — well outside the 3-day rolling window — so ONLY the self-heal can
// reach it at all, and the throttle is the only thing standing between "a conviction happened"
// and "the row reflects it".
//
// MUTATION CHECK: drop the `|| isHeal` branch from legacyAggregatorDuePolicy (legacy_cadence.go)
// and this fails — the day stays at its sentinel for a full legacyClosedDayInterval after the
// conviction, instead of healing on the next cycle.
func TestClosedDayHealOverridesThrottleOnTheVeryNextCycle(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	day := time.Now().UTC().AddDate(0, 0, -20).Truncate(24 * time.Hour)
	date := day.Format("2006-01-02")

	// 3 pageviews that stay, 2 that are about to be convicted.
	for i := 0; i < 3; i++ {
		seedPageview(t, c, site.ID, day.Add(12*time.Hour), false)
	}
	convicted := uuid.New().String()
	for i := 0; i < 2; i++ {
		id := uuid.New().String()
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
			id, site.ID, convicted, day.Add(12*time.Hour)); err != nil {
			t.Fatalf("seed convicted pageview: %v", err)
		}
		t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	}

	// This site-day was written moments ago — well inside legacyClosedDayInterval — so without
	// the heal override the throttle alone would hold it for ~30 minutes.
	freezePageDaily(t, pd, site.ID, date, 99)
	seedLegacyAggregatorState(t, c, site.ID, date, 10*time.Second)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	if marked, _ := dbtesting.ConvictPrevious(t, c, site.ID, convicted); marked != 2 {
		t.Fatalf("the conviction marked %d events, want 2", marked)
	}

	agg.RunOnce(ctx)

	if got := storedPageviews(t, pd, site.ID, date); got != 3 {
		t.Fatalf("pageviews = %d, want 3 immediately after the conviction — a heal-flagged day written 10s ago must still be rewritten on the very next cycle, not held for legacyClosedDayInterval", got)
	}
}

// TestClosedDayThrottleAlsoHoldsPageDaily proves the closed-day throttle gates page_daily's
// write AND its prune (pagedaily.go) exactly as it gated daily_stats' own upsert — not a second,
// independently-timed write path. page_daily rides the SAME aggregateSite
// call as daily_stats (aggregateSite calls aggregatePageDaily only once the daily_stats upsert has
// succeeded — aggregator.go), and aggregateSite is only ever invoked, from the scheduled cycle,
// for jobs that survive filterDueJobs (legacy_cadence.go). There is no separate code path through
// which the cycle could write one of the two for a closed day without the other.
//
// The prune is the sharper half to pin: a page_daily row for a path with NO matching events is
// supposed to be deleted. Seeding one directly ("/ghost") and checking whether it survives a
// throttled cycle is a more direct test of "did page_daily's write run at all" than counting
// pageviews on a real path, which an upsert alone (without the prune running) could also move.
//
// MUTATION CHECK: calling a.aggregatePageDaily for every job in the cycle's full jobList instead
// of only dueJobs (i.e. unthrottling page_daily while leaving daily_stats throttled) makes the
// FIRST assertion fail — the ghost row would be pruned on the very first, still-throttled cycle.
func TestClosedDayThrottleAlsoHoldsPageDaily(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	date := yesterday.Format("2006-01-02")

	// Real traffic on the closed day, on the live path '/'.
	for i := 0; i < 3; i++ {
		seedPageview(t, c, site.ID, yesterday.Add(12*time.Hour), false)
	}

	// A GHOST row: a path with no matching events at all. An unthrottled cycle's prune
	// (the rewrite tombstones every path the day no longer has) would remove it on its very first
	// pass.
	pd.Seed(site.ID, date, database.PageDailyRow{Path: "/ghost", Pageviews: 99, Visitors: 99})

	// Same shape as TestClosedDayThrottleSkipsThenConvergesToTheCorrectValue: a fresh
	// legacy_aggregator_state row, well inside legacyClosedDayInterval.
	seedLegacyAggregatorState(t, c, site.ID, date, 10*time.Second)

	agg.RunOnce(ctx)
	if got := readPageDaily(t, pd, site.ID, date); len(got) != 1 || got["/ghost"] != [2]int{99, 99} {
		t.Fatalf("after a cycle 10s inside the throttle window: page_daily[%s] = %v, want ONLY the untouched ghost sentinel {\"/ghost\":{99,99}} — page_daily was written for this closed day despite being well inside legacyClosedDayInterval", date, got)
	}

	// Elapse the throttle window without waiting for it, exactly as the daily_stats convergence
	// test does.
	seedLegacyAggregatorState(t, c, site.ID, date, 31*time.Minute)

	agg.RunOnce(ctx)
	got := readPageDaily(t, pd, site.ID, date)
	if _, stillThere := got["/ghost"]; stillThere {
		t.Fatalf("after the throttle interval elapsed: page_daily[/ghost] = %v, want pruned — the prune must run in the SAME cycle that unthrottles this closed day, not lag behind the upsert", got["/ghost"])
	}
	if got["/"] != [2]int{3, 3} {
		t.Fatalf("after the throttle interval elapsed: page_daily[/] = %v, want {3,3}", got["/"])
	}
}
