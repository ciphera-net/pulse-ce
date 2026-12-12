package api

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// buildStartDeadline is a parent context whose deadline expires at the instant the build under test
// starts, rather than after a wall-clock budget. warmOne derives its per-key context from it
// (context.WithTimeout(parent, dashboardWarmerPerKeyTimeout)), so once expire() runs that context is
// Done with context.DeadlineExceeded, exactly as when a real per-key deadline passes mid-build, and
// buildAndCache takes its "timeout" branch.
//
// WHY NOT A SHORT REAL DEADLINE (what these tests used until 11-10-2026): a 50 ms parent had to cover
// everything warmOne does BEFORE the build as well (the backoff read, resolveWarmTarget's site read
// over the replica pool's first, freshly dialled connection, checkDue's cache reads, the lock), and
// under CI load that setup alone ran past 50 ms. warmOne then returned before ever calling buildFn,
// and the test failed on "setup: pod A's buildFn called 0 times, want 1" (main 2675) — a failure
// about the CI node, not about the backoff. Expiring the deadline from inside buildFn proves the same
// path (a build that reaches its per-key deadline backs the key off) with no timing in it at all.
type buildStartDeadline struct {
	context.Context // Background: no values, no deadline of its own until expire()
	once            sync.Once
	done            chan struct{}
}

func newBuildStartDeadline() *buildStartDeadline {
	return &buildStartDeadline{Context: context.Background(), done: make(chan struct{})}
}

func (c *buildStartDeadline) expire()               { c.once.Do(func() { close(c.done) }) }
func (c *buildStartDeadline) Done() <-chan struct{} { return c.done }
func (c *buildStartDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// TestDashboardWarmerTimedOutBuildBacksOffAndASubsequentSuccessClearsIt is the PULSE-235 round-2
// review finding 4 pin, updated for round 3's fleet-visible Redis backoff (finding 1): a site
// whose build reaches its own per-key deadline never records a BuildDuration (only a success
// writes it), so it never earned the cost-proportional TTL — and, before finding 4's fix, was
// retried on EVERY pass (10s later) with no backoff at all.
//
// Drives warmOne directly (its own documented contract: one call, the full pipeline, one shared
// per-key budget) with a buildFn (the finding-3 test seam) that blocks until its context is done.
// The parent's deadline expires the moment the build starts (buildStartDeadline), a real timeout
// through the real per-key context without waiting out dashboardWarmerPerKeyTimeout (40s) and
// without a wall-clock budget for the setup to lose to. Asserts, in order:
//
//  1. The timed-out attempt sets a backoff marker (in Redis, via w.lock) close to
//     dashboardWarmerFailureBackoffMin (the attempt itself took milliseconds, so
//     4×attemptDuration is clamped up to the 60s floor) and writes NO cache entry.
//  2. A second attempt, immediately, with a generous budget, is refused without ever calling
//     buildFn again — the backoff, not the per-key timeout, is what stops it.
//  3. Once the backoff window has elapsed, a build that now succeeds runs, writes a cache entry,
//     records a measured BuildDuration, and clears the backoff marker.
//
// MUTATION CHECK 1: delete the isBackingOff check from warmOne — step 2's second attempt would
// call buildFn again (count goes to 2 instead of staying at 1).
//
// MUTATION CHECK 2: don't clear the backoff on success (delete the clearFailureBackoff call in
// buildAndCache) — the final assertion (IsBackingOff after the later success) fails (the marker
// is still present after the later success).
func TestDashboardWarmerTimedOutBuildBacksOffAndASubsequentSuccessClearsIt(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	key := cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10}

	warmer := NewDashboardWarmer(db, dashboardCache, lock)

	var calls int32
	var shouldSucceed atomic.Bool
	parent := newBuildStartDeadline()
	warmer.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		atomic.AddInt32(&calls, 1)
		if shouldSucceed.Load() {
			return &DashboardResponse{}, time.Now(), nil
		}
		parent.expire()
		<-bctx.Done()
		return nil, time.Now(), bctx.Err()
	}

	// Step 1: the parent's deadline passes as the build starts, a real timeout through the SAME
	// per-key timeout machinery warmOne always uses (context.WithTimeout(parent,
	// dashboardWarmerPerKeyTimeout) is Done with the parent's DeadlineExceeded).
	warmer.warmOne(parent, key)

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("setup: buildFn called %d times, want 1", got)
	}

	id := warmKeyID(key)
	backingOff, err := lock.IsBackingOff(context.Background(), id)
	if err != nil {
		t.Fatalf("IsBackingOff: %v", err)
	}
	if !backingOff {
		t.Fatal("no backoff was recorded after the timed-out build")
	}

	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	if _, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, ""); found {
		t.Fatal("a timed-out build must not have written a cache entry")
	}

	// Step 2: a second attempt, immediately, with a generous budget — the backoff, not the
	// per-key timeout, must be what refuses it. The step-1 backoff is still well in the future
	// here (it was only just set to now+60s).
	warmer.warmOne(context.Background(), key)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("buildFn was called again (now %d total) while the key is still backing off", got)
	}

	// Step 3: a successful build must clear an existing backoff marker — exercised with
	// buildAndCache DIRECTLY (bypassing warmOne's own backoff gate on purpose) so the assertion
	// below is about buildAndCache's OWN "a success clears any backoff" behaviour, not
	// isBackingOff's unrelated "clean up an entry that has naturally EXPIRED" behaviour, which
	// would remove the marker on its own regardless of whether a build ever ran. The backoff is
	// set to a FUTURE instant for this reason — it would never reach here through
	// warmOne/isBackingOff while still in the future, which is exactly why this step calls
	// buildAndCache directly.
	if err := lock.SetBackoff(context.Background(), id, "manual-test-setup", time.Minute); err != nil {
		t.Fatalf("SetBackoff: %v", err)
	}
	shouldSucceed.Store(true)

	target, ok := warmer.resolveWarmTarget(context.Background(), key)
	if !ok {
		t.Fatal("setup: resolveWarmTarget failed")
	}
	warmer.buildAndCache(context.Background(), key, target)

	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("buildFn was called %d times after the direct buildAndCache call, want 2", got)
	}
	if _, found := dashboardCache.GetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, ""); !found {
		t.Fatal("the later success did not write a cache entry")
	}
	if d, ok := dashboardCache.DashboardBuildDuration(context.Background(), site.ID, startF, endF, cacheInterval, 10, ""); !ok || d <= 0 {
		t.Fatalf("DashboardBuildDuration after the later success = (%v, %v), want a measured positive duration", d, ok)
	}

	stillBackingOff, err := lock.IsBackingOff(context.Background(), id)
	if err != nil {
		t.Fatalf("IsBackingOff: %v", err)
	}
	if stillBackingOff {
		t.Error("a backoff marker still in the FUTURE was not cleared after a successful build")
	}
}

// TestDashboardWarmerBackoffDoesNotExpireAnExistingEntryEarly pins the other half of finding 4:
// while a key is backing off, an EXISTING cache entry (if any) must be left completely alone —
// warmOne's backoff check must return before it ever reads the cache, so a stale-but-still-valid
// entry is never touched, let alone expired.
//
// MUTATION CHECK: move the backoff check to AFTER resolveWarmTarget/checkDue in warmOne — this
// test would still pass (checkDue returns false either way once it reaches the TTL read, since
// the entry is fresh), but a companion assertion added there (recording whether buildFn was ever
// reached) would catch the reordering; here, the observable proof is that the entry's TTL is
// UNCHANGED (not reset, not shortened) across the backing-off warmOne call.
func TestDashboardWarmerBackoffDoesNotExpireAnExistingEntryEarly(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	key := cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10}

	warmer := NewDashboardWarmer(db, dashboardCache, lock)

	// Seed an existing entry directly (as a previous successful build would have left one),
	// then force the key into backoff as if a LATER attempt had just failed.
	startF, endF, cacheInterval := resolveTodayKeyParts(t, site.Timezone, "hour")
	dashboardCache.SetDashboard(context.Background(), site.ID, startF, endF, cacheInterval, 10, "",
		&cache.DashboardCachedData{}, cache.DashboardRangeOpen)

	ttlBefore, exists := dashboardCache.DashboardTTL(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !exists {
		t.Fatal("setup: seeded entry not found")
	}

	if err := lock.SetBackoff(context.Background(), warmKeyID(key), "manual-test-setup", dashboardWarmerFailureBackoffMin); err != nil {
		t.Fatalf("SetBackoff: %v", err)
	}

	warmer.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		t.Fatal("buildFn was called while the key is backing off")
		return nil, time.Now(), nil
	}

	warmer.warmOne(context.Background(), key)

	ttlAfter, exists := dashboardCache.DashboardTTL(context.Background(), site.ID, startF, endF, cacheInterval, 10, "")
	if !exists {
		t.Fatal("the existing entry disappeared while its key was backing off")
	}
	// The TTL can only have counted DOWN by the real wall-clock time this test took (sub-second);
	// it must never have been RESET (which would read close to the original 60s again after an
	// unrelated rebuild) or shortened by anything this call did.
	if ttlAfter > ttlBefore {
		t.Fatalf("TTL went UP (%v -> %v) across a backing-off warmOne call — the entry was touched", ttlBefore, ttlAfter)
	}
	if ttlBefore-ttlAfter > 2*time.Second {
		t.Fatalf("TTL dropped by %v across a backing-off warmOne call, far more than real elapsed time — the entry was shortened, not left alone", ttlBefore-ttlAfter)
	}
}

// TestDashboardWarmerBackoffIsFleetVisibleAcrossTwoPods is the PULSE-235 round-3 pin for finding
// 1, reproducing the reviewer's exact scenario: two DashboardWarmer instances — standing in for
// two pods — share one Redis (the SAME *cache.DashboardCache and *distributed.Lock a real
// deployment's two pods would each separately construct against the same Redis address). Pod A's
// failed build must stop pod B from attempting the same key on its own very next evaluation, and a
// success on EITHER pod must clear it for both.
//
// MUTATION CHECK: give each DashboardWarmer its own private backoff store again (e.g. revert
// isBackingOff/recordFailure/clearFailureBackoff to an in-memory map field) — podB's warmOne call
// below would call its own buildFn (count goes to 1 instead of staying at 0), because podB's map
// never learned about podA's failure.
func TestDashboardWarmerBackoffIsFleetVisibleAcrossTwoPods(t *testing.T) {
	db := dbtesting.OpenDB(t)
	dashboardCache, lock, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	key := cache.TodayDashboardKey{SiteID: site.ID, Interval: "hour", Limit: 10}

	// Two INDEPENDENT warmers, deliberately NOT sharing a Go struct — only the cache/lock
	// constructed against the same Redis, exactly as two pods would.
	podA := NewDashboardWarmer(db, dashboardCache, lock)
	podB := NewDashboardWarmer(db, dashboardCache, lock)

	var callsA, callsB int32
	parentA := newBuildStartDeadline()
	podA.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		atomic.AddInt32(&callsA, 1)
		parentA.expire()
		<-bctx.Done()
		return nil, time.Now(), bctx.Err()
	}
	podB.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		atomic.AddInt32(&callsB, 1)
		return &DashboardResponse{}, time.Now(), nil
	}

	// Pod A's build times out (its per-key deadline passes as the build starts: buildStartDeadline)
	// and backs the key off.
	podA.warmOne(parentA, key)
	if got := atomic.LoadInt32(&callsA); got != 1 {
		t.Fatalf("setup: pod A's buildFn called %d times, want 1", got)
	}

	// Pod B, on its own very next evaluation, must refuse the SAME key without ever building —
	// the whole point of a fleet-visible marker.
	podB.warmOne(context.Background(), key)
	if got := atomic.LoadInt32(&callsB); got != 0 {
		t.Fatalf("pod B's buildFn was called %d times; pod A's failure must have stopped it from even trying", got)
	}

	// Clear the backoff as if a later success had happened — on pod B, to prove it clears for
	// BOTH, not just whichever pod set it.
	podB.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		atomic.AddInt32(&callsB, 1)
		return &DashboardResponse{}, time.Now(), nil
	}
	target, ok := podB.resolveWarmTarget(context.Background(), key)
	if !ok {
		t.Fatal("setup: resolveWarmTarget failed")
	}
	podB.buildAndCache(context.Background(), key, target)
	if got := atomic.LoadInt32(&callsB); got != 1 {
		t.Fatalf("pod B's direct buildAndCache call: buildFn called %d times, want 1", got)
	}

	// Pod A, on its own next evaluation, must see the backoff as cleared (podB's success cleared
	// it fleet-wide) and be willing to build again.
	podA.buildFn = func(bctx context.Context, bdb *database.Client, bcache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
		atomic.AddInt32(&callsA, 1)
		return &DashboardResponse{}, time.Now(), nil
	}
	// The entry pod B just wrote is fresh, so force it due again by backdating the registry's
	// notion of freshness is unnecessary here — instead assert directly on isBackingOff, which is
	// the fleet-visible fact this test exists to pin, independent of checkDue's TTL freshness
	// logic (covered elsewhere).
	backingOff, err := lock.IsBackingOff(context.Background(), warmKeyID(key))
	if err != nil {
		t.Fatalf("IsBackingOff: %v", err)
	}
	if backingOff {
		t.Fatal("pod B's success did not clear the backoff for pod A")
	}
}
