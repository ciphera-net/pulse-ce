package api

import (
	"context"
	"errors"
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 gate fixer, step 2 — acquireDashboardCHLiveSlot.
// ══════════════════════════════════════════════════════════════════════════

func cergResetLiveGate() {
	SetDashboardCHGateConfig(25*time.Hour, 0, 0)
}

func TestAcquireDashboardCHLiveSlotFullFallsBackToBusy(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 1, 20*time.Millisecond)

	release1, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer release1()

	start := time.Now()
	release2, err := acquireDashboardCHLiveSlot(context.Background())
	if release2 != nil {
		t.Fatal("acquire while the gate is full returned a non-nil release — would leak a slot")
	}
	if !errors.Is(err, errDashboardCHBusy) {
		t.Fatalf("second acquire with the gate full: err = %v, want errDashboardCHBusy", err)
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Errorf("second acquire returned after %s, want it to have waited roughly the queue-wait budget (20ms)", elapsed)
	}
}

func TestAcquireDashboardCHLiveSlotCtxCancelWhileWaitingLeaksNoSlot(t *testing.T) {
	defer cergResetLiveGate()
	// QueueWait generous (1s) so the ctx cancellation below, not the queue-wait timer, is what
	// ends the wait.
	SetDashboardCHGateConfig(time.Hour, 1, time.Second)

	release1, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer release1()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already done before acquireDashboardCHLiveSlot's own wait even starts

	release2, err := acquireDashboardCHLiveSlot(ctx)
	if release2 != nil {
		t.Fatal("acquire on an already-cancelled ctx returned a non-nil release — would leak a slot")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled (never errDashboardCHBusy for a caller-cancelled ctx)", err)
	}

	// No leak: the one slot never left release1's hands throughout the failed acquire above.
	// Releasing it and acquiring fresh must succeed immediately — if the failed attempt had
	// somehow still sent to the semaphore, this would block forever.
	release1()
	done := make(chan struct{})
	go func() {
		release3, err := acquireDashboardCHLiveSlot(context.Background())
		if err != nil {
			t.Errorf("acquire after releasing: %v", err)
		} else {
			release3()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("acquire after release blocked — the failed, ctx-cancelled attempt leaked a slot")
	}
}

func TestAcquireDashboardCHLiveSlotReleasesOnPanic(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 1, time.Second)

	var acquireErr error
	func() {
		defer func() { _ = recover() }()
		release, err := acquireDashboardCHLiveSlot(context.Background())
		acquireErr = err
		if err == nil {
			defer release()
			panic("simulated failure mid-query")
		}
	}()
	if acquireErr != nil {
		t.Fatalf("acquire: %v", acquireErr)
	}

	// The slot must be free again — a second acquire must not block, proving the deferred
	// release ran while the panic unwound through it.
	done := make(chan struct{})
	go func() {
		release, err := acquireDashboardCHLiveSlot(context.Background())
		if err != nil {
			t.Errorf("acquire after a panic-released slot: %v", err)
		} else {
			release()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("acquire after a panic-released slot is still blocked — release did not run on the panic path")
	}
}

func TestAcquireDashboardCHLiveSlotReleaseIsIdempotent(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 1, time.Second)

	release, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	release() // must not double-free the channel slot (which would panic a later over-release)

	release2, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	release2()
}

func TestAcquireDashboardCHLiveSlotDisabledNeverBlocks(t *testing.T) {
	defer cergResetLiveGate()
	// liveConcurrency <= 0: the gate is off, exactly like before this change.
	SetDashboardCHGateConfig(time.Hour, 0, time.Second)

	for i := 0; i < 5; i++ {
		release, err := acquireDashboardCHLiveSlot(context.Background())
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		release()
	}
}
