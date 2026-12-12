package aggregator

// Lease error paths of runWithLock and Start (PULSE-213 step 1b review, 02-10-2026). Both 1b
// reviews reproduced the same defect in the first cut: one transient Redis error on the holder's
// "am I still the holder" Extend made it forget its own token and fall back to Acquire, a SET NX
// that cannot succeed while the key still holds that forgotten token, so a healthy sole holder
// skipped every tick until its own lease lapsed. And a shutdown landing BETWEEN ticks never
// released the lease. No database: miniredis plus a one-shot failing hook.

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/distributed"
)

// aggregatorLeaseRedisKey is distributed.Lock's "<prefix>:<name>" key for the aggregator's lease
// (same construction as rollupWriterLockRedisKey).
const aggregatorLeaseRedisKey = "pulse:distributed:lock:" + AggregatorDailyLockName

// failNextScriptHook fails the next Lua script call (EVALSHA/EVAL: Extend and Release are
// owner-checked scripts; Acquire is a plain SET NX) once, with a transport-shaped error, when armed.
type failNextScriptHook struct{ armed *atomic.Bool }

func (h failNextScriptHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h failNextScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := cmd.Name()
		if (name == "evalsha" || name == "eval") && h.armed.CompareAndSwap(true, false) {
			err := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("i/o timeout")}
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}
func (h failNextScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func newLeaseLockWithHook(t *testing.T) (*distributed.Lock, *miniredis.Miniredis, *atomic.Bool) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	armed := &atomic.Bool{}
	client.AddHook(failNextScriptHook{armed: armed})
	l, err := distributed.NewLock(distributed.DefaultLockConfig(client))
	if err != nil {
		t.Fatalf("NewLock: %v", err)
	}
	return l, mr, armed
}

// TestRunWithLockKeepsTheLeaseThroughATransientExtendError: the sole holder's tick-start Extend
// fails once with a transport error. That tick is skipped (it cannot know it still holds the
// lease), but the token is KEPT, so the very next tick renews with the same token and runs.
//
// MUTATION CHECK: restore "clear lockOwner and fall through to Acquire" on a transport error and
// this fails: the next tick's Acquire (SET NX) meets the pod's own forgotten token, so it skips
// too, and cycles stays at 1 (reproduced in both 1b reviews).
func TestRunWithLockKeepsTheLeaseThroughATransientExtendError(t *testing.T) {
	lock, _, armed := newLeaseLockWithHook(t)
	var cycles int32
	pod := &Aggregator{interval: 500 * time.Millisecond, lock: lock,
		cycleForTest: func(context.Context) { atomic.AddInt32(&cycles, 1) }}
	ctx := context.Background()

	pod.runWithLock(ctx)
	if got := atomic.LoadInt32(&cycles); got != 1 || pod.lockOwner == "" {
		t.Fatalf("first tick: cycles=%d lockOwner=%q, want 1 and a token", got, pod.lockOwner)
	}
	token := pod.lockOwner

	armed.Store(true) // the next script call (this tick's Extend) fails with a transport error
	pod.runWithLock(ctx)
	if armed.Load() {
		t.Fatal("the injected error was never consumed: the tick made no Extend call")
	}
	if got := atomic.LoadInt32(&cycles); got != 1 {
		t.Fatalf("transient-error tick ran a cycle (cycles=%d): it cannot know it still holds the lease", got)
	}
	if pod.lockOwner != token {
		t.Fatalf("transient-error tick changed the token (%q -> %q): a transport error is not an answer about ownership", token, pod.lockOwner)
	}

	pod.runWithLock(ctx)
	if got := atomic.LoadInt32(&cycles); got != 2 {
		t.Fatalf("tick after a transient error ran %d cycles in total, want 2: the holder must renew at once", got)
	}
	if pod.lockOwner != token {
		t.Fatalf("renewal minted a new token (%q -> %q), want the same lease renewed", token, pod.lockOwner)
	}
}

// TestRunWithLockClearsTheLeaseWhenItIsReallyGone: ErrLockNotHeld (the key expired or was taken)
// is the one answer that clears the token; with the key gone, the same tick re-acquires and runs.
func TestRunWithLockClearsTheLeaseWhenItIsReallyGone(t *testing.T) {
	lock, mr, _ := newLeaseLockWithHook(t)
	var cycles int32
	pod := &Aggregator{interval: 500 * time.Millisecond, lock: lock,
		cycleForTest: func(context.Context) { atomic.AddInt32(&cycles, 1) }}
	ctx := context.Background()

	pod.runWithLock(ctx)
	token := pod.lockOwner
	mr.Del(aggregatorLeaseRedisKey) // the lease is gone server-side

	pod.runWithLock(ctx)
	if got := atomic.LoadInt32(&cycles); got != 2 {
		t.Fatalf("cycles=%d, want 2: with the key gone the tick must re-acquire and run", got)
	}
	if pod.lockOwner == "" || pod.lockOwner == token {
		t.Fatalf("lockOwner=%q (old %q), want a NEW token after re-acquiring", pod.lockOwner, token)
	}
}

// TestStartReleasesTheLeaseWhenStoppedBetweenTicks: a shutdown that lands between ticks (the
// usual case: a cycle takes seconds, the interval a minute) must hand the lease over at once,
// not leave the fleet without a cycle until it lapses.
//
// MUTATION CHECK: drop the release in Start's ctx.Done() branch and the key is still held after
// Start returns.
func TestStartReleasesTheLeaseWhenStoppedBetweenTicks(t *testing.T) {
	lock, _, _ := newLeaseLockWithHook(t)
	var cycles int32
	pod := &Aggregator{interval: 2 * time.Second, lock: lock,
		cycleForTest: func(context.Context) { atomic.AddInt32(&cycles, 1) }}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pod.Start(ctx); close(done) }()

	deadline := time.Now().Add(time.Second)
	for atomic.LoadInt32(&cycles) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("Start never ran its first cycle")
		}
		time.Sleep(5 * time.Millisecond)
	}
	held, err := lock.IsLocked(context.Background(), AggregatorDailyLockName)
	if err != nil || !held {
		t.Fatalf("after the first cycle IsLocked=%v err=%v, want the lease held", held, err)
	}

	cancel() // between ticks: the next tick is ~2 s away
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Start did not return after cancel")
	}
	held, err = lock.IsLocked(context.Background(), AggregatorDailyLockName)
	if err != nil {
		t.Fatalf("IsLocked: %v", err)
	}
	if held {
		t.Fatal("the lease is still held after Start returned: a shutdown between ticks must release it")
	}
}
