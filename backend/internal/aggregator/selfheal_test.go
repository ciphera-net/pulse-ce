package aggregator_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// healTestZone is deliberately a NEGATIVE-offset zone.
//
// The whole class of bug this change exists to prevent is a date bucketed in the wrong timezone,
// and a positive-offset zone hides half of it: with Europe/Brussels a UTC bucketing is wrong only
// for events between local midnight and the offset, whereas with America/New_York it is wrong for
// everything in the LAST few hours of the local day — which is where ordinary evening traffic sits.
// A negative offset also makes the wrong answer land on the day AFTER, so an off-by-one is visible
// rather than absorbed by the rolling window.
const healTestZone = "America/New_York"

// seedSiteInZone seeds a site pinned to a named timezone.
//
// dbtesting.SeedSite leaves `timezone` at its column default, and every date this package derives
// comes from that column, so a heal test that did not set it would be testing UTC against UTC and
// would pass with the bucketing bug present.
func seedSiteInZone(t *testing.T, c *database.Client, tz string) *database.Site {
	t.Helper()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, site.ID, tz); err != nil {
		t.Fatalf("pin site timezone: %v", err)
	}
	return site
}

// seedSessionPageviews seeds n pageviews for one session and returns the session id.
func seedSessionPageviews(t *testing.T, c *database.Client, siteID string, ts time.Time, n int) string {
	t.Helper()
	session := uuid.New().String()
	for i := 0; i < n; i++ {
		id := uuid.New().String()
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
			id, siteID, session, ts.Add(time.Duration(i)*time.Minute),
		); err != nil {
			t.Fatalf("seed pageview: %v", err)
		}
		t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	}
	return session
}

// freezePageDaily replaces a site-day's page_daily rows with ONE sentinel path carrying `sentinel`
// pageviews — the stale-row shape the legacy cycle's rewrite must repair. (These tests froze a
// daily_stats row until that table's writer was retired, D2/PULSE-236; page_daily is the table
// the cycle still writes, with the same heal and throttle rules — on ClickHouse only since the
// Postgres table was retired, so it is seeded into the in-memory writer the cycle writes to.)
//
// The sentinel is what makes the straddle assertable in BOTH directions: a day that gets
// recomputed loses it (its path has no events, so the rewrite tombstones it and writes the real
// paths), a day that is left alone keeps it. Asserting only that the changed day
// ended up correct would pass equally against an aggregator that rewrote all 90 days, which is the
// design explicitly rejected — it would be ~90x the write volume every 60 seconds and still not
// reach a backfill sweep.
func freezePageDaily(t *testing.T, pd *dbtesting.MemPageDaily, siteID, date string, sentinel int) {
	t.Helper()
	pd.Seed(siteID, date, database.PageDailyRow{Path: "/__stale_sentinel__", Pageviews: int64(sentinel), Visitors: int64(sentinel)})
}

// storedPageviews is the day's stored pageviews summed over its paths, 0 when it holds no row.
func storedPageviews(t *testing.T, pd *dbtesting.MemPageDaily, siteID, date string) int {
	t.Helper()
	var got int
	for _, r := range pd.Day(siteID, date) {
		got += int(r.Pageviews)
	}
	return got
}

// TestCycleHealsRetroactiveConvictionAndLeavesUnchangedDaysAlone is the straddle.
//
// WHAT IT PINS. `daily_stats` is a cache of `events` and the rolling window rewrites the last 3
// LOCAL days, sized against the delayed evaluator's ~24h horizon. The population sweep convicts
// across NINETY days in one pass, and a conviction marks the event — removing it from every live
// aggregate while the frozen daily_stats row goes on counting it. Measured on production 15-08-2026
// during one ORDINARY sweep: `diurnal_uniformity` marked 19 events across 15 distinct days back to
// 2026-06-04, drifting 16 site-days by a net −17 pageviews, which a human then cleared by hand.
//
// 🔴 BOTH HALVES ARE LOAD-BEARING and the second is the one that is easy to leave out:
//
//   - a site-day OLDER than recomputeDays whose conviction state changed IS recomputed;
//   - a site-day OLDER than recomputeDays whose conviction state did NOT change is LEFT ALONE.
//
// Without the second, the test cannot distinguish a targeted recompute from a full rewrite.
//
// The site is on a negative-offset zone and its traffic sits in the local evening, so every
// timestamp falls on a DIFFERENT UTC calendar day than the local day it belongs to. A `::date`
// cast or any UTC bucketing therefore heals the wrong row and the changed day keeps its sentinel.
// That is not a hypothetical failure: a per-site timezone change re-bucketing frozen rows is the
// root cause of the original 2026-07 drift, and on 12-08-2026 a hand-written `timestamp::date`
// reproduced it inside the verification of that drift's own repair.
//
// MUTATION CHECKS (this package is NOT reachable by scripts/mutate-cerberus.sh — its package list
// is ./internal/cerberus/... plus ./internal/api/ — so these have to be run by hand):
//
//   - delete the self-heal source from buildJobs → "changed" day keeps its sentinel;
//   - bucket the span with time.Date(..., time.UTC) instead of the site's location → the heal
//     lands on the following day and "changed" keeps its sentinel;
//   - drop the quarantined_events half of the UNION → still green here, because that half covers
//     the CERBERUS_MARK_DONT_DELETE=false path only; it is killed by
//     TestSelfHealSurvivesTheMoveStoragePath instead;
//   - make buildJobs enqueue every day in the lookback instead of the changed ones → "unchanged"
//     loses its sentinel.
func TestCycleHealsRetroactiveConvictionAndLeavesUnchangedDaysAlone(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := seedSiteInZone(t, c, healTestZone)
	ensurePartitions(t, c)

	loc, err := time.LoadLocation(healTestZone)
	if err != nil {
		t.Fatalf("load %s: %v", healTestZone, err)
	}
	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	// Two days well outside the rolling window. 20 and 25 days back are both far past
	// recomputeDays, so nothing but the self-heal can reach either of them.
	localNow := time.Now().In(loc)
	dayStart := func(back int) time.Time {
		d := localNow.AddDate(0, 0, -back)
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	}
	changed := dayStart(20)
	unchanged := dayStart(25)
	changedDate := changed.Format("2006-01-02")
	unchangedDate := unchanged.Format("2006-01-02")

	// 21:00 local. In America/New_York that is 01:00 or 02:00 UTC the NEXT calendar day, so a UTC
	// bucketing puts every one of these events on the wrong date.
	evening := func(d time.Time) time.Time { return d.Add(21 * time.Hour) }
	if evening(changed).UTC().Format("2006-01-02") == changedDate {
		t.Fatalf("fixture is not exercising the timezone: %s local maps to the same UTC date %s — "+
			"a UTC bucketing bug would pass unnoticed", evening(changed), changedDate)
	}

	// The changed day: 3 pageviews that stay, 2 that get convicted.
	seedSessionPageviews(t, c, site.ID, evening(changed), 3)
	convicted := seedSessionPageviews(t, c, site.ID, evening(changed), 2)
	// The unchanged day: 4 pageviews, nothing decided about them.
	seedSessionPageviews(t, c, site.ID, evening(unchanged), 4)

	// Both days are frozen at a value that is wrong for both, so "correct" and "untouched" are
	// distinguishable outcomes rather than the same number.
	freezePageDaily(t, pd, site.ID, changedDate, 99)
	freezePageDaily(t, pd, site.ID, unchangedDate, 99)

	// What the previous filter's conviction wrote: the verdict, the mark on the events AND the
	// cerberus_decisions row, which is the thing the self-heal reads (dbtesting.ConvictPrevious).
	if marked, _ := dbtesting.ConvictPrevious(t, c, site.ID, convicted); marked != 2 {
		t.Fatalf("the conviction marked %d events, want 2 — the fixture did not convict what the test assumes", marked)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	agg.RunOnce(ctx)

	if got := storedPageviews(t, pd, site.ID, changedDate); got != 3 {
		t.Errorf("changed day %s stored pageviews = %d, want 3.\n"+
			"A conviction %d days back marked 2 of its 5 events, so the frozen row now counts traffic "+
			"no live aggregate can see. If this is still 99 the self-heal did not reach the day; if it "+
			"is 5 the recompute ran but the conviction filter did not; if the row is missing the heal "+
			"was bucketed in UTC and wrote %s instead.",
			changedDate, got, 20, evening(changed).UTC().Format("2006-01-02"))
	}

	if got := storedPageviews(t, pd, site.ID, unchangedDate); got != 99 {
		t.Errorf("unchanged day %s stored pageviews = %d, want the sentinel 99.\n"+
			"Nothing was decided about this day, so nothing may rewrite it. Losing the sentinel means "+
			"the cycle is rewriting days by RECENCY rather than by what CHANGED — which is the ~90x "+
			"write amplification this design exists to avoid, and it would still not reach a backfill "+
			"sweep older than the lookback.", unchangedDate, got)
	}

	// A UTC bucketing would have written the heal one day later. Assert the absence explicitly so
	// the failure names the cause instead of leaving it to be inferred.
	utcDate := evening(changed).UTC().Format("2006-01-02")
	if strays := len(pd.Day(site.ID, utcDate)); strays != 0 {
		t.Errorf("a page_daily row exists at the UTC date %s for a site on %s — the heal bucketed "+
			"the span in UTC instead of the site's own timezone, which is the exact fault that froze "+
			"the 2026-07 drift into daily_stats", utcDate, healTestZone)
	}

	t.Run("idempotent", func(t *testing.T) {
		// The lookback is fixed rather than a cursor, so the same decisions are re-derived on every
		// cycle — ~2,880 times over 48h at a 60s interval. That is only affordable because the
		// recompute is an idempotent UPSERT; if a second pass moved a number, the design would be
		// re-counting rather than re-deriving.
		agg.RunOnce(ctx)

		if got := storedPageviews(t, pd, site.ID, changedDate); got != 3 {
			t.Errorf("changed day %s = %d after a second cycle, want a stable 3", changedDate, got)
		}
		if got := storedPageviews(t, pd, site.ID, unchangedDate); got != 99 {
			t.Errorf("unchanged day %s = %d after a second cycle, want the sentinel 99", unchangedDate, got)
		}
	})
}

// TestCycleHealsARelease pins the other direction, which is the half a conviction-shaped test
// misses.
//
// A release unmarks the events and writes `action='restore'` ledger rows. The traffic becomes
// visible again, so the frozen daily_stats row now UNDERSTATES rather than overstates — and an
// understatement is the more dangerous of the two, because it looks like a quiet week rather than
// like a bug.
//
// 🔴 The original quarantine decision is aged out of the lookback FIRST. Without that this test
// passes on the strength of the conviction row alone and asserts nothing about restores at all: the
// day would be enqueued either way. Aging it out leaves the restore as the only decision inside the
// window, so the assertion has exactly one possible cause.
//
// MUTATION CHECK: filter the ledger read to `action = 'quarantine'` and this fails while the
// conviction test above stays green.
func TestCycleHealsARelease(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := seedSiteInZone(t, c, healTestZone)
	ensurePartitions(t, c)

	loc, err := time.LoadLocation(healTestZone)
	if err != nil {
		t.Fatalf("load %s: %v", healTestZone, err)
	}
	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	localNow := time.Now().In(loc)
	d := localNow.AddDate(0, 0, -30)
	day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	date := day.Format("2006-01-02")
	evening := day.Add(21 * time.Hour)

	session := seedSessionPageviews(t, c, site.ID, evening, 4)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	dbtesting.ConvictPrevious(t, c, site.ID, session)

	// The day is frozen at 0, as it would be after the cycle that followed the conviction.
	freezePageDaily(t, pd, site.ID, date, 0)

	// Push the conviction out of the lookback so only the restore can explain a heal.
	if _, err := c.DB().Exec(
		`UPDATE cerberus_decisions SET decided_at = NOW() - INTERVAL '5 days'
		 WHERE site_id = $1 AND action = 'quarantine'`, site.ID); err != nil {
		t.Fatalf("age out the conviction: %v", err)
	}

	dbtesting.ReleasePrevious(t, c, site.ID, session)

	agg.RunOnce(ctx)

	if got := storedPageviews(t, pd, site.ID, date); got != 4 {
		t.Errorf("released day %s stored pageviews = %d, want 4.\n"+
			"The conviction was withdrawn, so these 4 events are visible to every live aggregate again "+
			"while the frozen row still reads 0. A ledger read that only looks at convictions leaves "+
			"the customer's own traffic missing from their history with nothing to signal it.", date, got)
	}
}

// TestSelfHealReachesASiteTheDiscoveryQueryCannotSee pins the gap between the two job sources.
//
// The site-discovery query selects sites with events in the last recomputeDays+1 UTC days. A site
// whose only affected traffic is months old is simply not in that list — so enqueuing heal days
// from `siteIDs`, or resolving timezones for `siteIDs` only, would silently drop exactly the case
// the self-heal was built for: the OLDER half of a retroactive sweep. On 11-08-2026 that half was
// 48 site-days reaching back to 2026-05-14.
//
// The site here has NO recent traffic at all, so if the heal is reachable only through the
// discovery list this test fails and the conviction test above still passes.
//
// MUTATION CHECKS: pass `siteIDs` to GetSiteTimezones instead of timezoneSiteIDs → the site
// defaults to UTC and the heal lands on the wrong date; iterate `siteIDs` instead of the spans when
// enqueuing heal days → the row keeps its sentinel.
func TestSelfHealReachesASiteTheDiscoveryQueryCannotSee(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := seedSiteInZone(t, c, healTestZone)
	ensurePartitions(t, c)

	loc, err := time.LoadLocation(healTestZone)
	if err != nil {
		t.Fatalf("load %s: %v", healTestZone, err)
	}
	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	localNow := time.Now().In(loc)
	d := localNow.AddDate(0, 0, -40)
	day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	date := day.Format("2006-01-02")

	seedSessionPageviews(t, c, site.ID, day.Add(21*time.Hour), 6)
	convicted := seedSessionPageviews(t, c, site.ID, day.Add(21*time.Hour), 2)
	freezePageDaily(t, pd, site.ID, date, 99)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	// Guard the premise: this site must be invisible to the discovery window, or the test proves
	// nothing about the gap it is named for.
	var recent int
	if err := c.DB().QueryRow(
		`SELECT count(*) FROM events WHERE site_id = $1 AND timestamp >= NOW() - INTERVAL '4 days'`,
		site.ID).Scan(&recent); err != nil {
		t.Fatalf("check discovery premise: %v", err)
	}
	if recent != 0 {
		t.Fatalf("fixture has %d events inside the discovery window — the site would be selected "+
			"anyway and this test would pass without exercising the gap", recent)
	}

	dbtesting.ConvictPrevious(t, c, site.ID, convicted)

	agg.RunOnce(ctx)

	if got := storedPageviews(t, pd, site.ID, date); got != 6 {
		t.Errorf("stored pageviews = %d for %s, want 6.\n"+
			"This site has no traffic inside the discovery window, so it is absent from `siteIDs`. If "+
			"the row still reads 99 the heal is reachable only through that list, which drops the older "+
			"half of every retroactive sweep — the half that was 48 site-days on 11-08-2026.", got, date)
	}
}

// TestMoveStoragePathIsInvisibleToTheSelfHeal is a TRIPWIRE, not an endorsement.
//
// It pins a real limitation so that it is a documented, tested boundary rather than something the
// next person discovers from a drift alert.
//
// TestSelfHealCoversEveryDayASessionSpans pins that the span is a SPAN.
//
// A visit that starts at 23:40 and ends at 00:20 is two `daily_stats` rows, and convicting it
// invalidates both. Deriving only one date from the session — its first event, or its last — heals
// one row and leaves the other permanently wrong, which is the same failure this whole change
// exists to remove, just one day narrower.
//
// This is why convictionChangedSpans returns MIN and MAX rather than a single timestamp, and why
// buildJobs walks the days between them. It is also the reason the walk is capped: a session_id
// that spans months is a client recycling an identifier, and expanding it verbatim would enqueue
// every day in between.
//
// MUTATION CHECKS: return MAX for both bounds, or MIN for both → one of the two days keeps its
// sentinel. Set maxSelfHealDaysPerSession to 1 → the later day keeps its sentinel.
func TestSelfHealCoversEveryDayASessionSpans(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := seedSiteInZone(t, c, healTestZone)
	ensurePartitions(t, c)

	loc, err := time.LoadLocation(healTestZone)
	if err != nil {
		t.Fatalf("load %s: %v", healTestZone, err)
	}
	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	localNow := time.Now().In(loc)
	d := localNow.AddDate(0, 0, -22)
	first := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	second := first.AddDate(0, 0, 1)
	firstDate := first.Format("2006-01-02")
	secondDate := second.Format("2006-01-02")

	// Clean traffic on both days, so a healed day has a distinctive non-zero value.
	seedSessionPageviews(t, c, site.ID, first.Add(20*time.Hour), 2)
	seedSessionPageviews(t, c, site.ID, second.Add(10*time.Hour), 7)

	// One session straddling local midnight: 23:40 and 00:20.
	session := uuid.New().String()
	for _, ts := range []time.Time{first.Add(23*time.Hour + 40*time.Minute), second.Add(20 * time.Minute)} {
		id := uuid.New().String()
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
			id, site.ID, session, ts); err != nil {
			t.Fatalf("seed straddling pageview: %v", err)
		}
		t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	}

	freezePageDaily(t, pd, site.ID, firstDate, 99)
	freezePageDaily(t, pd, site.ID, secondDate, 99)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	dbtesting.ConvictPrevious(t, c, site.ID, session)

	agg.RunOnce(ctx)

	if got := storedPageviews(t, pd, site.ID, firstDate); got != 2 {
		t.Errorf("first day %s stored pageviews = %d, want 2 — the session's EARLIER day was not "+
			"healed, so the span is being derived from its last event only", firstDate, got)
	}
	if got := storedPageviews(t, pd, site.ID, secondDate); got != 7 {
		t.Errorf("second day %s stored pageviews = %d, want 7 — the session's LATER day was not "+
			"healed, so the span is being derived from its first event only", secondDate, got)
	}
}

// TestSelfHealPicksUpAConvictionRecordedInsideTheGateWindowOnTheNextDuePass is PR-1's L2a DB-
// backed proof for the aggregator.go side (selfheal.go's convictionSpanCache): a conviction
// decided WHILE the gate is still serving a cached (pre-conviction) result is not lost — it
// shows up STALE for up to convictionScanInterval, then heals on the next pass the gate
// actually computes on.
//
// The day under test is far outside recomputeDays (20 days back, same margin the other self-heal
// tests in this file use), so the ROLLING window cannot be what rewrites it — only the
// conviction-span derivation can, which is what makes the staleness window in the middle of this
// test attributable to the gate and not to the ordinary 3-day rewrite.
//
// MUTATION CHECKS (run by hand): set convictionScanInterval to 0 → the "still stale" assertion
// at t0+1min fails (it heals immediately instead of staying cached). Remove the
// `now.Sub(c.computedAt) < convictionScanInterval` disjunct so the cache never expires → the
// final assertion at t0+6min fails (the day never heals at all, which is the "never-recompute"
// shape L2a's own test item (3) asks to rule out).
func TestSelfHealPicksUpAConvictionRecordedInsideTheGateWindowOnTheNextDuePass(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := seedSiteInZone(t, c, healTestZone)
	ensurePartitions(t, c)

	loc, err := time.LoadLocation(healTestZone)
	if err != nil {
		t.Fatalf("load %s: %v", healTestZone, err)
	}
	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	localNow := time.Now().In(loc)
	d := localNow.AddDate(0, 0, -20)
	day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	date := day.Format("2006-01-02")
	evening := day.Add(21 * time.Hour)

	seedSessionPageviews(t, c, site.ID, evening, 3)
	convicted := seedSessionPageviews(t, c, site.ID, evening, 2)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	// The day is 20 days back — outside the rolling window and with no conviction yet to drive
	// the self-heal — so nothing in the production code path would write it on its own. Freeze
	// it at the correct pre-conviction value (5 = 3 clean + 2 not-yet-convicted), exactly as if
	// an earlier pass (long before this gate existed) had written it, the same device every
	// other heal test in this file uses.
	freezePageDaily(t, pd, site.ID, date, 5)

	// Pass 1 (t0): nothing decided yet, so there is nothing to heal — this call's only job is to
	// prime the gate (hasRun=true, computedAt=t0) on an EMPTY span list, leaving the frozen 5
	// untouched.
	t0 := time.Now()
	agg.RunOnceAt(ctx, t0)
	if got := storedPageviews(t, pd, site.ID, date); got != 5 {
		t.Fatalf("precondition: day %s = %d after pass 1 (nothing convicted yet), want the frozen 5", date, got)
	}

	// Convict INSIDE the gate window (one minute after t0, well under convictionScanInterval).
	if marked, _ := dbtesting.ConvictPrevious(t, c, site.ID, convicted); marked != 2 {
		t.Fatalf("the conviction marked %d events, want 2", marked)
	}

	// Pass 2 (t0+1min): the gate is not due (< convictionScanInterval since t0), so it serves
	// the CACHED, pre-conviction (empty) span list — meaning this conviction is not derived
	// yet, and the day must still read the frozen 5. This is the deliberate staleness PR-1
	// accepts.
	agg.RunOnceAt(ctx, t0.Add(time.Minute))
	if got := storedPageviews(t, pd, site.ID, date); got != 5 {
		t.Errorf("day %s = %d one minute after the conviction, want it to STILL read 5 — "+
			"the gate should be serving its pre-conviction cache for up to convictionScanInterval, "+
			"not re-deriving on every pass", date, got)
	}

	// Pass 3 (t0+6min): past convictionScanInterval since t0, so the gate is due again, derives
	// fresh, finds the conviction, and the day heals down to 3.
	agg.RunOnceAt(ctx, t0.Add(6*time.Minute))
	if got := storedPageviews(t, pd, site.ID, date); got != 3 {
		t.Errorf("day %s = %d six minutes after the conviction, want 3 — the gate should be due "+
			"again by now and the conviction should have been derived and healed", date, got)
	}
}
