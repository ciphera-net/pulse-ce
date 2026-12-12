package api

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-291 part A — acquireDashboardCHLiveSlotForShadow (pulse-backend#1005).
// ══════════════════════════════════════════════════════════════════════════

// TestAcquireDashboardCHLiveSlotForShadow_OneFreeSlot_Declines is the issue's own first scenario:
// with the live gate at 1 free slot of 2 (one already taken by an ordinary live caller), a shadow
// attempt must NOT take the remaining slot — it must decline immediately with
// analytics.ErrShadowLiveBusy, never queue, and never leak the slot it never actually kept.
func TestAcquireDashboardCHLiveSlotForShadow_OneFreeSlot_Declines(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 2, 20*time.Millisecond)

	// One ordinary live caller takes a slot, leaving exactly 1 of 2 free.
	releaseLive, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("priming live acquire: %v", err)
	}
	defer releaseLive()

	start := time.Now()
	release, err := acquireDashboardCHLiveSlotForShadow(context.Background())
	if release != nil {
		t.Fatal("shadow acquire with only 1 free slot returned a non-nil release — it must decline, never keep the only remaining slot")
	}
	if !errors.Is(err, analytics.ErrShadowLiveBusy) {
		t.Fatalf("err = %v, want analytics.ErrShadowLiveBusy", err)
	}
	// Non-blocking: must return near-instantly, never waiting out any queue-wait-shaped budget.
	if elapsed := time.Since(start); elapsed > 15*time.Millisecond {
		t.Errorf("shadow acquire took %s, want near-instant (it must never block/queue)", elapsed)
	}

	// No leak: releasing the live slot and taking BOTH as live again must succeed immediately.
	releaseLive()
	r1, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("live acquire after shadow decline: %v", err)
	}
	r2, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("second live acquire after shadow decline: %v", err)
	}
	r1()
	r2()
}

// TestAcquireDashboardCHLiveSlotForShadow_TwoFreeSlots_Runs is the issue's own second scenario:
// with both slots free, a shadow attempt takes one and keeps it, leaving exactly one slot free
// for live traffic.
func TestAcquireDashboardCHLiveSlotForShadow_TwoFreeSlots_Runs(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 2, 20*time.Millisecond)

	release, err := acquireDashboardCHLiveSlotForShadow(context.Background())
	if err != nil {
		t.Fatalf("shadow acquire with 2 free slots: %v", err)
	}
	if release == nil {
		t.Fatal("shadow acquire succeeded but returned a nil release")
	}
	defer release()

	sem := dashboardCHGateConfigSnapshot().liveSem
	if got := len(sem); got != 1 {
		t.Fatalf("live gate occupancy = %d, want exactly 1 (the shadow attempt's own slot, leaving 1 free)", got)
	}

	release()
	if got := len(sem); got != 0 {
		t.Fatalf("live gate occupancy after release = %d, want 0", got)
	}
}

// TestAcquireDashboardCHLiveSlotForShadow_NeverDelaysALiveCaller is the issue's own third
// scenario: a live acquire landing right after a shadow attempt has taken its (headroom-leaving)
// slot must get the remaining slot immediately — the shadow attempt's own presence must add ZERO
// wait for it. Deterministic: both acquires run sequentially on the test goroutine, no sleep, no
// real concurrency race to depend on.
func TestAcquireDashboardCHLiveSlotForShadow_NeverDelaysALiveCaller(t *testing.T) {
	defer cergResetLiveGate()
	// QueueWait generous (1s): if the live caller below ends up waiting anywhere NEAR this, the
	// shadow attempt delayed it — the assertion is on ELAPSED time, not on whether it eventually
	// succeeds.
	SetDashboardCHGateConfig(time.Hour, 2, time.Second)

	releaseShadow, err := acquireDashboardCHLiveSlotForShadow(context.Background())
	if err != nil {
		t.Fatalf("shadow acquire: %v", err)
	}
	defer releaseShadow()

	start := time.Now()
	releaseLive, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("live acquire right after a shadow attempt took a slot: %v", err)
	}
	defer releaseLive()
	if elapsed := time.Since(start); elapsed > 15*time.Millisecond {
		t.Errorf("live acquire took %s after a shadow attempt held a slot, want near-instant — the shadow attempt must never add wait for live traffic", elapsed)
	}
}

// TestAcquireDashboardCHLiveSlotForShadow_ReleaseIsIdempotent mirrors
// TestAcquireDashboardCHLiveSlotReleaseIsIdempotent for the shadow admission path.
func TestAcquireDashboardCHLiveSlotForShadow_ReleaseIsIdempotent(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 2, time.Second)

	release, err := acquireDashboardCHLiveSlotForShadow(context.Background())
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
	release() // must not double-free the channel slot

	release2, err := acquireDashboardCHLiveSlotForShadow(context.Background())
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	release2()
}

// TestAcquireDashboardCHLiveSlotForShadow_DisabledNeverBlocks mirrors
// TestAcquireDashboardCHLiveSlotDisabledNeverBlocks: the gate off (liveConcurrency <= 0) must
// make every shadow attempt an immediate no-op, exactly like the live path.
func TestAcquireDashboardCHLiveSlotForShadow_DisabledNeverBlocks(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 0, time.Second)

	for i := 0; i < 5; i++ {
		release, err := acquireDashboardCHLiveSlotForShadow(context.Background())
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		release()
	}
}

// TestAcquireDashboardCHLiveSlotForShadow_ConcurrentShadowAttemptsNeverBothAdmit is
// chLiveShadowAdmitMu's own regression pin: starting from 2 FREE slots, exactly one shadow
// policy admission is possible (admitting both would leave the gate with zero free, which the
// policy forbids) — two concurrent shadow attempts must never both succeed. Deterministic:
// both goroutines are released from a barrier at the same instant and the test waits for both to
// finish before counting, so the outcome does not depend on which one the scheduler happens to
// run first, only on how many succeed.
func TestAcquireDashboardCHLiveSlotForShadow_ConcurrentShadowAttemptsNeverBothAdmit(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 2, 20*time.Millisecond)

	var ready, start sync.WaitGroup
	ready.Add(2)
	start.Add(1)

	var successes int32Counter
	var wg sync.WaitGroup
	run := func() {
		defer wg.Done()
		ready.Done()
		start.Wait()
		release, err := acquireDashboardCHLiveSlotForShadow(context.Background())
		if err == nil && release != nil {
			successes.add(1)
			defer release()
			// Hold the slot briefly so the other goroutine's own verify step (if it runs
			// concurrently under the mutex it must still wait for) observes this one's effect.
			time.Sleep(10 * time.Millisecond)
		}
	}

	wg.Add(2)
	go run()
	go run()
	ready.Wait()
	start.Done()
	wg.Wait()

	if got := successes.get(); got != 1 {
		t.Fatalf("successful shadow admissions = %d, want exactly 1 (starting from 2 free slots, admitting both would leave zero free for live traffic)", got)
	}
	sem := dashboardCHGateConfigSnapshot().liveSem
	if got := len(sem); got != 0 {
		t.Fatalf("live gate occupancy after both goroutines finished = %d, want 0 (no leaked slot)", got)
	}
}

// TestGatedBuildDispatchesShadowAndLiveToDifferentAdmissionPolicies reproduces
// sharedBuildOrDirect's own gatedBuild dispatch (dashboard_engine.go): analytics.IsShadowRead(bctx)
// selects acquireDashboardCHLiveSlotForShadow, every other ctx selects the ordinary
// acquireDashboardCHLiveSlot — the EXACT shortcut TestSharedBuildGateWrapsOnlyTheBuildClosure
// already takes (that test's own doc comment) for testing this composition with a fake build
// function rather than a live *chdash.Client.
func TestGatedBuildDispatchesShadowAndLiveToDifferentAdmissionPolicies(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 2, 20*time.Millisecond)

	gatedBuild := func(bctx context.Context) (string, error) {
		if analytics.IsShadowRead(bctx) {
			release, err := acquireDashboardCHLiveSlotForShadow(bctx)
			if err != nil {
				return "", err
			}
			defer release()
			return "built", nil
		}
		release, err := acquireDashboardCHLiveSlot(bctx)
		if err != nil {
			return "", err
		}
		defer release()
		return "built", nil
	}

	// Fill the gate to exactly 1 free slot with an ordinary live caller.
	releaseLive, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("priming live acquire: %v", err)
	}
	defer releaseLive()

	shadowCtx := analytics.MarkShadowRead(context.Background())
	if _, err := gatedBuild(shadowCtx); !errors.Is(err, analytics.ErrShadowLiveBusy) {
		t.Fatalf("shadow-marked ctx at 1 free slot: err = %v, want analytics.ErrShadowLiveBusy", err)
	}

	if out, err := gatedBuild(context.Background()); err != nil || out != "built" {
		t.Fatalf("unmarked (live) ctx at 1 free slot: got (%q, %v), want (\"built\", nil) — a live caller must still take the ordinary gate, unaffected by this dispatch", out, err)
	}
}

// ══════════════════════════════════════════════════════════════════════════
// PULSE-291 part B — publishShadowSkewMeta's own ctx-tag gating.
// ══════════════════════════════════════════════════════════════════════════

// TestPublishShadowSkewMetaIsNoOpWithoutShadowTag proves a ctx never tagged by
// analytics.WithShadowSkewMeta (every live "on" build, the dashboard's own warmer, any direct
// sharedBuildOrDirect caller in a test) never touches cc at all — a nil *chdash.Client here would
// panic if publishShadowSkewMeta tried to build its counter closure unconditionally.
func TestPublishShadowSkewMetaIsNoOpWithoutShadowTag(t *testing.T) {
	now := time.Now()
	publishShadowSkewMeta(context.Background(), nil, "site-id", now.Add(-time.Hour), now, nil, now)
	// No panic, no assertion beyond that: there is nowhere for this call to have left a trace.
}

// TestPublishShadowSkewMetaFillsSnapshotAndCounterWhenTagged is PULSE-291's own regression pin
// for calling this UNCONDITIONALLY after sharedBuildOrDirect's build/GetOrBuild branch (not only
// inside gatedBuild's closure) — a cache hit or a singleflight follower never runs the closure at
// all, so this must still fill the meta from the SERVED build's own sb.SnapshotAt. cc is nil: this
// test only proves the snapshot lands and a counter closure is installed, never invoking it (which
// would need a real connection — chdash_late_row_count_filtered_test.go, internal/database, is
// the real-ClickHouse proof that the installed closure itself is correct).
func TestPublishShadowSkewMetaFillsSnapshotAndCounterWhenTagged(t *testing.T) {
	ctx, meta := analytics.WithShadowSkewMeta(context.Background())
	now := time.Now()
	servedAt := now.Add(-90 * time.Second) // a cache hit's OWN build instant, not "now"

	publishShadowSkewMeta(ctx, nil, "site-id", now.Add(-time.Hour), now, nil, servedAt)

	gotAt, counter := meta.CHSkew()
	if !gotAt.Equal(servedAt) {
		t.Errorf("CHSkew snapshot = %v, want %v (the served build's own instant)", gotAt, servedAt)
	}
	if counter == nil {
		t.Fatal("CHSkew counter is nil, want a non-nil late-row counter closure")
	}
}

// int32Counter is a tiny mutex-guarded counter — avoids importing sync/atomic for one int in a
// test file that otherwise needs only sync.
type int32Counter struct {
	mu sync.Mutex
	n  int
}

func (c *int32Counter) add(d int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += d
}

func (c *int32Counter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}
