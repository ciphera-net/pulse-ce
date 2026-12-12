package aggregator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/distributed"
)

// RollupWriterLockName is the distributed lock the live RollupWriter holds for each pass. A
// backfill (cmd/recompute-daily-stats -rollups -apply) holds the SAME lock for its whole run, so
// the live writer skips its passes meanwhile instead of writing beside it (round-3 review PS-1,
// 02-10-2026). Without that, the writer's memory budget ("at most rollupMaxConcurrentWriters
// writes at once") did not hold during a backfill: the CLI is a separate process with no share
// of the writer's semaphore, and the per-(kind, site, day) advisory lock only stops two writes of
// the SAME site-day.
const RollupWriterLockName = "aggregator:rollups"

// rollupWriterLockTTL is how long one hold lasts without renewal; a holder renews it every third.
//
// A package var, not a const: the round-3 review's renewal tests (rollup_writer_lock_test.go)
// shrink this — along with rollupWriterRenewRetryInterval and rollupWriterRenewSafetyMargin below
// — to exercise a full renew/retry/give-up cycle in milliseconds instead of minutes, saving and
// restoring the production value around each test.
var rollupWriterLockTTL = 10 * time.Minute

// rollupWriterRenewRetryInterval is how soon a FAILED renewal is retried, instead of waiting out
// the normal ttl/3 cadence (round-3 review PS-2, 02-10-2026). The previous renewal goroutine
// logged the FIRST Extend error and returned for good — nothing told the caller, which kept
// writing under context.Background() while the live writer could already be re-acquiring the
// same key. A single transient Redis hiccup is worth retrying quickly; only running out of TTL
// margin (see below), or Extend reporting the lock itself is gone, ends the hold.
var rollupWriterRenewRetryInterval = 3 * time.Second

// rollupWriterRenewSafetyMargin is how much of the TTL must remain, measured from the last
// renewal that actually SUCCEEDED, before a run of transient Extend failures gives up rather than
// keep retrying. One minute leaves a wide margin either way: at the normal ttl/3 cadence a single
// missed tick alone leaves far more than this before the key could possibly expire, so this only
// starts to bind on a sustained outage — and it still cancels the hold well before the real
// Redis TTL would have lapsed under the live writer's feet.
var rollupWriterRenewSafetyMargin = time.Minute

// ErrRollupWriterLockLost is the context.Cause set on the context HoldRollupWriterLock returns
// once the hold is confirmed lost: either Extend reports the key itself is gone/expired/re-owned,
// or a run of transient Extend failures has used up the TTL's safety margin since the last
// renewal that actually succeeded. A caller tells this apart from an ORDINARY ctx.Done() (its own
// SIGTERM, a parent deadline, ...) with errors.Is(context.Cause(holdCtx), ErrRollupWriterLockLost).
var ErrRollupWriterLockLost = errors.New("the live rollup writer's lock was lost")

// HoldRollupWriterLock acquires RollupWriterLockName, waiting up to waitFor for the live writer
// to finish its current pass (it holds the lock only while a pass runs), and keeps it renewed
// until the returned release is called. release is safe to call more than once. err is non-nil
// when the lock could not be taken in time or Redis failed: the caller must not write.
//
// 🔴 The returned holdCtx — not ctx — is what a caller MUST run its writes under (round-3 review
// PS-1/PS-3, 02-10-2026). It is a child of ctx (so the caller's own cancellation, e.g. a signal,
// still reaches it) that additionally carries its OWN cancellation, via context.WithCancelCause:
// a transient Extend error is retried every rollupWriterRenewRetryInterval for as long as
// rollupWriterLockTTL has not run out (minus rollupWriterRenewSafetyMargin) since the last
// renewal that actually succeeded, and holdCtx is cancelled, with ErrRollupWriterLockLost as its
// cause, the moment that margin is gone or as soon as Extend reports the key is no longer ours.
// The PREVIOUS version logged the first Extend failure and simply returned from the renewal
// goroutine, leaving the caller writing under context.Background() with no way to learn the hold
// was gone while the live writer could already be re-acquiring and writing beside it.
func HoldRollupWriterLock(ctx context.Context, lock *distributed.Lock, waitFor, poll time.Duration) (holdCtx context.Context, release func(), err error) {
	deadline := time.Now().Add(waitFor)
	var owner string
	for {
		owner, err = lock.Acquire(ctx, RollupWriterLockName, rollupWriterLockTTL)
		if err != nil {
			return nil, nil, fmt.Errorf("acquire %s: %w", RollupWriterLockName, err)
		}
		if owner != "" {
			break
		}
		if time.Now().After(deadline) {
			return nil, nil, fmt.Errorf("the live rollup writer still holds %s after %s", RollupWriterLockName, waitFor)
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(poll):
		}
	}

	holdCtx, cancelHold := context.WithCancelCause(ctx)

	// renewCtx is deliberately decoupled from ctx's own cancellation (context.WithoutCancel): the
	// hold's lifecycle — when it stops trying to renew — is controlled explicitly by release()
	// below, never implicitly by the caller's context going away. If ctx is cancelled (a signal),
	// holdCtx cancels too (automatically, being its child) and the caller's write loop stops, but
	// the renewal goroutine keeps the real Redis lock alive until release() actually runs — which
	// is what lets a cancelled run still roll back cleanly and release the lock afterward, instead
	// of racing an Extend that would fail on an already-cancelled context.
	renewCtx, stopRenew := context.WithCancel(context.WithoutCancel(ctx))
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		ttl := rollupWriterLockTTL
		renewInterval := ttl / 3
		lastRenewed := time.Now()
		timer := time.NewTimer(renewInterval)
		defer timer.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-timer.C:
				extendErr := lock.Extend(renewCtx, RollupWriterLockName, owner, ttl)
				if extendErr == nil {
					lastRenewed = time.Now()
					timer.Reset(renewInterval)
					continue
				}
				if errors.Is(extendErr, distributed.ErrLockNotHeld) {
					slog.Error("the rollup writer lock is no longer held by this backfill; the live writer may already be running beside it", "error", extendErr)
					cancelHold(fmt.Errorf("%w: %v", ErrRollupWriterLockLost, extendErr))
					return
				}
				// Transient: the Redis call itself failed, not a report that the key is gone.
				// Retry sooner than the normal cadence, but only while a renewal could still land
				// before the TTL (minus its safety margin) runs out since the last one that did.
				if time.Since(lastRenewed) >= ttl-rollupWriterRenewSafetyMargin {
					slog.Error("the rollup writer lock has not renewed since before its safety margin; giving up the hold",
						"error", extendErr, "lastRenewed", lastRenewed, "ttl", ttl)
					cancelHold(fmt.Errorf("%w: renewal has been failing since %s, safety margin exhausted: %v",
						ErrRollupWriterLockLost, lastRenewed.Format(time.RFC3339), extendErr))
					return
				}
				slog.Warn("could not renew the rollup writer lock; retrying", "error", extendErr, "lastRenewed", lastRenewed)
				timer.Reset(rollupWriterRenewRetryInterval)
			}
		}
	}()

	released := false
	return holdCtx, func() {
		if released {
			return
		}
		released = true
		stopRenew()
		<-renewed
		// Marks holdCtx Done even on the ordinary, nothing-went-wrong path, so nothing downstream
		// can go on treating it as live once the lock itself is no longer held. A no-op if the
		// renewal goroutine already cancelled it above — only the FIRST cancel call's cause wins.
		cancelHold(nil)
		if err := lock.Release(ctx, RollupWriterLockName, owner); err != nil {
			slog.Error("backfill could not release the rollup writer lock; it expires on its own", "error", err, "ttl", rollupWriterLockTTL)
		}
	}, nil
}
