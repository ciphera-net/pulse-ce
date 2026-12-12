package jobs

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// worker_metrics.go carries the shared observability seam for the billing-family
// workers (design 16-07-2026 §1/§2): a panic-recovering run wrapper and the tiny
// per-tick run-outcome vocabulary the workers report into
// pulse_billing_worker_runs_total. Exported 25-08-2026 so the usage checker
// (internal/usagechecker — billing-adjacent, same metric family) uses the ONE
// seam instead of growing a drifting copy; any future worker that wants this
// pattern should import it too, never re-implement it.

// Billing worker names — the pulse_billing_worker_* metrics' `worker` label.
// These MUST match the values the Prometheus rules key on (design §3): a rule
// says {worker="odoo_sync"}, so a typo here silently breaks its dead-man watch.
// Adding a name here is a THREE-part change in the same commit: this list (which
// feeds WarmMetrics), the longhand list in worker_metrics_test.go's warming
// test, and the paired Stale + absent() rules in the Prometheus tree.
const (
	workerLifecycle   = "lifecycle"
	workerOdooSync    = "odoo_sync"
	workerBalanceSync = "balance_sync"

	// WorkerUsageChecker is exported for internal/usagechecker, which lives in
	// its own package but reports into the same pulse_billing_worker_* family.
	WorkerUsageChecker = "usage_checker"
)

// RunOutcome is the per-tick result a worker's run() reports so the Start loop can
// account it into pulse_billing_worker_runs_total{worker,status} and stamp the
// heartbeat on a HEALTHY tick. The four values map the honest early-return paths:
//   - RunSuccess: the pass completed its work (heartbeat stamped — a live loop)
//   - RunError: an infrastructure error aborted the pass (lock error, a failed
//     due-scan) — NOT a per-row data failure, which the workers handle in-band
//   - RunLockBusy: another instance holds the distributed lock (a healthy no-op;
//     a nil lock is single-instance and never reports busy)
//   - RunDisabled: the worker is unconfigured (no Odoo / no org token) and no-ops
//     (heartbeat stamped — a config-disabled worker deliberately idling is a LIVE,
//     healthy loop, not a dead one; the runs_total{status="disabled"} counter is
//     the disambiguator when someone needs to tell "idle-by-config" from "working")
type RunOutcome string

const (
	RunSuccess  RunOutcome = "success"
	RunError    RunOutcome = "error"
	RunLockBusy RunOutcome = "lock_busy"
	RunDisabled RunOutcome = "disabled"
)

// WarmMetrics pre-creates the increase()-watched counter cells for the billing
// workers so they exist at 0 from the very first scrape. A CounterVec cell is born
// lazily on its first Inc(); a series that first appears at value 1 is empirically
// never seen by increase(...) > 0 (there is no prior sample to diff against), so
// the PulseBillingWorkerPanic rule would miss a process's first-ever panic. Warming
// pulse_billing_worker_panics_total{worker} to 0 for each worker constant makes the
// 0→1 step observable.
//
// Called from each worker's constructor (idempotent: Add(0) neither creates a
// spurious count nor double-counts). Kept in internal/jobs — where the worker
// constants live and metrics is already imported — so there is no import cycle.
func WarmMetrics() {
	for _, w := range []string{workerLifecycle, workerOdooSync, workerBalanceSync, WorkerUsageChecker} {
		metrics.BillingWorkerPanics.WithLabelValues(w).Add(0)
	}
}

// RunSafely invokes one worker tick under panic recovery. A panic inside fn is
// recovered, counted on pulse_billing_worker_panics_total{worker}, and logged with
// its stack — so a single bad tick can no longer kill the ticker goroutine for the
// life of the process (design §2, gap 2). The recovered outcome is reported as an
// error tick; a clean fn returns its own outcome unchanged.
//
// fn returns the tick's RunOutcome; RunSafely records the run-status counter and
// stamps the worker heartbeat on a HEALTHY tick, so every Start loop gets identical
// accounting from one place. It returns the outcome so the loop can decide when to
// tick next — see RunWorkerLoop.
//
// Heartbeat policy: stamp on RunSuccess AND RunDisabled — both are a live, healthy
// loop advancing on schedule (a config-disabled worker deliberately no-ops; it is
// NOT dead), so its heartbeat must stay fresh or the Stale/Missing rules would page
// on a perfectly healthy idle worker. Do NOT stamp on RunLockBusy or RunError:
// lock_busy means another instance owns the work (its heartbeat carries freshness),
// and error means the tick genuinely failed. runs_total{status} remains the
// disambiguator between "idle-by-config" and "actually working".
//
// ⚠️ The lock_busy half of that policy rests on an assumption that is only true
// while the OTHER instance stays alive — see RunWorkerLoop, which is what makes it
// true in the case that broke it (a rolling deploy).
func RunSafely(worker string, fn func() RunOutcome) RunOutcome {
	outcome := RunError
	func() {
		defer func() {
			if r := recover(); r != nil {
				metrics.BillingWorkerPanics.WithLabelValues(worker).Inc()
				slog.Error("billing worker recovered from panic",
					"component", "billing", "worker", worker, "panic", r, "stack", string(debug.Stack()))
				outcome = RunError
			}
		}()
		outcome = fn()
	}()

	metrics.BillingWorkerRuns.WithLabelValues(worker, string(outcome)).Inc()
	if outcome == RunSuccess || outcome == RunDisabled {
		metrics.BillingWorkerHeartbeat(worker)
	}
	return outcome
}

// LockBusyRetry is how soon a worker re-attempts a tick that did NO WORK because
// another instance held the distributed lock.
//
// 🔴 WHY THIS EXISTS — a real 5.5-hour false alarm on 29-07-2026. The heartbeat
// policy above declines to stamp on lock_busy, reasoning that "another instance
// owns the work, its heartbeat carries freshness". That is true while the other
// instance stays alive, and a ROLLING DEPLOY is exactly when it does not:
//
//	07:50:37  new pod starts; old pod still Terminating and still holds the lock
//	07:52:39  new pod's single initial tick -> lock_busy -> no heartbeat stamped
//	~07:53    old pod exits; its heartbeat series goes with it
//	          => NOBODY is stamping, and the next tick is a full interval away
//	08:21:40  absent(...{worker="balance_sync"}) + for:30m fires. Measured: this
//	          matched the observed alert startsAt to the second.
//
// balance_sync ticks every 6h, so that warning stood for ~5.5 hours and cleared
// itself — meaning every single deploy of pulse-backend manufactured one. The same
// hole exists for lifecycle (1h) and is why odoo_sync (5m) never showed it.
//
// The fix is not to stamp the heartbeat on lock_busy — that would make
// last_success_timestamp lie about success, and would mask a worker genuinely
// starved of its lock forever. The fix is that A TICK THAT DID NO WORK SHOULD NOT
// WAIT A FULL INTERVAL TO TRY AGAIN. 2 minutes comfortably outlasts a rolling
// update's overlap (terminationGracePeriod + the 10m lock TTL's worst case is
// covered by simply retrying again), and is far inside the 30m `for:` on every
// dead-man rule, so a contended tick can no longer create an alerting hole.
// A var, not a const, solely so the test can shrink it — the loop is a timing
// behaviour and a 2-minute constant would make asserting it a 2-minute test.
var LockBusyRetry = 2 * time.Minute

// RunWorkerLoop is the shared tick loop for the billing workers: an initial delay,
// then fn every `interval` — except after a lock_busy tick, which retries in
// LockBusyRetry instead. Self-scheduling (a timer per iteration) rather than a
// fixed Ticker, because the whole point is that the next delay depends on the last
// outcome. It also means the interval is measured from the END of a pass, so a long
// pass can no longer immediately re-trigger itself on a backed-up ticker channel.
func RunWorkerLoop(ctx context.Context, worker string, initialDelay, interval time.Duration, fn func() RunOutcome) {
	delay := initialDelay
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			slog.Info("billing worker stopped", "component", "billing", "worker", worker)
			return
		case <-timer.C:
		}

		if RunSafely(worker, fn) == RunLockBusy {
			delay = LockBusyRetry
			slog.Debug("billing worker tick was lock_busy; retrying sooner",
				"component", "billing", "worker", worker, "retry_in", LockBusyRetry)
			continue
		}
		delay = interval
	}
}
