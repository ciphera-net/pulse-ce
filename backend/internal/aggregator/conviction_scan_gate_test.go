package aggregator

// White-box, DB-FREE unit tests (package aggregator, not aggregator_test) for PR-1's L2a
// throttle on the two conviction-driven derivations: convictionSpanCache (selfheal.go, behind
// Aggregator.convictionChangedSpans) and convictionMarkGate (rollup_writer.go, behind
// RollupWriter.markConvictionDirtyRollupsThrottled). Both gates are pure state machines over an
// injected clock, so these run with a counting fake standing in for the database and need no
// TEST_DATABASE_URL — they are part of the `unit` CI step (go test -short ./internal/...).
//
// DB-backed proof that a conviction landing INSIDE the gate window is still picked up — not
// lost, just delayed to the next DUE pass — lives separately:
// TestSelfHealPicksUpAConvictionRecordedInsideTheGateWindowOnTheNextDuePass (selfheal_test.go)
// and TestDashboardRollupsSelfHealOnConvictionAndRestore (rollups_test.go).

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateStep is one call in a table-driven throttle test: advance the clock to `at`, optionally
// fail the underlying derivation, and assert how many times it has been called IN TOTAL once
// this step returns.
type gateStep struct {
	name        string
	at          time.Time
	injectErr   bool
	wantErr     bool
	wantCallsBy int // cumulative compute() calls expected after this step
}

// TestConvictionSpanCacheThrottlesRecomputation pins convictionSpanCache.get directly — no
// Aggregator, no context, no SQL: compute() is a counting fake.
//
// Mutation checks (run by hand, see the PR's own notes): set convictionScanInterval to 0 →
// "reuses within 5 min" step fails (every call recomputes). Make convictionScanInterval
// effectively infinite (or delete the `now.Sub(c.computedAt) < convictionScanInterval` disjunct
// entirely, caching forever) → the "recomputes after" step fails (stays cached).
func TestConvictionSpanCacheThrottlesRecomputation(t *testing.T) {
	var cache convictionSpanCache
	calls := 0
	sentinelErr := errors.New("transient failure")

	t0 := time.Now()
	steps := []gateStep{
		{name: "first pass after process start always computes", at: t0, wantCallsBy: 1},
		{name: "reuses within 5 min (+1min)", at: t0.Add(1 * time.Minute), wantCallsBy: 1},
		{name: "reuses within 5 min (+4m59s)", at: t0.Add(4*time.Minute + 59*time.Second), wantCallsBy: 1},
		{name: "recomputes after 5 min", at: t0.Add(5 * time.Minute), wantCallsBy: 2},
		{name: "reuses the NEW result within its own 5 min", at: t0.Add(5*time.Minute + 30*time.Second), wantCallsBy: 2},
		// * The second compute (step above) set computedAt = t0+5min, so the error step below
		// * must itself be >=5min past THAT, not past t0 — otherwise the gate is still within
		// * its window and never calls compute at all, which would prove nothing about errors.
		{name: "an error is never cached: due again at the next interval", at: t0.Add(10 * time.Minute), injectErr: true, wantErr: true, wantCallsBy: 3},
		{name: "the very next call retries rather than waiting out the interval", at: t0.Add(10*time.Minute + 1*time.Second), wantCallsBy: 4},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			compute := func() ([]convictionSpan, error) {
				calls++
				if step.injectErr {
					return nil, sentinelErr
				}
				return []convictionSpan{{siteID: "sentinel"}}, nil
			}
			_, err := cache.get(step.at, compute)
			if step.wantErr && !errors.Is(err, sentinelErr) {
				t.Fatalf("get() error = %v, want the injected sentinel", err)
			}
			if !step.wantErr && err != nil {
				t.Fatalf("get() unexpected error: %v", err)
			}
			if calls != step.wantCallsBy {
				t.Errorf("cumulative compute() calls = %d, want %d", calls, step.wantCallsBy)
			}
		})
	}
}

// TestConvictionChangedSpansUsesTheGate proves Aggregator.convictionChangedSpans is wired
// THROUGH convictionSpanCache rather than calling its DB derivation directly — the test seam
// (convictionSpansForTest) stands in for the database, counting calls the same way
// TestConvictionSpanCacheThrottlesRecomputation does for the gate in isolation.
func TestConvictionChangedSpansUsesTheGate(t *testing.T) {
	calls := 0
	a := &Aggregator{
		convictionSpansForTest: func() ([]convictionSpan, error) {
			calls++
			return nil, nil
		},
	}
	ctx := context.Background()
	t0 := time.Now()

	if _, err := a.convictionChangedSpans(ctx, t0); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if _, err := a.convictionChangedSpans(ctx, t0.Add(time.Minute)); err != nil {
		t.Fatalf("second call: %v", err)
	}
	if calls != 1 {
		t.Fatalf("compute calls = %d after two calls one minute apart, want 1 (second should be served from cache)", calls)
	}

	if _, err := a.convictionChangedSpans(ctx, t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("third call: %v", err)
	}
	if calls != 2 {
		t.Fatalf("compute calls = %d after a third call 6 minutes after the first, want 2 (gate should be due again)", calls)
	}
}

// TestConvictionMarkGateThrottlesRecomputation is convictionMarkGate's own version of
// TestConvictionSpanCacheThrottlesRecomputation. It is a SEPARATE type with a separate test
// (not a parameterised re-run of the same table) because convictionMarkGate has no RESULT to
// cache — only "was it run" — which is exactly the asymmetry convictionMarkGate's own doc
// comment names: this gate may never suppress a mark forever, so what it memoizes is narrower
// than convictionSpanCache's, and the test below is shaped around THAT difference rather than
// sharing a table with the other type.
func TestConvictionMarkGateThrottlesRecomputation(t *testing.T) {
	var gate convictionMarkGate
	calls := 0
	sentinelErr := errors.New("transient failure")

	t0 := time.Now()
	steps := []gateStep{
		{name: "first pass after process start always computes", at: t0, wantCallsBy: 1},
		{name: "reuses within 5 min (+1min)", at: t0.Add(1 * time.Minute), wantCallsBy: 1},
		{name: "reuses within 5 min (+4m59s)", at: t0.Add(4*time.Minute + 59*time.Second), wantCallsBy: 1},
		{name: "recomputes after 5 min", at: t0.Add(5 * time.Minute), wantCallsBy: 2},
		// * The second compute (step above) set computedAt = t0+5min, so this step must itself
		// * be >=5min past THAT, not past t0 — see the identical note on the span-cache test.
		{name: "an error is never cached: due again at the next interval", at: t0.Add(10 * time.Minute), injectErr: true, wantErr: true, wantCallsBy: 3},
		{name: "the very next call retries rather than waiting out the interval", at: t0.Add(10*time.Minute + 1*time.Second), wantCallsBy: 4},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			compute := func() error {
				calls++
				if step.injectErr {
					return sentinelErr
				}
				return nil
			}
			err := gate.run(step.at, compute)
			if step.wantErr && !errors.Is(err, sentinelErr) {
				t.Fatalf("run() error = %v, want the injected sentinel", err)
			}
			if !step.wantErr && err != nil {
				t.Fatalf("run() unexpected error: %v", err)
			}
			if calls != step.wantCallsBy {
				t.Errorf("cumulative compute() calls = %d, want %d", calls, step.wantCallsBy)
			}
		})
	}
}

// TestMarkConvictionDirtyRollupsThrottledUsesTheGate is
// TestConvictionChangedSpansUsesTheGate's counterpart for the rollup writer's own gated entry
// point.
func TestMarkConvictionDirtyRollupsThrottledUsesTheGate(t *testing.T) {
	calls := 0
	w := &RollupWriter{
		markConvictionDirtyRollupsForTest: func(ctx context.Context, now time.Time) error {
			calls++
			return nil
		},
	}
	ctx := context.Background()
	t0 := time.Now()

	if err := w.markConvictionDirtyRollupsThrottled(ctx, t0); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if err := w.markConvictionDirtyRollupsThrottled(ctx, t0.Add(time.Minute)); err != nil {
		t.Fatalf("second call: %v", err)
	}
	if calls != 1 {
		t.Fatalf("compute calls = %d after two calls one minute apart, want 1 (second should be skipped)", calls)
	}

	if err := w.markConvictionDirtyRollupsThrottled(ctx, t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("third call: %v", err)
	}
	if calls != 2 {
		t.Fatalf("compute calls = %d after a third call 6 minutes after the first, want 2 (gate should be due again)", calls)
	}
}

// TestConvictionMarkGateSerializesConcurrentCallers pins the fix for a check-then-act race:
// convictionMarkGate.run used to lock, read `due`, UNLOCK, then call compute() and only re-lock
// to record the outcome — so N callers arriving at the same instant each observed `due == true`
// before any of them finished, and all N called compute(), defeating the throttle this gate
// exists to provide. The mutex must be held across the whole due-check + compute() + record
// sequence, exactly like convictionSpanCache.get() below.
//
// MUTATION CHECK: reintroduce the unlock-before-compute gap (drop the `defer` and add an
// intermediate `g.mu.Unlock()` immediately after reading `due`, with a second `g.mu.Lock()`
// before `compute()`) → this test fails (calls > 1). Restored and reverified green.
func TestConvictionMarkGateSerializesConcurrentCallers(t *testing.T) {
	var gate convictionMarkGate
	var calls int64
	t0 := time.Now()

	const n = 20
	release := make(chan struct{})
	var ready sync.WaitGroup
	var done sync.WaitGroup
	ready.Add(n)
	done.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer done.Done()
			ready.Done()
			<-release // all goroutines call run() at the same instant, not in a loose race
			_ = gate.run(t0, func() error {
				atomic.AddInt64(&calls, 1)
				time.Sleep(20 * time.Millisecond) // widen the window a buggy implementation would miss
				return nil
			})
		}()
	}
	ready.Wait()
	close(release)
	done.Wait()

	if calls != 1 {
		t.Fatalf("compute() called %d times across %d concurrent callers at the same instant, want 1 (the gate must serialize the whole check-compute-record sequence)", calls, n)
	}
}

// TestConvictionSpanCacheSerializesConcurrentCallers is convictionMarkGate's test above, run
// against its sibling, which already holds its mutex across the whole operation
// (`c.mu.Lock(); defer c.mu.Unlock()` wraps the call to compute()). It is expected to pass
// unmodified — proving the two gates now give the SAME concurrency guarantee for the same
// business rule, which was the asymmetry the mark-gate bug introduced.
func TestConvictionSpanCacheSerializesConcurrentCallers(t *testing.T) {
	var cache convictionSpanCache
	var calls int64
	t0 := time.Now()

	const n = 200
	release := make(chan struct{})
	var ready sync.WaitGroup
	var done sync.WaitGroup
	ready.Add(n)
	done.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer done.Done()
			ready.Done()
			<-release
			_, _ = cache.get(t0, func() ([]convictionSpan, error) {
				atomic.AddInt64(&calls, 1)
				time.Sleep(5 * time.Millisecond)
				return []convictionSpan{{siteID: "sentinel"}}, nil
			})
		}()
	}
	ready.Wait()
	close(release)
	done.Wait()

	if calls != 1 {
		t.Fatalf("compute() called %d times across %d concurrent callers at the same instant, want 1", calls, n)
	}
}
