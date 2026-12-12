package database_test

import (
	"context"
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════
// PUL-17 — the hour series on a DST night, raw ClickHouse build.
// ══════════════════════════════════════════════════════════════════════════
//
// The raw build's hour grid walks real hours (25 on a fall-back day, 23 on spring-forward), like
// per-day state's mergeSeriesHour. Until PUL-17 it rendered each bucket through its wall-clock
// digits for rebindWallClock, so a fall-back night's 02:00 CEST and 02:00 CET came out with ONE
// timestamp: a duplicated point on the hourly chart. Postgres' hour branch generates wall-clock
// hours (24 on both nights), so the engines differ on the DST hour by design and must agree on
// every other one. Windows are in the PAST (a future window compares two empty series).

// TestCHDashboardHourSeriesFallBackDST: 26-10-2025 in Europe/Brussels, two sessions on the repeated
// 02:xx hour, one before it.
func TestCHDashboardHourSeriesFallBackDST(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	ctx := context.Background()
	start := time.Date(2025, time.October, 26, 0, 0, 0, 0, rrLoc) // 25-10 22:00 UTC
	end := time.Date(2025, time.October, 27, 0, 0, 0, 0, rrLoc).Add(-time.Microsecond)
	ensureVisitorEquivPartition(t, c, start)
	utc := func(h, m int) time.Time { return time.Date(2025, time.October, 26, h, m, 0, 0, time.UTC) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hfb-cest", visitorID: "hfb-v1", path: "/a", ts: utc(0, 30), engagedDuration: rrF64(4)}) // 02:30 CEST
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hfb-cet", visitorID: "hfb-v2", path: "/b", ts: utc(1, 30), engagedDuration: rrF64(6)})  // 02:30 CET
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hfb-cet", visitorID: "hfb-v2", path: "/c", ts: utc(1, 40), engagedDuration: rrF64(9)})  // 02:40 CET
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hfb-day", visitorID: "hfb-v3", path: "/a", ts: utc(9, 0), engagedDuration: rrF64(12)})  // 10:00 CET
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	cc := chClient(t)

	hour := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	seriesRealSteps(t, hour.DailyStats, start, time.Hour, 25)
	cest, cet := hour.DailyStats[2], hour.DailyStats[3] // 00:00 UTC and 01:00 UTC
	if cest.Date.Equal(cet.Date) {
		t.Fatalf("the two 02:00 hours share one timestamp %s", cest.Date.Format(time.RFC3339))
	}
	if cest.Date.Format("15:04 -0700") != "02:00 +0200" || cest.Pageviews != 1 {
		t.Errorf("02:00 CEST bucket = %s with %d pageviews, want 02:00 +0200 with 1", cest.Date.Format(time.RFC3339), cest.Pageviews)
	}
	if cet.Date.Format("15:04 -0700") != "02:00 +0100" || cet.Pageviews != 2 {
		t.Errorf("02:00 CET bucket = %s with %d pageviews, want 02:00 +0100 with 2", cet.Date.Format(time.RFC3339), cet.Pageviews)
	}
	pg, err := c.GetTimeSeriesStats(ctx, siteID, start, end, "hour", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	seriesAgreeOutsideWallLabels(t, hour.DailyStats, pg, start, time.Hour, func(l time.Time) bool { return l.Hour() == 2 })

	// The day grain has no DST ambiguity: the whole build agrees with Postgres.
	day := chBuildExplicit(t, cc, siteID, start, end, "day", 10, false)
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "day", 10, 250, 100, false, day)
}

// TestCHDashboardHourSeriesSpringForwardDST: 29-03-2026, 23 real hours; Postgres adds a 02:00 no
// instant maps to.
func TestCHDashboardHourSeriesSpringForwardDST(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	ctx := context.Background()
	start := time.Date(2026, time.March, 29, 0, 0, 0, 0, rrLoc) // 28-03 23:00 UTC
	end := time.Date(2026, time.March, 30, 0, 0, 0, 0, rrLoc).Add(-time.Microsecond)
	ensureVisitorEquivPartition(t, c, start)
	ensureVisitorEquivPartition(t, c, end)
	utc := func(h, m int) time.Time { return time.Date(2026, time.March, 29, h, m, 0, 0, time.UTC) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hsf-1", visitorID: "hsf-v1", path: "/a", ts: utc(0, 50), engagedDuration: rrF64(3)}) // 01:50 CET
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hsf-1", visitorID: "hsf-v1", path: "/b", ts: utc(1, 10), engagedDuration: rrF64(5)}) // 03:10 CEST
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hsf-2", visitorID: "hsf-v2", path: "/a", ts: utc(12, 0)})                            // 14:00 CEST
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	cc := chClient(t)

	hour := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	seriesRealSteps(t, hour.DailyStats, start, time.Hour, 23)
	pg, err := c.GetTimeSeriesStats(ctx, siteID, start, end, "hour", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	seriesAgreeOutsideWallLabels(t, hour.DailyStats, pg, start, time.Hour, func(l time.Time) bool { return l.Hour() == 2 })

	day := chBuildExplicit(t, cc, siteID, start, end, "day", 10, false)
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "day", 10, 250, 100, false, day)
}
