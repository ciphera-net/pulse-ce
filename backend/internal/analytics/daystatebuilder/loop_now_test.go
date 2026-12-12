package daystatebuilder

import (
	"testing"
	"time"
)

// TestLoopNowDefaultsToRealClock pins Loop.now()'s fallback: a Loop with Now left nil (every
// production construction, cmd/pulse-daystate/main.go) must read the real wall clock, never a
// zero time.Time or a cached value from a previous call.
func TestLoopNowDefaultsToRealClock(t *testing.T) {
	l := &Loop{}
	before := time.Now()
	got := l.now()
	after := time.Now()
	if got.Before(before) || got.After(after) {
		t.Fatalf("l.now() = %s, want something in [%s, %s] (the real clock)", got, before, after)
	}
}

// TestLoopNowUsesInjectedClockWhenSet is PULSE-340's seam itself: once Now is set, l.now() must
// return EXACTLY that, repeatedly, regardless of how much real wall-clock time elapses between
// calls — the property a long-running integration test (internal/cdc's
// TestDaystateEndToEndPipeline) depends on to keep the scheduler's notion of "today" fixed for
// its whole run instead of letting it drift, possibly across a real site-local midnight, while
// the test is still in flight.
func TestLoopNowUsesInjectedClockWhenSet(t *testing.T) {
	frozen := time.Date(2026, 10, 24, 22, 0, 30, 0, time.UTC) // inside the 2026 Brussels DST fall-back day
	l := &Loop{Now: func() time.Time { return frozen }}

	first := l.now()
	time.Sleep(10 * time.Millisecond) // real time moves; the injected clock must not
	second := l.now()

	if !first.Equal(frozen) || !second.Equal(frozen) {
		t.Fatalf("l.now() = %s, %s, want %s both times (unaffected by elapsed real time)", first, second, frozen)
	}
}
