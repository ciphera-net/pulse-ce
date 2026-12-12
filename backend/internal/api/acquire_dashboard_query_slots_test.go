package api

import (
	"context"
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════════════════════
// PULSE-224 review, minor: the Today single-pass path's realtime-visitor query used to run
// ungated, bypassing the two-tier semaphore every other dashboard query (runQuery's own) goes
// through. acquireDashboardQuerySlots is the extraction that lets both call sites share one
// acquire/release implementation instead of two copies that could drift.
// ══════════════════════════════════════════════════════════════════════════════════════════

func TestAcquireDashboardQuerySlotsTakesBothTiers(t *testing.T) {
	site := make(chan struct{}, 1)
	pool := make(chan struct{}, 1)
	ctx := context.Background()

	release, err := acquireDashboardQuerySlots(ctx, site, pool)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if len(site) != 1 || len(pool) != 1 {
		t.Fatalf("both tiers should show one slot taken while held: site=%d pool=%d", len(site), len(pool))
	}
	release()
	if len(site) != 0 || len(pool) != 0 {
		t.Fatalf("release must return both slots: site=%d pool=%d", len(site), len(pool))
	}
}

func TestAcquireDashboardQuerySlotsNilSiteSemSkipsThatTier(t *testing.T) {
	// A background or live build passes nil for siteSem (buildDashboardOnce's own selection) —
	// acquiring must not block forever on a nil channel.
	pool := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	release, err := acquireDashboardQuerySlots(ctx, nil, pool)
	if err != nil {
		t.Fatalf("nil siteSem must be skipped, not block: %v", err)
	}
	defer release()
	select {
	case pool <- struct{}{}:
		t.Fatal("pool should already be fully held")
	default:
	}
}

func TestAcquireDashboardQuerySlotsBlocksOnFullPoolUntilContextDone(t *testing.T) {
	pool := make(chan struct{}, 1)
	pool <- struct{}{} // fill it
	defer func() { <-pool }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := acquireDashboardQuerySlots(ctx, nil, pool)
	if err == nil {
		t.Fatal("acquire on a full pool must fail once the context is done, not succeed")
	}
}

// TestAcquireDashboardQuerySlotsSiteSemFullReleasesNothing proves a failure on the SECOND tier
// (pool) releases the FIRST tier (site) it already took — a partial acquire must never leak a
// slot. Mutation check (verified by hand): removing the `release()` call before the second
// `return nil, ctx.Err()` in acquireDashboardQuerySlots makes this test fail, because `site`
// would still show its slot taken after the function returns an error.
func TestAcquireDashboardQuerySlotsPartialFailureReleasesWhatItTook(t *testing.T) {
	site := make(chan struct{}, 1)
	pool := make(chan struct{}, 1)
	pool <- struct{}{} // fill the SECOND tier so acquisition fails there
	defer func() { <-pool }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := acquireDashboardQuerySlots(ctx, site, pool)
	if err == nil {
		t.Fatal("expected an error: the pool tier is full")
	}
	if len(site) != 0 {
		t.Fatalf("a failed second-tier acquire must release the first tier it already took, got site len=%d", len(site))
	}
}
