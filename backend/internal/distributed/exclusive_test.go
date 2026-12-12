package distributed

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestLock(t *testing.T) *Lock {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	l, err := NewLock(DefaultLockConfig(client))
	if err != nil {
		t.Fatalf("NewLock: %v", err)
	}
	return l
}

func TestRunExclusive_NilLockRunsUnguarded(t *testing.T) {
	var l *Lock
	ran := false
	ok, err := l.RunExclusive(context.Background(), "x", time.Minute, func(context.Context) { ran = true })
	if err != nil || !ok || !ran {
		t.Fatalf("nil lock: ok=%v err=%v ran=%v, want true/nil/true", ok, err, ran)
	}
}

func TestRunExclusive_SecondCallerSkips(t *testing.T) {
	l := newTestLock(t)
	ctx := context.Background()

	// Hold the lock as if another replica were mid-tick.
	owner, err := l.Acquire(ctx, "worker", time.Minute)
	if err != nil || owner == "" {
		t.Fatalf("setup acquire: owner=%q err=%v", owner, err)
	}

	ran := false
	ok, err := l.RunExclusive(ctx, "worker", time.Minute, func(context.Context) { ran = true })
	if err != nil {
		t.Fatalf("RunExclusive: %v", err)
	}
	if ok || ran {
		t.Fatalf("expected skip while other replica holds the lock; ok=%v ran=%v", ok, ran)
	}

	// After release the same call runs.
	if err := l.Release(ctx, "worker", owner); err != nil {
		t.Fatalf("release: %v", err)
	}
	ok, err = l.RunExclusive(ctx, "worker", time.Minute, func(context.Context) { ran = true })
	if err != nil || !ok || !ran {
		t.Fatalf("after release: ok=%v err=%v ran=%v, want true/nil/true", ok, err, ran)
	}
}

// TestRunExclusive_MutualExclusion is the regression test for the multi-replica
// worker guard: N concurrent "replicas" all tick at once and at no instant may
// two of them be inside the guarded section. With the locking removed from
// RunExclusive this fails immediately (verified while writing it).
func TestRunExclusive_MutualExclusion(t *testing.T) {
	l := newTestLock(t)
	ctx := context.Background()

	var inFlight, maxInFlight, runs int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = l.RunExclusive(ctx, "worker", time.Minute, func(context.Context) {
				cur := atomic.AddInt64(&inFlight, 1)
				for {
					prev := atomic.LoadInt64(&maxInFlight)
					if cur <= prev || atomic.CompareAndSwapInt64(&maxInFlight, prev, cur) {
						break
					}
				}
				time.Sleep(20 * time.Millisecond)
				atomic.AddInt64(&inFlight, -1)
				atomic.AddInt64(&runs, 1)
			})
		}()
	}
	wg.Wait()

	if atomic.LoadInt64(&maxInFlight) > 1 {
		t.Fatalf("mutual exclusion violated: %d replicas ran concurrently", maxInFlight)
	}
	if atomic.LoadInt64(&runs) < 1 {
		t.Fatal("nobody ran at all — the guard is failing closed too hard")
	}
}

func TestRunExclusive_ReleasesAfterRun(t *testing.T) {
	l := newTestLock(t)
	ctx := context.Background()

	if ok, err := l.RunExclusive(ctx, "worker", time.Minute, func(context.Context) {}); err != nil || !ok {
		t.Fatalf("first run: ok=%v err=%v", ok, err)
	}
	// The lock must be free again immediately (released, not left to TTL-expire).
	locked, err := l.IsLocked(ctx, "worker")
	if err != nil {
		t.Fatalf("IsLocked: %v", err)
	}
	if locked {
		t.Fatal("lock still held after RunExclusive returned — release path broken")
	}
}

// A holder releases during graceful shutdown, when its context is already cancelled. The release
// must still delete the key, or the lock blocks every other instance until its TTL.
func TestReleaseSucceedsOnACancelledContext(t *testing.T) {
	l := newTestLock(t)
	ctx, cancel := context.WithCancel(context.Background())
	owner, err := l.Acquire(ctx, "shutdown-release", 10*time.Minute)
	if err != nil || owner == "" {
		t.Fatalf("Acquire: owner=%q err=%v", owner, err)
	}
	cancel()
	if err := l.Release(ctx, "shutdown-release", owner); err != nil {
		t.Fatalf("Release on a cancelled context: %v", err)
	}
	again, err := l.Acquire(context.Background(), "shutdown-release", time.Minute)
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	if again == "" {
		t.Fatal("the lock is still held after Release on a cancelled context: the next instance would wait out the TTL")
	}
}

// TestRunLeased_OneRunPerLeaseAcrossReplicas: two replicas sharing Redis, as two pods. The first to tick runs and keeps
// the lease (never released); the other's tick inside the lease skips; after the lease the first replica's own next tick
// runs again. RunExclusive, which releases, would have let the second replica run too (06-11-2026, the doubled probe).
func TestRunLeased_OneRunPerLeaseAcrossReplicas(t *testing.T) {
	a, b, mr := newSharedLocks(t)
	ctx := context.Background()
	runs := map[string]int{}
	run := func(who string) func(context.Context) { return func(context.Context) { runs[who]++ } }

	if ran, err := a.RunLeased(ctx, "probe", 110*time.Second, run("a")); err != nil || !ran {
		t.Fatalf("first tick: ran=%v err=%v", ran, err)
	}
	mr.FastForward(27 * time.Second)
	if ran, err := b.RunLeased(ctx, "probe", 110*time.Second, run("b")); err != nil || ran {
		t.Fatalf("the other replica inside the lease: ran=%v err=%v, want a skip", ran, err)
	}
	mr.FastForward(93 * time.Second) // a's next tick, 120 s after its first: the lease (110 s) has expired
	if ran, err := a.RunLeased(ctx, "probe", 110*time.Second, run("a")); err != nil || !ran {
		t.Fatalf("the holder's next tick: ran=%v err=%v", ran, err)
	}
	if runs["a"] != 2 || runs["b"] != 0 {
		t.Errorf("runs = %v, want a twice and b never", runs)
	}
	var nilLock *Lock
	if ran, _ := nilLock.RunLeased(ctx, "probe", time.Minute, run("nil")); !ran || runs["nil"] != 1 {
		t.Error("a nil lock must run fn (the redis-less convention)")
	}
}
