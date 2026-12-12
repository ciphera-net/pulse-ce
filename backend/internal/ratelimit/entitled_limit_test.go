package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// ── entitledLimitPerMinute: the PULSE-166 formula ────────────────────────────
//
// limit_per_min = max(perSiteEventLimit, ceil(planPageviewLimit * 30 / 43200))
// Examples are the ones named in the build spec, so a silent constant change
// (peakToAverageMultiplier or minutesPerBillingMonth) fails a test with the
// exact number a human already checked by hand.

func TestEntitledLimitPerMinute_TwentyMillionPlan(t *testing.T) {
	got := entitledLimitPerMinute(20_000_000)
	if got != 13889 {
		t.Errorf("20M plan: got %d, want 13889", got)
	}
}

func TestEntitledLimitPerMinute_TenMillionPlan(t *testing.T) {
	got := entitledLimitPerMinute(10_000_000)
	if got != 6945 {
		t.Errorf("10M plan: got %d, want 6945", got)
	}
}

func TestEntitledLimitPerMinute_OneMillionPlanHitsFloor(t *testing.T) {
	got := entitledLimitPerMinute(1_000_000)
	if got != perSiteEventLimit {
		t.Errorf("1M plan: got %d, want the floor %d", got, perSiteEventLimit)
	}
}

func TestEntitledLimitPerMinute_BelowFloorHitsFloor(t *testing.T) {
	for _, plan := range []int64{5000, 1, 0, -1, -1_000_000} {
		if got := entitledLimitPerMinute(plan); got != perSiteEventLimit {
			t.Errorf("plan %d: got %d, want the floor %d", plan, got, perSiteEventLimit)
		}
	}
}

func TestEntitledLimitPerMinute_RoundsUpNeverDown(t *testing.T) {
	// 1,440,001 * 30 / 43200 = 1000.000694… — must ceil to 1001, not truncate to 1000
	// (truncating would silently under-provision every plan just above a boundary).
	got := entitledLimitPerMinute(1_440_001)
	if got != 1001 {
		t.Errorf("got %d, want 1001 (ceil, not floor division)", got)
	}
}

// ── EntitledSiteLimiter: cache, singleflight, fail-open ──────────────────────

func countingLoader(limit int64, calls *atomic.Int64) EntitlementLimitFunc {
	return func(ctx context.Context, orgID string) (int64, error) {
		calls.Add(1)
		return limit, nil
	}
}

func TestEntitledSiteLimiter_ResolvesConfiguredLimit(t *testing.T) {
	var calls atomic.Int64
	l := NewEntitledSiteLimiter(countingLoader(20_000_000, &calls), time.Minute)
	got := l.Limit(context.Background(), "org-1")
	if got != 13889 {
		t.Errorf("Limit: got %d, want 13889", got)
	}
}

func TestEntitledSiteLimiter_CacheServesSecondCallWithoutLoad(t *testing.T) {
	var calls atomic.Int64
	l := NewEntitledSiteLimiter(countingLoader(20_000_000, &calls), time.Minute)
	ctx := context.Background()

	first := l.Limit(ctx, "org-1")
	second := l.Limit(ctx, "org-1")

	if calls.Load() != 1 {
		t.Errorf("loader called %d times, want exactly 1 — the second call must be served from cache", calls.Load())
	}
	if first != second {
		t.Errorf("first=%d second=%d, want identical", first, second)
	}
}

func TestEntitledSiteLimiter_DifferentOrgsLoadIndependently(t *testing.T) {
	var calls atomic.Int64
	l := NewEntitledSiteLimiter(countingLoader(20_000_000, &calls), time.Minute)
	ctx := context.Background()

	l.Limit(ctx, "org-1")
	l.Limit(ctx, "org-2")

	if calls.Load() != 2 {
		t.Errorf("loader called %d times for 2 distinct orgs, want 2", calls.Load())
	}
}

func TestEntitledSiteLimiter_ExpiredCacheReloads(t *testing.T) {
	var calls atomic.Int64
	l := NewEntitledSiteLimiter(countingLoader(20_000_000, &calls), 10*time.Millisecond)
	ctx := context.Background()

	l.Limit(ctx, "org-1")
	time.Sleep(20 * time.Millisecond)
	l.Limit(ctx, "org-1")

	if calls.Load() != 2 {
		t.Errorf("loader called %d times across a TTL expiry, want 2 (one per fresh window)", calls.Load())
	}
}

func TestEntitledSiteLimiter_ConcurrentMissesLoadOnce(t *testing.T) {
	var calls atomic.Int64
	release := make(chan struct{})
	loader := func(ctx context.Context, orgID string) (int64, error) {
		calls.Add(1)
		<-release // hold every concurrent caller inside the singleflight window
		return 20_000_000, nil
	}
	l := NewEntitledSiteLimiter(loader, time.Minute)

	const n = 20
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			l.Limit(context.Background(), "org-1")
		}()
	}
	// give every goroutine time to reach the singleflight.Do call before releasing
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Errorf("loader called %d times for %d concurrent misses on the same org, want exactly 1 (singleflight)", calls.Load(), n)
	}
}

func TestEntitledSiteLimiter_LoadFailureFallsBackToStaleValue(t *testing.T) {
	var succeed atomic.Bool
	succeed.Store(true)
	loader := func(ctx context.Context, orgID string) (int64, error) {
		if succeed.Load() {
			return 20_000_000, nil
		}
		return 0, errors.New("organization_billing: connection refused")
	}
	l := NewEntitledSiteLimiter(loader, time.Minute)
	ctx := context.Background()

	good := l.Limit(ctx, "org-1")
	if good != 13889 {
		t.Fatalf("initial load: got %d, want 13889", good)
	}

	// Force the cache to look stale without waiting out a real TTL, then fail every
	// subsequent load — the stale 13889 must still be returned, never the floor.
	l.mu.Lock()
	entry := l.cache["org-1"]
	entry.resolvedAt = time.Now().Add(-2 * time.Minute)
	l.cache["org-1"] = entry
	l.mu.Unlock()
	succeed.Store(false)

	got := l.Limit(ctx, "org-1")
	if got != 13889 {
		t.Errorf("load failure with a stale cached value: got %d, want the stale value 13889, not the floor", got)
	}
}

func TestEntitledSiteLimiter_LoadFailureWithNoCacheFallsBackToFloor(t *testing.T) {
	loader := func(ctx context.Context, orgID string) (int64, error) {
		return 0, errors.New("organization_billing: timeout")
	}
	l := NewEntitledSiteLimiter(loader, time.Minute)

	got := l.Limit(context.Background(), "org-never-resolved")
	if got != perSiteEventLimit {
		t.Errorf("load failure with nothing cached: got %d, want the floor %d", got, perSiteEventLimit)
	}
}

func TestEntitledSiteLimiter_NilLimiterReturnsFloor(t *testing.T) {
	var l *EntitledSiteLimiter
	if got := l.Limit(context.Background(), "org-1"); got != perSiteEventLimit {
		t.Errorf("nil limiter: got %d, want the floor %d", got, perSiteEventLimit)
	}
}

func TestEntitledSiteLimiter_EmptyOrgIDReturnsFloor(t *testing.T) {
	var calls atomic.Int64
	l := NewEntitledSiteLimiter(countingLoader(20_000_000, &calls), time.Minute)
	got := l.Limit(context.Background(), "")
	if got != perSiteEventLimit {
		t.Errorf("empty orgID: got %d, want the floor %d (no org to look up)", got, perSiteEventLimit)
	}
	if calls.Load() != 0 {
		t.Errorf("loader called %d times for an empty orgID, want 0", calls.Load())
	}
}

// ── EntitledSiteLimiter: failure backoff ──────────────────────────────────────
//
// The defect this guards against: once an org's cache entry goes stale during a
// billing-DB outage, EVERY ingest request for that org used to re-enter the
// loader (singleflight only dedups calls that are concurrently in flight — it
// does nothing for requests arriving one after another). These tests inject a
// fake clock (l.now) so the backoff window (entitledLimitFailureBackoff, 10s) can
// be exercised without a real sleep.

// fakeClock lets a test move l.now forward deterministically.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Now()} }

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestEntitledSiteLimiter_FailingLoaderBackedOffNotHammered(t *testing.T) {
	var calls atomic.Int64
	loader := func(ctx context.Context, orgID string) (int64, error) {
		calls.Add(1)
		return 0, errors.New("organization_billing: connection refused")
	}
	l := NewEntitledSiteLimiter(loader, time.Minute) // backoff = min(10s, 60s) = 10s
	clock := newFakeClock()
	l.now = clock.now
	ctx := context.Background()

	// First call: nothing cached, no prior failure — must reach the loader once.
	if got := l.Limit(ctx, "org-1"); got != perSiteEventLimit {
		t.Fatalf("first failing load: got %d, want the floor %d", got, perSiteEventLimit)
	}
	if calls.Load() != 1 {
		t.Fatalf("after the first failure, loader called %d times, want 1", calls.Load())
	}

	// N further requests within the backoff window, both sequential and
	// concurrent, must NOT call the loader again.
	const n = 25
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			l.Limit(ctx, "org-1")
		}()
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		l.Limit(ctx, "org-1")
	}
	if calls.Load() != 1 {
		t.Errorf("loader called %d times for %d requests inside the backoff window, want exactly 1 (the original failure)", calls.Load(), 2*n)
	}

	// Advance past the backoff window: the next request retries exactly once,
	// however many requests arrive right at the boundary.
	clock.advance(11 * time.Second)
	var wg2 sync.WaitGroup
	wg2.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg2.Done()
			l.Limit(ctx, "org-1")
		}()
	}
	wg2.Wait()
	if calls.Load() != 2 {
		t.Errorf("loader called %d times after the backoff elapsed for %d concurrent requests, want exactly 2 total (1 original + 1 retry)", calls.Load(), n)
	}
}

func TestEntitledSiteLimiter_SuccessClearsFailureState(t *testing.T) {
	// Asserts directly on the internal failedAt map (white-box, same style as
	// TestEntitledSiteLimiter_LoadFailureFallsBackToStaleValue above) rather than
	// inferring it from a loader-call count: given backoff is always capped to at
	// most the TTL (NewEntitledSiteLimiter), a stale, UNcleared failedAt from
	// before a success can never outlive the TTL either — so a black-box
	// call-count test could pass whether or not store() actually clears it. The
	// map is the only place this behaviour is directly observable.
	var fail atomic.Bool
	fail.Store(true)
	loader := func(ctx context.Context, orgID string) (int64, error) {
		if fail.Load() {
			return 0, errors.New("organization_billing: timeout")
		}
		return 20_000_000, nil
	}
	l := NewEntitledSiteLimiter(loader, time.Minute)
	ctx := context.Background()

	if got := l.Limit(ctx, "org-1"); got != perSiteEventLimit {
		t.Fatalf("initial failing load: got %d, want the floor %d", got, perSiteEventLimit)
	}
	l.mu.RLock()
	_, recorded := l.failedAt["org-1"]
	l.mu.RUnlock()
	if !recorded {
		t.Fatal("after a failed load, l.failedAt[\"org-1\"] must be set")
	}

	// Force the cache stale and the backoff elapsed directly (no real sleep
	// needed — same technique the stale-value test above uses on l.cache), then
	// let the next load succeed.
	l.mu.Lock()
	entry := l.cache["org-1"]
	entry.resolvedAt = time.Now().Add(-2 * time.Minute)
	l.cache["org-1"] = entry
	l.failedAt["org-1"] = time.Now().Add(-2 * time.Minute)
	l.mu.Unlock()
	fail.Store(false)

	if got := l.Limit(ctx, "org-1"); got != 13889 {
		t.Fatalf("recovery load: got %d, want 13889", got)
	}

	l.mu.RLock()
	_, stillRecorded := l.failedAt["org-1"]
	l.mu.RUnlock()
	if stillRecorded {
		t.Error("a successful load must clear l.failedAt for the org; a stale failure timestamp was left behind")
	}
}

func TestEntitledSiteLimiter_CancelledCtxReturnsImmediatelyAndLoadStillPopulatesCache(t *testing.T) {
	loaderStarted := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	loader := func(ctx context.Context, orgID string) (int64, error) {
		calls.Add(1)
		close(loaderStarted)
		<-release // held open until the test lets it finish
		return 20_000_000, nil
	}
	l := NewEntitledSiteLimiter(loader, time.Minute)

	// Seed a stale cache entry directly (no floor fallback ambiguity) and kick off
	// the single in-flight load from a background goroutine.
	l.mu.Lock()
	l.cache["org-1"] = entitledLimitEntry{limit: 4242, resolvedAt: time.Now().Add(-2 * time.Minute)}
	l.mu.Unlock()

	var loadResult int
	loadDone := make(chan struct{})
	go func() {
		loadResult = l.Limit(context.Background(), "org-1")
		close(loadDone)
	}()
	<-loaderStarted // the load is now in flight, held on <-release

	// A second caller whose ctx is ALREADY cancelled must return stale-or-floor
	// immediately, without waiting for, or cancelling, the in-flight load.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	got := l.Limit(cancelledCtx, "org-1")
	elapsed := time.Since(start)

	if got != 4242 {
		t.Errorf("already-cancelled ctx: got %d, want the stale cached value 4242", got)
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("already-cancelled ctx took %v to return; want near-instant (must not wait on the in-flight load)", elapsed)
	}

	// Let the held loader finish and confirm it still populates the cache for the
	// next caller — the cancelled caller above must not have torn it down.
	close(release)
	select {
	case <-loadDone:
	case <-time.After(2 * time.Second):
		t.Fatal("background load never completed")
	}
	if loadResult != 13889 {
		t.Errorf("the original (uncancelled) caller got %d, want the resolved 13889", loadResult)
	}
	if calls.Load() != 1 {
		t.Errorf("loader called %d times, want exactly 1 (singleflight must still collapse the cancelled caller into the same load)", calls.Load())
	}

	next := l.Limit(context.Background(), "org-1")
	if next != 13889 {
		t.Errorf("next caller after the load completed: got %d, want the freshly cached 13889", next)
	}
}

func TestEntitledSiteLimiter_SlowLoaderDoesNotDelayCallerPastItsOwnDeadline(t *testing.T) {
	unblock := make(chan struct{})
	var calls atomic.Int64
	loader := func(ctx context.Context, orgID string) (int64, error) {
		calls.Add(1)
		<-unblock
		return 20_000_000, nil
	}
	l := NewEntitledSiteLimiter(loader, time.Minute)

	// A stale cache entry so the fallback path is unambiguous (not the bare floor).
	l.mu.Lock()
	l.cache["org-1"] = entitledLimitEntry{limit: 7777, resolvedAt: time.Now().Add(-2 * time.Minute)}
	l.mu.Unlock()

	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := l.Limit(shortCtx, "org-1")
	elapsed := time.Since(start)

	if got != 7777 {
		t.Errorf("slow loader, short caller deadline: got %d, want the stale value 7777", got)
	}
	if elapsed < 25*time.Millisecond || elapsed > 300*time.Millisecond {
		t.Errorf("caller returned after %v; want it bounded by its own ~30ms deadline, not the still-blocked loader", elapsed)
	}
	close(unblock) // let the loader finish so it doesn't leak past the test
}

// ── CheckSiteLimit, end to end against a real (miniredis) sliding window ────
//
// These are the two cases the build spec names explicitly: a 20M-plan site must
// survive well above the old flat 1000/min floor, and a free site must still be
// capped at it.

func TestCheckSiteLimit_EntitledSiteNotRefusedAtTwoThousandPerMinute(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })

	erl := NewEventRateLimiter(rc)
	var calls atomic.Int64
	erl.WithEntitledLimit(countingLoader(20_000_000, &calls)) // -> 13,889/min

	ctx := context.Background()
	const attempts = 2000
	refused := 0
	for i := 0; i < attempts; i++ {
		if !erl.CheckSiteLimit(ctx, "site-20m", "org-20m") {
			refused++
		}
	}
	if refused != 0 {
		t.Errorf("a 20M-plan site was refused %d/%d times at 2000 events/min; want 0 (limit is 13889/min)", refused, attempts)
	}
}

func TestCheckSiteLimit_FreeSiteRefusedAboveFloor(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })

	erl := NewEventRateLimiter(rc)
	var calls atomic.Int64
	erl.WithEntitledLimit(countingLoader(5000, &calls)) // free tier -> floor, 1000/min

	ctx := context.Background()
	const attempts = 1100
	refused := 0
	for i := 0; i < attempts; i++ {
		if !erl.CheckSiteLimit(ctx, "site-free", "org-free") {
			refused++
		}
	}
	if refused == 0 {
		t.Error("a free-tier site sending 1100 events/min was never refused; the floor must still apply")
	}
	wantRefused := attempts - perSiteEventLimit
	if refused != wantRefused {
		t.Errorf("refused %d of %d, want exactly %d refused (limit is %d)", refused, attempts, wantRefused, perSiteEventLimit)
	}
}

func TestCheckSiteLimit_NoEntitlementLoaderKeepsFlatFloor(t *testing.T) {
	// Pre-PULSE-166 behaviour: an EventRateLimiter built without WithEntitledLimit
	// must enforce the same flat perSiteEventLimit it always did, for every org.
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })

	erl := NewEventRateLimiter(rc)
	ctx := context.Background()
	for i := 0; i < perSiteEventLimit; i++ {
		if !erl.CheckSiteLimit(ctx, "site-x", "org-should-be-ignored") {
			t.Fatalf("refused inside the floor at attempt %d", i)
		}
	}
	if erl.CheckSiteLimit(ctx, "site-x", "org-should-be-ignored") {
		t.Error("attempt beyond the floor was allowed; want refused with no entitlement loader attached")
	}
}

// ── Memory fallback takes the dynamic limit too ───────────────────────────────
//
// When Redis is unreachable, checkLimit falls back to the package-level
// memFallback — CheckSiteLimit must still pass the RESOLVED (entitled) limit into
// it, not the flat floor, or a Redis outage on a large site would silently
// re-impose the 1000/min cap this change exists to lift.

func TestCheckSiteLimit_MemoryFallbackUsesEntitledLimit(t *testing.T) {
	// A single failed dial against a dead Redis is all this needs — looping many
	// calls through a real network dial would make the test take minutes (every
	// failed connection attempt pays the dial timeout) for no extra signal, so the
	// counter is seeded to just below the boundary in-process instead, directly
	// against the same memFallback singleton checkLimit's Redis-failure path reads.
	rc := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1", // nothing listens
		MaxRetries:  -1,            // disable go-redis's own retry/backoff
		DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = rc.Close() })

	erl := NewEventRateLimiter(rc)
	var calls atomic.Int64
	erl.WithEntitledLimit(countingLoader(20_000_000, &calls)) // -> 13,889/min

	siteID := fmt.Sprintf("mem-fallback-site-%d", time.Now().UnixNano()) // isolate from other tests sharing memFallback
	key := fmt.Sprintf("%s:%s", siteKeyPrefix, siteID)
	for i := 0; i < perSiteEventLimit; i++ {
		memFallback.Check(key, 999999) // seed to perSiteEventLimit, entirely in-process
	}

	// One real call through the dead-Redis path: checkLimit must fail over to
	// memFallback.Check(key, <the resolved 13889 entitled limit>), not the flat
	// 1000 floor. The counter is now at perSiteEventLimit+1 (1001) — under the old
	// flat floor this would be refused; under the entitled limit it must be allowed.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if !erl.CheckSiteLimit(ctx, siteID, "org-mem-fallback") {
		t.Error("memory fallback refused an event at count 1001 for a 20M-plan org; want allowed (limit is 13889, not the flat 1000 floor)")
	}
}
