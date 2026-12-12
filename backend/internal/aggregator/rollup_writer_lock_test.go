package aggregator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/distributed"
)

func newWriterLockForTest(t *testing.T) *distributed.Lock {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	l, err := distributed.NewLock(distributed.DefaultLockConfig(client))
	if err != nil {
		t.Fatalf("NewLock: %v", err)
	}
	return l
}

// newWriterLockAndServerForTest is newWriterLockForTest plus the *miniredis.Miniredis handle
// itself, for the renewal tests below that need to manipulate the key directly (simulate another
// owner taking it, or simulate a transient outage with SetError) rather than just exercise
// Acquire/Release through the Lock API.
func newWriterLockAndServerForTest(t *testing.T) (*distributed.Lock, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	l, err := distributed.NewLock(distributed.DefaultLockConfig(client))
	if err != nil {
		t.Fatalf("NewLock: %v", err)
	}
	return l, mr
}

// rollupWriterLockRedisKey is distributed.Lock's own "<prefix>:<name>" key format
// (distributed.DefaultLockConfig's prefix, "pulse:distributed:lock"), reproduced here so a test
// can read or write the key directly through the miniredis handle — the Lock type itself exposes
// no accessor for it, by design (nothing outside internal/distributed should need to know it).
const rollupWriterLockRedisKey = "pulse:distributed:lock:" + RollupWriterLockName

// withRollupWriterRenewalTunables shrinks the package's renewal timing (normally 10 minutes of
// TTL, renewed every ~3m20s) to millisecond values for the duration of one test, restoring the
// production defaults on cleanup. Package vars, not consts, exist FOR this: see their own doc
// comments in rollup_writer_lock.go.
func withRollupWriterRenewalTunables(t *testing.T, ttl, retryInterval, safetyMargin time.Duration) {
	t.Helper()
	origTTL, origRetry, origMargin := rollupWriterLockTTL, rollupWriterRenewRetryInterval, rollupWriterRenewSafetyMargin
	rollupWriterLockTTL, rollupWriterRenewRetryInterval, rollupWriterRenewSafetyMargin = ttl, retryInterval, safetyMargin
	t.Cleanup(func() {
		rollupWriterLockTTL, rollupWriterRenewRetryInterval, rollupWriterRenewSafetyMargin = origTTL, origRetry, origMargin
	})
}

// While a backfill holds the writer's lock, the live writer's own Acquire gets nothing and skips
// its pass; after release it gets the lock again (round-3 review PS-1).
func TestHoldRollupWriterLockPausesTheLiveWriterUntilReleased(t *testing.T) {
	l := newWriterLockForTest(t)
	ctx := context.Background()
	_, release, err := HoldRollupWriterLock(ctx, l, time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("HoldRollupWriterLock on a free lock: %v", err)
	}
	if owner, err := l.Acquire(ctx, RollupWriterLockName, time.Minute); err != nil || owner != "" {
		t.Fatalf("the live writer acquired %q (err %v) while the backfill held the lock", owner, err)
	}
	release()
	release() // safe twice
	owner, err := l.Acquire(ctx, RollupWriterLockName, time.Minute)
	if err != nil || owner == "" {
		t.Fatalf("the live writer could not acquire after the backfill released (owner %q, err %v)", owner, err)
	}
}

// The backfill waits for the live writer's current pass instead of failing at once.
func TestHoldRollupWriterLockWaitsForTheCurrentPass(t *testing.T) {
	l := newWriterLockForTest(t)
	ctx := context.Background()
	writerOwner, err := l.Acquire(ctx, RollupWriterLockName, time.Minute)
	if err != nil || writerOwner == "" {
		t.Fatalf("setup: writer acquire: %q %v", writerOwner, err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = l.Release(ctx, RollupWriterLockName, writerOwner)
	}()
	start := time.Now()
	_, release, err := HoldRollupWriterLock(ctx, l, 2*time.Second, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("HoldRollupWriterLock did not wait for the writer's pass: %v", err)
	}
	defer release()
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatalf("acquired after %s while the writer still held the lock", waited)
	}
}

// A lock that is never freed is an error, so the backfill does not write.
func TestHoldRollupWriterLockGivesUpWhenTheLockStaysHeld(t *testing.T) {
	l := newWriterLockForTest(t)
	ctx := context.Background()
	if owner, err := l.Acquire(ctx, RollupWriterLockName, time.Minute); err != nil || owner == "" {
		t.Fatalf("setup: %q %v", owner, err)
	}
	if _, release, err := HoldRollupWriterLock(ctx, l, 150*time.Millisecond, 20*time.Millisecond); err == nil {
		release()
		t.Fatal("HoldRollupWriterLock returned no error while another holder kept the lock")
	}
}

// Round-3 review finding (2), first half: if the live writer (or another backfill) takes the key
// out from under this hold — Extend's compare-and-extend script sees a GET that no longer matches
// our owner token — holdCtx is cancelled on the VERY NEXT renewal tick (~ttl/3 ≈ 200ms here), with
// ErrRollupWriterLockLost as its cause. The deadline below is deliberately tight — well under the
// ~500-520ms the transient-error fallback would eventually take to give up on its own — because a
// real, direct report that the key is gone must act immediately, not merely "eventually, once the
// TTL margin runs out": those are two different situations (someone else definitely owns the key,
// vs. Redis might just be slow) and conflating them is exactly the bug this test exists to catch.
//
// MUTATION CHECK: replacing the errors.Is(extendErr, distributed.ErrLockNotHeld) branch
// with `false` (never recognising a lost lock as such) makes this red — nothing cancels holdCtx
// within the tight deadline; the hold only gives up later (~500-520ms), via the unrelated
// transient-failure safety-margin path, once elapsed time since the last successful renewal
// exceeds ttl-margin — proven below, not merely asserted.
func TestHoldRollupWriterLockCancelsTheHoldWhenAnotherOwnerTakesTheKey(t *testing.T) {
	withRollupWriterRenewalTunables(t, 600*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond)
	l, mr := newWriterLockAndServerForTest(t)

	holdCtx, release, err := HoldRollupWriterLock(context.Background(), l, time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("HoldRollupWriterLock: %v", err)
	}
	defer release()

	// Simulated directly rather than through a second *distributed.Lock: this is exactly what
	// Extend's GET-and-compare script would see regardless of who actually wrote it — the live
	// writer re-acquiring after what it believed was an expiry, or another backfill racing in.
	if err := mr.Set(rollupWriterLockRedisKey, "someone-else"); err != nil {
		t.Fatalf("mr.Set: %v", err)
	}

	// ttl/3 = 200ms to the first renewal tick; the fallback (transient) path would not give up
	// until ttl-margin = 500ms has elapsed since the last successful renewal, plus a 20ms retry or
	// two past that. 350ms sits comfortably above the real path's ~200ms and comfortably below the
	// fallback's ~500-520ms, so only a working direct detection can land inside it.
	select {
	case <-holdCtx.Done():
	case <-time.After(350 * time.Millisecond):
		t.Fatal("holdCtx was not cancelled promptly after the lock key was taken by another owner")
	}
	if cause := context.Cause(holdCtx); !errors.Is(cause, ErrRollupWriterLockLost) {
		t.Fatalf("context.Cause(holdCtx) = %v, want it to wrap ErrRollupWriterLockLost", cause)
	}
}

// Round-3 review finding (2), second half: a run of TRANSIENT Extend failures (the Redis call
// itself failing, never a report that the key is gone) must NOT cancel the hold while the TTL's
// safety margin has not yet run out — they are retried every rollupWriterRenewRetryInterval
// instead, and the hold recovers cleanly once Redis does.
//
// MUTATION CHECK: flipping the guard's comparison, `time.Since(lastRenewed) >= ttl-margin` to
// `<` (so it gives up exactly when it should instead keep retrying, and keeps retrying exactly
// when it should give up) makes this red — the very FIRST transient failure has elapsed far less
// than the margin threshold, so the flipped condition is true immediately and holdCtx is
// cancelled within the first renewal tick, well before the simulated outage even clears.
func TestHoldRollupWriterLockRetriesTransientExtendErrorsWithinTheSafetyMargin(t *testing.T) {
	withRollupWriterRenewalTunables(t, 1200*time.Millisecond, 50*time.Millisecond, 300*time.Millisecond)
	l, mr := newWriterLockAndServerForTest(t)

	holdCtx, release, err := HoldRollupWriterLock(context.Background(), l, time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("HoldRollupWriterLock: %v", err)
	}
	defer release()

	// Force every Redis command to fail — a transient outage, never a report that the key
	// itself is gone — well past the ttl/3 = 400ms cadence of the first renewal tick (the
	// acquire above costs a little real time too, so the first tick lands a bit after 400ms
	// test-clock; 600ms leaves generous headroom either way), comfortably inside the 900ms a
	// renewal still has before the 300ms safety margin would start to matter.
	mr.SetError("LOADING Redis is loading the dataset in memory (simulated outage)")
	time.Sleep(600 * time.Millisecond)
	mr.SetError("")

	select {
	case <-holdCtx.Done():
		t.Fatalf("holdCtx was cancelled on a transient Extend failure within the safety margin: cause=%v", context.Cause(holdCtx))
	case <-time.After(300 * time.Millisecond):
	}

	// The hold must also RECOVER, not merely fail to cancel yet: a renewal after the simulated
	// outage clears should succeed and keep the lock alive past where the ORIGINAL TTL (1.2s)
	// would have expired had no renewal landed at all.
	time.Sleep(900 * time.Millisecond)
	if holdCtx.Err() != nil {
		t.Fatalf("holdCtx was cancelled after the transient failure cleared and a renewal should have succeeded: %v", context.Cause(holdCtx))
	}
	if owner, err := l.Acquire(context.Background(), RollupWriterLockName, time.Minute); err != nil || owner != "" {
		t.Fatalf("the live writer acquired %q (err %v) while the (recovered) backfill still held the lock", owner, err)
	}
}

// Round-3 review finding (3): release() must still delete the key even when the CALLER's ctx was
// already cancelled before release runs (a signal arriving mid-run) — the same contract
// internal/distributed's own TestReleaseSucceedsOnACancelledContext pins at the layer below this
// one (commit 12b2f530, "A lock is released at shutdown even though the server context is
// cancelled"). This also pins that holdCtx inherits ctx's cancellation, as a context.WithCancelCause
// child of ctx must.
//
// MUTATION CHECK: changing `holdCtx, cancelHold := context.WithCancelCause(ctx)` to derive from
// context.Background() instead of ctx makes this red — holdCtx.Err() stays nil after cancel(),
// since it would no longer be a child of the caller's context at all.
func TestHoldRollupWriterLockReleaseDeletesTheKeyEvenAfterCtxIsCancelled(t *testing.T) {
	l := newWriterLockForTest(t)
	ctx, cancel := context.WithCancel(context.Background())

	holdCtx, release, err := HoldRollupWriterLock(ctx, l, time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("HoldRollupWriterLock: %v", err)
	}

	cancel() // simulate SIGTERM: the caller's own context is gone before release runs
	if holdCtx.Err() == nil {
		t.Fatal("holdCtx did not inherit cancellation from its parent ctx")
	}

	release()

	again, err := l.Acquire(context.Background(), RollupWriterLockName, time.Minute)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if again == "" {
		t.Fatal("the lock is still held after release() on a cancelled ctx — the next instance would wait out the full TTL")
	}
}
