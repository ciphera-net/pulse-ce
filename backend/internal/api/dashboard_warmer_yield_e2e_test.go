package api

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestDashboardWarmerYieldsToLiveAndNeverBuildsOnPostgres (PULSE-313), end to end through the real
// buildDashboard on real Postgres and ClickHouse: with one of the gate's two slots held by live
// traffic, the warmer's Today build is turned away and the warm is SKIPPED — no cache entry, which
// a fall-through to the Postgres per-card build would have written (the site has data in both
// engines). With the gate free again, the same warm builds on ClickHouse and writes the entry.
//
// Mutation: drop the `in.background && errors.Is(chErr, errBackgroundYielded)` return from
// buildDashboard and the first warm falls through to Postgres and caches an entry ("ok").
func TestDashboardWarmerYieldsToLiveAndNeverBuildsOnPostgres(t *testing.T) {
	statsE2EResetRouter(t)
	db, _, siteID, cc, _ := statsE2ESetup(t, 0)
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	cergResetLiveGate()
	t.Cleanup(cergResetLiveGate)
	SetDashboardCHGateConfig(745*time.Hour, 2, 50*time.Millisecond)

	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)
	site, err := db.GetSiteByID(context.Background(), siteID)
	if err != nil {
		t.Fatal(err)
	}
	key := cache.TodayDashboardKey{SiteID: siteID, Interval: "hour", Limit: 10}
	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")

	release, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("priming live acquire: %v", err)
	}
	yieldBefore := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("skipped_yield"))
	warmer.warmOne(context.Background(), key)
	release()

	if d := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("skipped_yield")) - yieldBefore; d != 1 {
		t.Fatalf("skipped_yield delta = %v, want 1", d)
	}
	if _, found := dashboardCache.GetDashboard(context.Background(), siteID, startF, endF, cacheInterval, 10, ""); found {
		t.Fatal("the yielded warm wrote a cache entry: it was built somewhere (Postgres) instead of skipped")
	}

	okBefore := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("ok"))
	warmer.warmOne(context.Background(), key)
	if d := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("ok")) - okBefore; d != 1 {
		t.Fatalf("ok delta = %v, want 1 once the gate is free", d)
	}
	if _, found := dashboardCache.GetDashboard(context.Background(), siteID, startF, endF, cacheInterval, 10, ""); !found {
		t.Fatal("the warm with a free gate wrote no cache entry")
	}
}
