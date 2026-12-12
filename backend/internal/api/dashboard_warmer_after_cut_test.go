package api

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestDashboardWarmerWarmsAfterTheCutWithNoReplica: after the ingest cut, with NO read replica
// (postgres-main is one instance since Phase 6), the warmer still keeps Today warm. Its key builds on
// ClickHouse and is cached, and a pass gets past the gate instead of ending skipped_replica. Measured
// 13-10-2026: gated on the replica alone, the warmer skipped every pass from 12-10 ~20:00 UTC, and
// /dashboard requests under 100 ms fell from 52–96 % to 26–30 %.
//
// Control: with the cut off, the same warm writes nothing (the pre-cut rule, replica-only reads, is
// unchanged).
//
// Mutation 1: warmGateOpen back to `return w.db.ReplicaHealthy()`: the cut-on warm ends
// skipped_replica with no entry, and the pass never sets the keys gauge.
// Mutation 2: warmReadCtx back to `return database.WithReplicaOnly(ctx)`: the site lookup is refused
// (no replica), the warm ends skipped_site with no entry.
func TestDashboardWarmerWarmsAfterTheCutWithNoReplica(t *testing.T) {
	statsE2EResetRouter(t)
	db, _, siteID, cc, _ := statsE2ESetup(t, 0)
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	cergResetLiveGate()
	t.Cleanup(cergResetLiveGate)
	SetDashboardCHGateConfig(745*time.Hour, 2, 50*time.Millisecond)
	cutInstallRouter(t, cc)
	if db.ReplicaHealthy() {
		t.Fatal("setup: a read replica is configured; this test needs none")
	}
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })

	ctx := context.Background()
	dashboardCache, lock, _ := newWarmerDeps(t)
	site, err := db.GetSiteByID(ctx, siteID)
	if err != nil {
		t.Fatal(err)
	}
	key := cache.TodayDashboardKey{SiteID: siteID, Interval: "hour", Limit: 10}
	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	outcome := func(o string) float64 { return testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues(o)) }
	outcomes := []string{"ok", "error", "skipped_fresh", "skipped_lock", "skipped_replica", "skipped_site",
		"skipped_inflight", "skipped_busy", "skipped_backoff", "skipped_yield"}
	snapshot := func() map[string]float64 {
		m := map[string]float64{}
		for _, o := range outcomes {
			m[o] = outcome(o)
		}
		return m
	}
	moved := func(before map[string]float64) map[string]float64 {
		m := map[string]float64{}
		for _, o := range outcomes {
			if d := outcome(o) - before[o]; d != 0 {
				m[o] = d
			}
		}
		return m
	}

	database.SetPostgresEventsRetired(false)
	okBefore := outcome("ok")
	warmer.warmOne(ctx, key)
	if d := outcome("ok") - okBefore; d != 0 {
		t.Fatalf("control (cut off, no replica): ok delta = %v, want 0", d)
	}
	if _, found := dashboardCache.GetDashboard(ctx, siteID, startF, endF, cacheInterval, 10, ""); found {
		t.Fatal("control (cut off, no replica): the warm wrote an entry; before the cut it must not read the primary")
	}

	database.SetPostgresEventsRetired(true)
	before := snapshot()
	warmer.warmOne(ctx, key)
	if got := moved(before); len(got) != 1 || got["ok"] != 1 {
		t.Fatalf("cut on, no replica: outcomes moved %v, want exactly ok +1", got)
	}
	if _, found := dashboardCache.GetDashboard(ctx, siteID, startF, endF, cacheInterval, 10, ""); !found {
		t.Fatal("cut on, no replica: the warm reported ok but wrote no cache entry")
	}

	dashboardCache.TouchTodayDashboard(ctx, siteID, "hour", 10)
	metrics.DashboardWarmerKeys.Set(-1)
	replicaBefore := outcome("skipped_replica")
	warmer.runPass(ctx)
	if d := outcome("skipped_replica") - replicaBefore; d != 0 {
		t.Fatalf("cut on, no replica: the pass ended skipped_replica (+%v)", d)
	}
	if g := testutil.ToFloat64(metrics.DashboardWarmerKeys); g != 1 {
		t.Fatalf("cut on, no replica: keys gauge = %v, want 1 (the pass never got past its gate)", g)
	}
}
