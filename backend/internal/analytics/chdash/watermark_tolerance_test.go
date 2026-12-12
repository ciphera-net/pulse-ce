package chdash

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Ruling 06-10-2026 (faster reads): a read may be a few seconds behind rather than wait for the
// next CDC commit, and a range that ended before the request needs nothing committed after its own
// end. Measured before the change: ~2 in 5 requests paid 1.1-1.4 s in WaitForWatermark, closed
// ranges included. These pin both halves AND the safety property that survives them: a watermark
// that is really behind still holds the read back.

func newToleranceTestClient(t *testing.T, wm *fakeWatermark, tolerance time.Duration) *Client {
	t.Helper()
	c := newMemoTestClient(t, wm)
	c.watermarkTolerance = tolerance
	return c
}

// A watermark inside the tolerance is caught up: no poll, one read.
// MUTATION CHECK: dropping the tolerance from WaitForWatermark makes this go stale.
func TestWatermarkWithinToleranceDoesNotWait(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-time.Second)}
	c := newToleranceTestClient(t, wm, 3*time.Second)
	start := time.Now()
	if err := c.WaitForWatermark(context.Background(), snap, 200*time.Millisecond); err != nil {
		t.Fatalf("watermark 1s behind with a 3s tolerance: got %v, want caught up", err)
	}
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("returned after %v: it polled instead of accepting the watermark", took)
	}
	if n := wm.count(); n != 1 {
		t.Errorf("watermark reads = %d, want 1", n)
	}
}

// A watermark further behind than the tolerance still waits and then goes stale, so a lagging CDC
// is never served as current.
func TestWatermarkBeyondToleranceStillGoesStale(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-10 * time.Second)}
	c := newToleranceTestClient(t, wm, 3*time.Second)
	err := c.WaitForWatermark(context.Background(), snap, 150*time.Millisecond)
	if !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("watermark 10s behind with a 3s tolerance: got %v, want ErrWatermarkStale", err)
	}
	if n := wm.count(); n < 2 {
		t.Errorf("watermark reads = %d, want it to have polled before giving up", n)
	}
}

// Zero tolerance is the strict wait: one second behind is not caught up.
func TestWatermarkZeroToleranceIsStrict(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-time.Second)}
	c := newToleranceTestClient(t, wm, 0)
	if err := c.WaitForWatermark(context.Background(), snap, 120*time.Millisecond); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("zero tolerance, watermark 1s behind: got %v, want ErrWatermarkStale", err)
	}
}

// A range that ended an hour before the request only needs the watermark to reach that end; the
// same lag on a range that reaches now still holds the read back. maxRows is 0 in the test client,
// so checkRowGuard is exactly its watermark wait.
// MUTATION CHECK: dropping the end clamp in checkRowGuard makes the closed-range case go stale.
func TestCheckRowGuardWaitsOnlyUntilAClosedRangesEnd(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-30 * time.Minute)} // CDC 30 min behind
	c := newToleranceTestClient(t, wm, 3*time.Second)
	ctx := context.Background()

	closedEnd := snap.Add(-time.Hour)
	if err := c.checkRowGuard(ctx, "site", closedEnd.Add(-24*time.Hour), closedEnd, snap, 120*time.Millisecond); err != nil {
		t.Fatalf("range ending 1h ago, watermark 30m behind: got %v, want caught up", err)
	}
	if err := c.checkRowGuard(ctx, "site", snap.Add(-24*time.Hour), snap.Add(time.Hour), snap, 120*time.Millisecond); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("range reaching now, watermark 30m behind: got %v, want ErrWatermarkStale", err)
	}

	// And a closed range is still held back by a CDC that is behind its END (hours of lag).
	wm.set(closedEnd.Add(-2 * time.Hour))
	c2 := newToleranceTestClient(t, wm, 3*time.Second)
	if err := c2.checkRowGuard(ctx, "site", closedEnd.Add(-24*time.Hour), closedEnd, snap, 120*time.Millisecond); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("watermark 2h before the closed range's end: got %v, want ErrWatermarkStale", err)
	}
}

// WaitForWatermarkExact ignores the tolerance (PULSE-333): the page_daily writer's conviction
// self-heal trusts that its read holds every commit before its read start, so a watermark one
// second behind with a 3 s tolerance is NOT caught up for it, while the ordinary wait accepts it.
// MUTATION CHECK: routing WaitForWatermarkExact through the tolerance makes this pass the read.
func TestWatermarkExactIgnoresTheTolerance(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-time.Second)}
	c := newToleranceTestClient(t, wm, 3*time.Second)
	if err := c.WaitForWatermarkExact(context.Background(), snap, 150*time.Millisecond); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("exact wait, watermark 1s behind: got %v, want ErrWatermarkStale", err)
	}
	wm2 := &fakeWatermark{value: snap}
	c2 := newToleranceTestClient(t, wm2, 3*time.Second)
	if err := c2.WaitForWatermarkExact(context.Background(), snap, 150*time.Millisecond); err != nil {
		t.Fatalf("exact wait, watermark AT the snapshot: got %v, want caught up", err)
	}
}
