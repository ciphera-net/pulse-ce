package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-313: a background build (the dashboard warmer) yields the ClickHouse live-concurrency gate
// to live traffic — it never waits for a slot and never takes the last one — and a refused warm is
// skipped, never rebuilt on Postgres.

// backgroundGateHarness: a 2-slot gate, the watermark pre-wait stubbed out, and a client nothing
// listens on, so a build that gets past the gate fails on the dial ("it built") and a refused one
// returns errBackgroundYielded ("it yielded").
func backgroundGateHarness(t *testing.T) *chdash.Client {
	t.Helper()
	cergResetLiveGate()
	t.Cleanup(cergResetLiveGate)
	SetDashboardCHGateConfig(time.Hour, 2, 20*time.Millisecond)
	orig := dashboardCHPreWait
	dashboardCHPreWait = func(context.Context, *chdash.Client, time.Time, time.Duration) error { return nil }
	t.Cleanup(func() { dashboardCHPreWait = orig })
	return newUnreachableCHClient(t)
}

func backgroundGateInput() database.TodaySinglePassInput {
	now := time.Now()
	return database.TodaySinglePassInput{SiteID: "00000000-0000-0000-0000-000000000313",
		StartDate: now.Add(-time.Hour), EndDate: now.Add(-time.Minute), Limit: 10}
}

// Mutation: drop `|| isBackgroundBuild(bctx)` from gatedBuild and the "one live slot held" case
// takes the last slot and builds (dial error, not errBackgroundYielded); return gateErr instead of
// errBackgroundYielded and the busy-classification assertion still holds but the yield one fails.
func TestBackgroundBuildYieldsTheLiveGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		background bool
		liveHeld   int
		wantYield  bool
	}{
		{"background, one live slot held: yields", true, 1, true},
		{"background, gate free: takes a slot and builds", true, 0, false},
		{"live, one live slot held: takes the last slot (unchanged)", false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := backgroundGateHarness(t)
			for i := 0; i < tc.liveHeld; i++ {
				release, err := acquireDashboardCHLiveSlot(context.Background())
				if err != nil {
					t.Fatalf("priming live acquire: %v", err)
				}
				defer release()
			}
			ctx := context.Background()
			if tc.background {
				ctx = withBackgroundBuild(ctx)
			}
			in := backgroundGateInput()
			start := time.Now()
			_, err := sharedBuildOrDirect(ctx, DashboardEngineConfig{}, cc, in.SiteID, in, time.Now(), time.Second, nil, database.PageFilters{}, false, sharedBuildRawOnly)
			if got := errors.Is(err, errBackgroundYielded); got != tc.wantYield {
				t.Fatalf("yielded = %v (err %v), want %v", got, err, tc.wantYield)
			}
			if tc.wantYield {
				if !errors.Is(err, errDashboardCHBusy) {
					t.Fatal("errBackgroundYielded must classify as busy for a joining live request")
				}
				if elapsed := time.Since(start); elapsed > 15*time.Millisecond {
					t.Fatalf("a background build waited %s for the gate; it must never wait", elapsed)
				}
			} else if err == nil {
				t.Fatal("the build ran against an unreachable client and returned no error")
			}
		})
	}
}

// A shadow attempt keeps its own sentinel: the background branch must not change what shadow
// callers see. Mutation: return errBackgroundYielded unconditionally in gatedBuild's refusal and
// this fails.
func TestShadowRefusalKeepsItsOwnSentinel(t *testing.T) {
	cc := backgroundGateHarness(t)
	release, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	in := backgroundGateInput()
	ctx := withBackgroundBuild(analytics.MarkShadowRead(context.Background()))
	_, err = sharedBuildOrDirect(ctx, DashboardEngineConfig{}, cc, in.SiteID, in, time.Now(), time.Second, nil, database.PageFilters{}, false, sharedBuildRawOnly)
	if !errors.Is(err, analytics.ErrShadowLiveBusy) || errors.Is(err, errBackgroundYielded) {
		t.Fatalf("err = %v, want analytics.ErrShadowLiveBusy", err)
	}
}

// A yielded warm is skipped: counted as skipped_yield, no backoff, no failure, no cache write, and
// the next pass builds the key again.
//
// Mutation: drop the errBackgroundYielded branch from buildAndCache and the warm records a
// failure and a backoff (the second pass never calls buildFn).
func TestDashboardWarmerSkipsAYieldedBuildWithoutBackoff(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	key := cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10}

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	var calls int32
	warmer.buildFn = func(context.Context, *database.Client, *cache.DashboardCache, dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		atomic.AddInt32(&calls, 1)
		return nil, time.Now(), errBackgroundYielded
	}
	yieldBefore := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("skipped_yield"))
	errBefore := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("error"))

	warmer.warmOne(context.Background(), key)
	warmer.warmOne(context.Background(), key)

	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("buildFn called %d times, want 2 (a yielded warm must not back off)", got)
	}
	if d := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("skipped_yield")) - yieldBefore; d != 2 {
		t.Fatalf("skipped_yield delta = %v, want 2", d)
	}
	if d := testutil.ToFloat64(metrics.DashboardWarmerTotal.WithLabelValues("error")) - errBefore; d != 0 {
		t.Fatalf("error delta = %v, want 0", d)
	}
	if backingOff, err := lock.IsBackingOff(context.Background(), warmKeyID(key)); err != nil || backingOff {
		t.Fatalf("IsBackingOff = %v, %v; want false", backingOff, err)
	}
	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	if _, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, ""); found {
		t.Fatal("a yielded warm wrote a cache entry")
	}
}
