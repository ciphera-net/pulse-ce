package distributed

import (
	"context"
	"time"
)

// RunExclusive runs fn only while holding the named distributed lock, so that
// at most one replica executes the guarded work at a time. It returns
// (true, nil) when fn ran, (false, nil) when another instance holds the lock
// (fn did not run), and (false, err) on a Redis error (fn did not run — the
// lock fails CLOSED, same contract as Acquire).
//
// A nil *Lock means single-instance mode: fn runs unguarded. This mirrors the
// billing workers' nil-lock convention so tests and redis-less configurations
// keep working without special-casing every caller.
//
// The lock is released with a short background-context timeout rather than the
// caller's ctx: during graceful shutdown the caller's ctx is already canceled,
// and failing to release would strand the lock for its full TTL, silencing the
// other replica's next tick for no reason.
func (l *Lock) RunExclusive(ctx context.Context, name string, ttl time.Duration, fn func(context.Context)) (bool, error) {
	if l == nil {
		fn(ctx)
		return true, nil
	}
	owner, err := l.Acquire(ctx, name, ttl)
	if err != nil {
		return false, err
	}
	if owner == "" {
		return false, nil
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = l.Release(releaseCtx, name, owner)
	}()
	fn(ctx)
	return true, nil
}

// RunLeased runs fn unless another holder of the lock ran it within lease: the first caller takes the lock for lease
// and never releases it, so a second replica whose ticker fires inside that time skips. RunExclusive only keeps two runs
// from overlapping; with replicas on independent tickers it lets each run once per period (measured 06-11-2026: the
// Dittofeed latency probe went out once per replica per interval). A lease a little shorter than the caller's period
// keeps the work with the replica that took it, which finds the lease expired at its own next tick. Nil lock: fn runs
// (the redis-less convention).
func (l *Lock) RunLeased(ctx context.Context, name string, lease time.Duration, fn func(context.Context)) (bool, error) {
	if l == nil {
		fn(ctx)
		return true, nil
	}
	owner, err := l.Acquire(ctx, name, lease)
	if err != nil {
		return false, err
	}
	if owner == "" {
		return false, nil
	}
	fn(ctx)
	return true, nil
}
