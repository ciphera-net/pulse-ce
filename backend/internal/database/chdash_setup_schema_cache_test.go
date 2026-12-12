package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestCHDashboardSetupSchemaCacheEquivalence (PUL-29): the second build of a statement creates each
// temporary table from the column list the first build learned (DESCRIBE) and fills it with
// INSERT … SELECT, so its SELECT is analysed once instead of twice (chdash setup_stage.go). Both builds
// must agree with the per-card ground truth: the cache changes how a table is created, never what it
// holds. Requires TEST_DATABASE_URL and TEST_CLICKHOUSE_ADDR.
func TestCHDashboardSetupSchemaCacheEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t) // a new client: an empty cache
	ctx := context.Background()

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-s1", visitorID: "sc-v1", path: "/a", browser: "Chrome", country: "BE",
		ts: rrTodayTS(3 * time.Hour), engagedDuration: rrF64(12), scrollDepth: rrF64(40)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-s1", visitorID: "sc-v1", path: "/b", browser: "Chrome", country: "BE",
		ts: rrTodayTS(3*time.Hour - 90*time.Second), engagedDuration: rrF64(30), scrollDepth: rrF64(80)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-s1", visitorID: "sc-v1", eventName: "signup", path: "/b",
		ts: rrTodayTS(3*time.Hour - 80*time.Second)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-s2", visitorID: "sc-v2", path: "/c", browser: "Firefox", country: "FR",
		ts: rrTodayTS(1 * time.Hour), engagedDuration: rrF64(5)})
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	count := func(outcome string) float64 { return testutil.ToFloat64(metrics.CHSetupSchemaTotal.WithLabelValues(outcome)) }
	stages := float64(len(database.TodaySinglePassClickHouseSetupSQL()))
	today := rrDayStart(0)

	learned0, hit0, evicted0 := count("learned"), count("hit"), count("evicted")
	first := chBuild(t, cc, siteID, "hour", 10, false)
	if got := count("learned") - learned0; got != stages {
		t.Fatalf("first build learned %v stages' columns, want %v (every stage, on a new client)", got, stages)
	}
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, first)

	second := chBuild(t, cc, siteID, "hour", 10, false)
	if got := count("hit") - hit0; got != stages {
		t.Fatalf("second build created %v stages from the cache, want %v", got, stages)
	}
	if got := count("evicted") - evicted0; got != 0 {
		t.Fatalf("%v cached stages failed their INSERT", got)
	}
	p224vCompareEverything(t, ctx, c, siteID, today, rrLiveEnd(today), rrTZ, "hour", 10, 250, 100, false, second)
}
