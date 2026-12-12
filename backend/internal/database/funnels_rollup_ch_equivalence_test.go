package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestFunnelDailyWriterRoutesThroughClickHouse (PULSE-333 phase 2): with the funnel_daily surface
// on, QueryFunnelDayStatsTx — the funnels rollup writer's own day read (writeOneFunnelDay) —
// is served by ClickHouse (database.FunnelDayCHSQL via the EXACT-wait FunnelDailyCHArm) and must
// equal the unchanged Postgres leaf: reach counts and the raw per-step transition-time samples,
// element for element, for the SAME funnel and day.
//
// Covers: a non-UTC site timezone (rrSetup's Europe/Brussels), the EU DST fall-back day
// (25-10-2026, a 25-hour site-local day — the exact fixture TestGetFunnelDayStatsHonoursDST
// FallBackMargin already proves the Postgres primitive handles correctly, reused here to prove
// the ClickHouse arm agrees with it rather than re-deriving a second DST case), and an empty day
// (no funnel traffic at all). funnel_daily's reach counts are additive ACROSS days by design (a
// session cannot span two site-local days — funnels_day.go's sumFunnelDayStats doc comment), so
// the per-day independence this test checks (day1's traffic must not leak into day2's or the
// empty day's counts) is the relevant non-additivity property here, not a visitor sketch.
func TestFunnelDailyWriterRoutesThroughClickHouse(t *testing.T) {
	// A DST test: pinned to Brussels (rrSetupIn), never the night-safe zone rrSetup would pick. Its days
	// are all in the past (rrDayStart(10) and 25-10-2026), so it is safe at any hour.
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	cc := chClient(t)
	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}

	// Day 1: an ordinary closed day. Two entrants (f1, f2); only f1 reaches step 2.
	// It and the empty day five days before it are kept off the fixed DST day 2
	// below and the day after it (where f3 completes): with a plain rrDayStart(10),
	// ten days back WAS 25-10-2026 on 04-11-2026, both days' sessions landed on one
	// date, and the day-1 self-check read 3 entrants.
	dstDay := time.Date(2026, 10, 25, 0, 0, 0, 0, rrLoc)
	nearDST := func(d time.Time) bool {
		return d.Equal(dstDay) || d.Equal(dstDay.AddDate(0, 0, 1))
	}
	ago := 10
	for nearDST(rrDayStart(ago)) || nearDST(rrDayStart(ago).AddDate(0, 0, -5)) {
		ago++
	}
	day1 := rrDayStart(ago)
	end1 := day1.AddDate(0, 0, 1)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("f1"), eventName: "pageview", path: "/", ts: day1.Add(time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("f1"), eventName: "pageview", path: "/pricing", ts: day1.Add(time.Hour + 5*time.Minute)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("f2"), eventName: "pageview", path: "/", ts: day1.Add(2 * time.Hour)})

	// Day 2: the EU DST fall-back day, 25-10-2026 (rrLoc is Europe/Brussels — pinned by rrSetupIn above
	// timezone) — a 25-hour site-local day. The entrant's completion lands 25h50m after entry,
	// inside funnelScanLookahead's 26h margin but past a naive 24h one, exactly
	// TestGetFunnelDayStatsHonoursDSTFallBackMargin's own fixture.
	day2 := dstDay
	end2 := day2.AddDate(0, 0, 1)
	if got := end2.Sub(day2); got != 25*time.Hour {
		t.Fatalf("fixture self-check: 25-10-2026 in %s must be a 25h day, got %s", rrLoc, got)
	}
	entry := day2.Add(30 * time.Minute)
	completion := entry.Add(25*time.Hour + 50*time.Minute)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("f3"), eventName: "pageview", path: "/", ts: entry})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("f3"), eventName: "pageview", path: "/pricing", ts: completion})

	// An empty day: no traffic at all.
	emptyDay := day1.AddDate(0, 0, -5)
	emptyEnd := emptyDay.AddDate(0, 0, 1)

	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	readStart := time.Now().UTC()
	runPG := func(day, end time.Time) *database.FunnelDayRollup {
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		got, err := database.QueryFunnelDayStatsTx(ctx, tx, siteID, steps, nil, day, end, readStart)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want1 := runPG(day1, end1)
	want2 := runPG(day2, end2)
	wantEmpty := runPG(emptyDay, emptyEnd)

	if want1.Reached[0] != 2 || want1.Reached[1] != 1 {
		t.Fatalf("fixture self-check day1: %+v", want1)
	}
	if want2.Reached[0] != 1 || want2.Reached[1] != 1 {
		t.Fatalf("fixture self-check day2 (DST fall-back): %+v", want2)
	}
	wantSeconds := (25*time.Hour + 50*time.Minute).Seconds()
	if len(want2.FromPrevTimes[1]) != 1 || want2.FromPrevTimes[1][0] != wantSeconds {
		t.Fatalf("fixture self-check day2 transition seconds: %+v, want [%v]", want2.FromPrevTimes[1], wantSeconds)
	}
	if want1.Reached[0] != 0 && want2.Reached[0] == want1.Reached[0]+1 {
		// Sanity only: day2's own entrant must not include day1's — distinct days, distinct counts.
		t.Fatalf("day2 reach looks like it absorbed day1's entrants: day1=%d day2=%d", want1.Reached[0], want2.Reached[0])
	}
	if wantEmpty.Reached[0] != 0 || wantEmpty.Reached[1] != 0 {
		t.Fatalf("fixture self-check empty day: %+v, want all zero", wantEmpty)
	}

	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetFunnelDailyCHArm(cc.FunnelDailyCHArm(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHFunnelDailySurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetFunnelDailyCHArm(nil); database.SetCHReadModeResolver(nil) })

	chCtx := analytics.WithSurface(ctx, database.CHFunnelDailySurface)
	runCH := func(day, end time.Time, want *database.FunnelDayRollup) {
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelDailySurface, "clickhouse", "ok"))
		got, err := database.QueryFunnelDayStatsTx(chCtx, tx, siteID, steps, nil, day, end, readStart)
		if err != nil {
			t.Fatal(err)
		}
		if ok := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelDailySurface, "clickhouse", "ok")); ok != okBefore+1 {
			t.Fatalf("clickhouse ok %v -> %v: the read was not served by ClickHouse", okBefore, ok)
		}
		if mustJSON(got) != mustJSON(want) {
			t.Fatalf("ClickHouse %+v, Postgres %+v", got, want)
		}
	}
	runCH(day1, end1, want1)
	runCH(day2, end2, want2)
	runCH(emptyDay, emptyEnd, wantEmpty)
}
