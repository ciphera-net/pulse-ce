package jobs

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Unit tests for RunSafely: panic recovery (counted + loop-safe) and the per-tick
// run-status accounting + heartbeat-on-success. These use synthetic worker-label
// values so the assertions read absolute counts off the global registry without
// colliding with the real worker names other tests may touch.
//
// The repo vendors client_model (dto) but not client_golang/testutil, so metric
// values are read via the collector's Write into a dto.Metric — the same idiom the
// metrics package's own tests use.

// counterVal reads the current value of one CounterVec cell.
func counterVal(t *testing.T, cv *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	c, err := cv.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues(%v): %v", labels, err)
	}
	var m dto.Metric
	if err := c.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// gaugeVal reads the current value of one GaugeVec cell.
func gaugeVal(t *testing.T, gv *prometheus.GaugeVec, labels ...string) float64 {
	t.Helper()
	g, err := gv.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues(%v): %v", labels, err)
	}
	var m dto.Metric
	if err := g.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("write gauge: %v", err)
	}
	return m.GetGauge().GetValue()
}

// gatheredCounter returns (value, found) for one counter series identified by
// metric name + an exact label set, read off prometheus.DefaultGatherer. Unlike
// GetMetricWithLabelValues (which CREATES the cell as a side effect), this only
// observes what is already registered — so `found=false` genuinely means the cell
// was never warmed. Used by the FIX 3 warming regression tests.
func gatheredCounter(t *testing.T, name string, labels map[string]string) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if len(got) != len(labels) {
				continue
			}
			match := true
			for k, v := range labels {
				if got[k] != v {
					match = false
					break
				}
			}
			if match {
				return m.GetCounter().GetValue(), true
			}
		}
	}
	return 0, false
}

// TestWarmMetricsPanicsCellsExistAtZero is the FIX 3 warming regression for the
// billing-worker panic counter: after WarmMetrics() (called by every worker
// constructor at startup), pulse_billing_worker_panics_total{worker} must EXIST at
// value 0 for each worker — so the PulseBillingWorkerPanic increase()>0 rule can
// observe a first-ever panic as a 0→1 step. Read via DefaultGatherer so a missing
// (unwarmed) cell is a genuine failure, not silently created by the assertion.
func TestWarmMetricsPanicsCellsExistAtZero(t *testing.T) {
	WarmMetrics()
	for _, w := range []string{workerLifecycle, workerOdooSync, workerBalanceSync, WorkerUsageChecker} {
		v, ok := gatheredCounter(t, "pulse_billing_worker_panics_total", map[string]string{"worker": w})
		if !ok {
			t.Errorf("pulse_billing_worker_panics_total{worker=%q} not warmed (series absent)", w)
			continue
		}
		if v != 0 {
			t.Errorf("pulse_billing_worker_panics_total{worker=%q} = %v, want warmed 0", w, v)
		}
	}
}

func TestRunSafelyRecoversPanicAndCounts(t *testing.T) {
	const worker = "test_panic_worker"

	// A panicking tick must be recovered (no crash), counted on the panics vector,
	// and accounted as an error run — never as success (no heartbeat).
	RunSafely(worker, func() RunOutcome {
		panic("boom")
	})

	if got := counterVal(t, metrics.BillingWorkerPanics, worker); got != 1 {
		t.Errorf("panics_total{worker=%q} = %v, want 1", worker, got)
	}
	if got := counterVal(t, metrics.BillingWorkerRuns, worker, "error"); got != 1 {
		t.Errorf("runs_total{worker=%q,status=error} = %v, want 1", worker, got)
	}
	if got := counterVal(t, metrics.BillingWorkerRuns, worker, "success"); got != 0 {
		t.Errorf("a panicking tick must not count as success, got %v", got)
	}

	// The loop survives: a subsequent clean tick still runs and is accounted.
	ran := false
	RunSafely(worker, func() RunOutcome {
		ran = true
		return RunSuccess
	})
	if !ran {
		t.Fatal("RunSafely did not invoke fn after a prior panic — the loop must survive")
	}
	if got := counterVal(t, metrics.BillingWorkerRuns, worker, "success"); got != 1 {
		t.Errorf("post-panic success not counted: runs_total{status=success} = %v, want 1", got)
	}
	// A second panic increments the panic counter again (proves it keeps counting).
	RunSafely(worker, func() RunOutcome { panic("boom2") })
	if got := counterVal(t, metrics.BillingWorkerPanics, worker); got != 2 {
		t.Errorf("panics_total{worker=%q} = %v after 2 panics, want 2", worker, got)
	}
}

func TestRunSafelyAccountsEachOutcome(t *testing.T) {
	// Each distinct outcome maps to its own runs_total{status} sample; the HEALTHY
	// outcomes (success + disabled) stamp the heartbeat gauge, the unhealthy ones
	// (error, lock_busy) do not. A config-disabled worker deliberately idling is a
	// live loop, so it must keep its heartbeat fresh (FIX 2) — runs_total{status}
	// is the disambiguator between "idle-by-config" and "actually working".
	cases := []struct {
		worker    string
		outcome   RunOutcome
		status    string
		heartbeat bool // does this outcome stamp the last-success gauge?
	}{
		{"test_ok_worker", RunSuccess, "success", true},
		{"test_err_worker", RunError, "error", false},
		{"test_busy_worker", RunLockBusy, "lock_busy", false},
		{"test_off_worker", RunDisabled, "disabled", true},
	}
	for _, tc := range cases {
		RunSafely(tc.worker, func() RunOutcome { return tc.outcome })
		if got := counterVal(t, metrics.BillingWorkerRuns, tc.worker, tc.status); got != 1 {
			t.Errorf("runs_total{worker=%q,status=%q} = %v, want 1", tc.worker, tc.status, got)
		}
		hb := gaugeVal(t, metrics.BillingWorkerLastSuccess, tc.worker)
		if tc.heartbeat {
			if hb <= 0 {
				t.Errorf("%q tick must stamp heartbeat for %q, got %v", tc.status, tc.worker, hb)
			}
		} else if hb != 0 {
			t.Errorf("%q tick must not stamp heartbeat for %q, got %v", tc.status, tc.worker, hb)
		}
	}
}

// TestRunSafelyDisabledStampsHeartbeat isolates FIX 2: a config-disabled worker's
// tick is a live, healthy no-op and MUST stamp the heartbeat (so the Stale/Missing
// rules never page on a healthy idle worker), while still counting under
// runs_total{status="disabled"} as the disambiguator.
func TestRunSafelyDisabledStampsHeartbeat(t *testing.T) {
	const worker = "test_disabled_heartbeat_worker"

	RunSafely(worker, func() RunOutcome { return RunDisabled })

	if got := counterVal(t, metrics.BillingWorkerRuns, worker, "disabled"); got != 1 {
		t.Errorf("runs_total{worker=%q,status=disabled} = %v, want 1", worker, got)
	}
	if got := gaugeVal(t, metrics.BillingWorkerLastSuccess, worker); got <= 0 {
		t.Errorf("a disabled (healthy idle) tick must stamp a positive heartbeat for %q, got %v", worker, got)
	}
}

// TestRunWorkerLoopRetriesSoonAfterLockBusy is the regression test for the
// 29-07-2026 false alarm: a tick that returned lock_busy must NOT wait a full
// interval before trying again.
//
// The bug it guards: on a rolling deploy the outgoing pod still holds the
// distributed lock when the incoming pod takes its single initial tick. That tick
// returns lock_busy, which deliberately does not stamp the heartbeat; the old pod
// then exits and takes its own heartbeat series with it. With a plain Ticker the
// next attempt was one full interval away — 6h for balance_sync — so
// absent(...last_success_timestamp...) fired at its 30m `for:` and stood for hours,
// on every single deploy.
//
// Asserted by TIME, not by call count alone: a loop that merely retried eventually
// would also reach 2 calls. What must hold is that the second call lands nearer
// LockBusyRetry than `interval`.
func TestRunWorkerLoopRetriesSoonAfterLockBusy(t *testing.T) {
	origRetry := LockBusyRetry
	LockBusyRetry = 20 * time.Millisecond
	defer func() { LockBusyRetry = origRetry }()

	const interval = 5 * time.Second // "6 hours", scaled: must NOT be waited on

	var mu sync.Mutex
	var calls []time.Time
	done := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go RunWorkerLoop(ctx, "test_lockbusy_retry", time.Millisecond, interval, func() RunOutcome {
		mu.Lock()
		calls = append(calls, time.Now())
		n := len(calls)
		mu.Unlock()
		if n == 1 {
			return RunLockBusy // the contended first tick, as during a rolling deploy
		}
		if n == 2 {
			close(done)
		}
		return RunSuccess
	})

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		mu.Lock()
		n := len(calls)
		mu.Unlock()
		t.Fatalf("second tick never happened within 2s after a lock_busy tick (calls=%d); "+
			"the loop is waiting the full interval again", n)
	}

	mu.Lock()
	gap := calls[1].Sub(calls[0])
	mu.Unlock()
	if gap >= interval {
		t.Errorf("retry gap %v >= interval %v — lock_busy did not shorten the wait", gap, interval)
	}
}

// TestRunWorkerLoopUsesFullIntervalAfterSuccess is the other half: the fast retry
// must apply ONLY to lock_busy. A successful tick that also retried in 20ms would
// turn a 6-hourly billing job into a hot loop against Mollie and Odoo.
func TestRunWorkerLoopUsesFullIntervalAfterSuccess(t *testing.T) {
	origRetry := LockBusyRetry
	LockBusyRetry = 5 * time.Millisecond
	defer func() { LockBusyRetry = origRetry }()

	var mu sync.Mutex
	var n int

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go RunWorkerLoop(ctx, "test_success_interval", time.Millisecond, 3*time.Second, func() RunOutcome {
		mu.Lock()
		n++
		mu.Unlock()
		return RunSuccess
	})

	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	got := n
	mu.Unlock()
	if got != 1 {
		t.Errorf("ticks in 150ms: got %d, want 1 — a successful tick must wait the full interval", got)
	}
}
