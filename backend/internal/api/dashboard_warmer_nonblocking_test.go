package api

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// dashboardWarmerOutcomeCount reads the current counter value for one outcome of
// pulse_dashboard_warmer_total, the same way internal/cache's ttlHistogramSampleCount reads a
// histogram's sample count — via the metric's own proto representation, since testutil's
// CollectAndCount counts metric FAMILIES on a Vec, not a single label's value.
func dashboardWarmerOutcomeCount(t *testing.T, outcome string) float64 {
	t.Helper()
	c, ok := metrics.DashboardWarmerTotal.WithLabelValues(outcome).(prometheus.Metric)
	if !ok {
		t.Fatalf("DashboardWarmerTotal.WithLabelValues(%q) is not a prometheus.Metric", outcome)
	}
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("write %q metric: %v", outcome, err)
	}
	return m.GetCounter().GetValue()
}

// TestDashboardWarmerSlowBuildDoesNotDelayAnotherKeysEvaluation is the PULSE-235 round-2 review
// finding 3 pin: Run() used to call runPass synchronously, and runPass wg.Wait()ed for every
// dispatched key's build to finish before returning — so one slow build (the busiest site's
// Today, measured 32-40s during the 02-10 peak) stretched the WHOLE pass, and every other key's
// re-check cadence degraded with it, because time.Ticker drops ticks nobody received in time
// rather than queuing them.
//
// Registers two keys, one deliberately slow (its build blocks on a channel this test controls)
// and one fast, via warmer.buildFn — a seam that makes one key's build controllably slow without
// touching the database layer. Fires TWO ticks (two direct runPass calls, each run in its own
// goroutine with a bounded wait so a still-blocking implementation reports a clear failure
// instead of hanging the test process) and asserts:
//
//  1. runPass (tick 1) returns almost immediately — it only DISPATCHES the slow build, never
//     waits for it.
//  2. The fast key is built within that same tick, not delayed behind the slow one.
//  3. runPass (tick 2), fired while the slow build from tick 1 is STILL in flight, also returns
//     promptly — the slow build does not stretch the SECOND pass either.
//  4. The slow key's build function is called exactly ONCE across both ticks — tick 2 recognises
//     it as already in flight and does not re-dispatch it.
//  5. Once released, the slow build completes and its entry is written normally.
//
// MUTATION CHECK: revert runPass to wg.Wait() for a per-pass-local semaphore's goroutines (its
// pre-round-2 shape) — assertion 1 fails outright (runPass blocks forever on the slow build,
// which is never released until AFTER the test's own 2s timeout on that first wait), reported as
// a clean t.Fatal rather than a hung test process.
func TestDashboardWarmerSlowBuildDoesNotDelayAnotherKeysEvaluation(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	siteSlow := dbtesting.SeedSite(t, db, orgID)
	siteFast := dbtesting.SeedSite(t, db, orgID)

	ctx := context.Background()
	dashboardCache.TouchTodayDashboard(ctx, siteSlow.ID, "hour", 10)
	dashboardCache.TouchTodayDashboard(ctx, siteFast.ID, "hour", 10)

	warmer := NewDashboardWarmer(db, dashboardCache, lock)

	var slowCalls, fastCalls int32
	slowStarted := make(chan struct{})
	var slowStartedOnce sync.Once
	slowRelease := make(chan struct{})
	warmer.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		if in.siteID == siteSlow.ID {
			atomic.AddInt32(&slowCalls, 1)
			slowStartedOnce.Do(func() { close(slowStarted) })
			select {
			case <-slowRelease:
			case <-bctx.Done():
				return nil, time.Now(), bctx.Err()
			}
			return &DashboardResponse{}, time.Now(), nil
		}
		atomic.AddInt32(&fastCalls, 1)
		return &DashboardResponse{}, time.Now(), nil
	}

	runPassWithBoundedWait := func(label string) {
		t.Helper()
		start := time.Now()
		done := make(chan struct{})
		go func() {
			warmer.runPass(ctx)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("runPass (%s) did not return within 2s — it is blocking on a dispatched build instead of only dispatching it", label)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("runPass (%s) took %v to return, want well under 500ms — dispatch itself should never wait on a build", label, elapsed)
		}
	}

	// Tick 1: both keys are missing, both due. The slow key's build starts and blocks; the fast
	// key's build completes inline within the dispatched goroutine almost immediately.
	runPassWithBoundedWait("tick 1")

	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the slow key's build never started")
	}

	startFFast, endFFast, cacheIntervalFast := resolveTodayKeyParts(t, siteFast.Timezone, "hour")
	deadline := time.Now().Add(1 * time.Second)
	for {
		if _, found := dashboardCache.GetDashboard(ctx, siteFast.ID, startFFast, endFFast, cacheIntervalFast, 10, ""); found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fast key was not built promptly in tick 1 — its evaluation was delayed behind the slow key's build")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Re-touch both (a real viewer would keep doing this) and fire the NEXT tick while the slow
	// build from tick 1 is still running.
	dashboardCache.TouchTodayDashboard(ctx, siteSlow.ID, "hour", 10)
	dashboardCache.TouchTodayDashboard(ctx, siteFast.ID, "hour", 10)

	runPassWithBoundedWait("tick 2, slow build from tick 1 still in flight")

	if got := atomic.LoadInt32(&slowCalls); got != 1 {
		t.Errorf("the slow key's build function was called %d times across two ticks, want exactly 1 — "+
			"a key already in flight must be skipped on the next tick, not re-dispatched", got)
	}

	close(slowRelease)

	startFSlow, endFSlow, cacheIntervalSlow := resolveTodayKeyParts(t, siteSlow.Timezone, "hour")
	deadline = time.Now().Add(2 * time.Second)
	for {
		if _, found := dashboardCache.GetDashboard(ctx, siteSlow.ID, startFSlow, endFSlow, cacheIntervalSlow, 10, ""); found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the slow key was never built after being released")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDashboardWarmerInflightKeyIsSkippedBeforeAnyLookup pins the cheap half of finding 3's fix
// in isolation: evaluateKey, given a key this pod's in-flight map already names, must record
// "skipped_inflight" and do nothing else — no site lookup, no cache read, no attempt at the
// cross-pod lock.
//
// MUTATION CHECK: delete the in-flight check at the top of evaluateKey — a key already building
// would be re-evaluated every tick, and (given a free concurrency slot) could even be dispatched
// a second time, racing itself.
func TestDashboardWarmerInflightKeyIsSkippedBeforeAnyLookup(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	// Deliberately NOT marking the replica healthy, and NOT seeding any site: if evaluateKey got
	// past the in-flight check, resolveWarmTarget's site lookup would run against a site ID that
	// does not exist and record "skipped_site" instead — a different, observable outcome from
	// the one this test pins.
	key := cache.TodayDashboardKey{SiteID: "11111111-1111-1111-1111-111111111111", Interval: "hour", Limit: 10}

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	warmer.inflight[warmKeyID(key)] = struct{}{}

	before := dashboardWarmerOutcomeCount(t, "skipped_inflight")
	warmer.evaluateKey(context.Background(), key)
	after := dashboardWarmerOutcomeCount(t, "skipped_inflight")

	if after != before+1 {
		t.Errorf(`pulse_dashboard_warmer_total{outcome="skipped_inflight"} = %v, want %v`, after, before+1)
	}
	if _, found := dashboardCache.GetDashboard(context.Background(), key.SiteID, "x", "x", "hour", 10, ""); found {
		t.Fatal("evaluateKey built an entry for an in-flight key")
	}
}

// TestDashboardWarmerBackoffCheckRunsBeforeTheSiteLookup is the PULSE-235 round-3 pin for finding
// 3: evaluateKey (and warmOne) must check isBackingOff BEFORE resolveWarmTarget's site lookup —
// it only needs the key's identity (SiteID+Interval+Limit), never the resolved Today window, so a
// key that is backing off should never cost a Postgres round trip at all.
//
// Uses the SAME trick as TestDashboardWarmerInflightKeyIsSkippedBeforeAnyLookup above: a site ID
// that does not exist. If the backoff check ran AFTER resolveWarmTarget (the pre-fix order), the
// site lookup would run first, fail, and record "skipped_site" — a different, observable outcome
// from the one this test pins. With the fix, the backoff check short-circuits BEFORE that lookup
// ever runs, so only "skipped_backoff" increments.
//
// MUTATION CHECK: move the `if w.isBackingOff(parent, key) {...}` block in evaluateKey to AFTER
// the `target, ok := w.resolveWarmTarget(keyCtx, key)` call (restoring checkDue's own backoff
// check instead, as round 2 had it) — "skipped_site" increments instead of "skipped_backoff",
// failing this test's assertion.
func TestDashboardWarmerBackoffCheckRunsBeforeTheSiteLookup(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	// Deliberately NOT marking the replica healthy, and NOT seeding any site: if evaluateKey
	// reached resolveWarmTarget before checking the backoff, the site lookup would run against a
	// site ID that does not exist and record "skipped_site" instead of "skipped_backoff" — a
	// different, observable outcome from the one this test pins.
	key := cache.TodayDashboardKey{SiteID: "22222222-2222-2222-2222-222222222222", Interval: "hour", Limit: 10}

	warmer := NewDashboardWarmer(db, dashboardCache, lock)
	if err := lock.SetBackoff(context.Background(), warmKeyID(key), "test-setup", time.Minute); err != nil {
		t.Fatalf("SetBackoff: %v", err)
	}

	backoffBefore := dashboardWarmerOutcomeCount(t, "skipped_backoff")
	siteBefore := dashboardWarmerOutcomeCount(t, "skipped_site")

	warmer.evaluateKey(context.Background(), key)

	backoffAfter := dashboardWarmerOutcomeCount(t, "skipped_backoff")
	siteAfter := dashboardWarmerOutcomeCount(t, "skipped_site")

	if backoffAfter != backoffBefore+1 {
		t.Errorf(`pulse_dashboard_warmer_total{outcome="skipped_backoff"} = %v, want %v`, backoffAfter, backoffBefore+1)
	}
	if siteAfter != siteBefore {
		t.Errorf(`pulse_dashboard_warmer_total{outcome="skipped_site"} = %v, want unchanged at %v — the site lookup must not have run`, siteAfter, siteBefore)
	}
}
