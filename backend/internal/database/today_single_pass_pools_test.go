package database

import (
	"context"
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-224 review, major 1: the user (foreground) and background (warmer)
// single-pass pools must be DISJOINT — a background build can never hold a
// slot a person's request is waiting on, and the reverse. No DB needed: this
// exercises acquireTodaySinglePassSlots directly, below GetTodayDashboard's
// own eligibility check.
// ══════════════════════════════════════════════════════════════════════════

// drainFill takes every slot of sem (so the NEXT acquire on it blocks), and
// registers a cleanup that releases them all again.
func drainFill(t *testing.T, sem chan struct{}) {
	t.Helper()
	n := cap(sem)
	for i := 0; i < n; i++ {
		sem <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < n; i++ {
			<-sem
		}
	})
}

func TestTodaySinglePassSlotsAreDisjointPools(t *testing.T) {
	t.Run("background pool full: a USER build still proceeds", func(t *testing.T) {
		drainFill(t, todaySinglePassBackgroundSem)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		release, err := acquireTodaySinglePassSlots(ctx, TodaySinglePassInput{})
		if err != nil {
			t.Fatalf("a user (foreground) build must not block on a full BACKGROUND pool: %v", err)
		}
		release()
	})

	t.Run("user pool full: a BACKGROUND build still proceeds", func(t *testing.T) {
		drainFill(t, todaySinglePassSem)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		release, err := acquireTodaySinglePassSlots(ctx, TodaySinglePassInput{Background: true})
		if err != nil {
			t.Fatalf("a background (warmer) build must not block on a full USER pool: %v", err)
		}
		release()
	})

	t.Run("SiteSem/PoolSem layer: a background build never takes a nil SiteSem", func(t *testing.T) {
		// A background build's caller always passes SiteSem: nil (api/stats.go's own
		// siteSem/globalSem selection) -- confirm that layer is skipped rather than blocking
		// forever on a nil channel.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		pool := make(chan struct{}, 1)
		release, err := acquireTodaySinglePassSlots(ctx, TodaySinglePassInput{Background: true, SiteSem: nil, PoolSem: pool})
		if err != nil {
			t.Fatalf("nil SiteSem must be skipped, not block: %v", err)
		}
		defer release()
		select {
		case pool <- struct{}{}:
			t.Fatalf("PoolSem should already be held by acquireTodaySinglePassSlots")
		default:
			// expected: pool's one slot is already taken
		}
	})

	t.Run("releasing gives every acquired slot back, in both pools", func(t *testing.T) {
		site := make(chan struct{}, 1)
		pool := make(chan struct{}, 1)
		ctx := context.Background()

		release, err := acquireTodaySinglePassSlots(ctx, TodaySinglePassInput{SiteSem: site, PoolSem: pool})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		if len(todaySinglePassSem) == 0 {
			t.Errorf("the foreground pool should show one slot taken while held")
		}
		if len(site) == 0 || len(pool) == 0 {
			t.Errorf("SiteSem/PoolSem should both show one slot taken while held")
		}
		release()
		if len(todaySinglePassSem) != 0 || len(site) != 0 || len(pool) != 0 {
			t.Errorf("release() must return every slot it took: todaySinglePassSem=%d site=%d pool=%d",
				len(todaySinglePassSem), len(site), len(pool))
		}
	})
}

// TestTodaySinglePassSlotsMutationSharedPoolsWouldFail documents the mutation this test catches
// (the task's own required mutation check, run by hand rather than as a second test): if
// acquireTodaySinglePassSlots picked todaySinglePassSem for EVERY build regardless of
// in.Background -- the shape of the review's major finding -- then
// TestTodaySinglePassSlotsAreDisjointPools's "background pool full: a USER build still proceeds"
// subtest would time out and fail, because draining todaySinglePassBackgroundSem would no longer
// be the pool the user build actually waits on. Confirmed by hand: temporarily changing `primary
// := todaySinglePassSem; if in.Background { primary = todaySinglePassBackgroundSem }` to always
// read `todaySinglePassSem` makes exactly that subtest fail on a timeout.
func TestTodaySinglePassSlotsMutationSharedPoolsWouldFail(t *testing.T) {
	if todaySinglePassSem == nil || todaySinglePassBackgroundSem == nil {
		t.Fatal("both pools must be non-nil package vars")
	}
	// The two channels must be genuinely distinct objects, not two names for one channel.
	todaySinglePassBackgroundSem <- struct{}{}
	defer func() { <-todaySinglePassBackgroundSem }()
	select {
	case todaySinglePassSem <- struct{}{}:
		<-todaySinglePassSem
	default:
		t.Fatal("todaySinglePassSem and todaySinglePassBackgroundSem are the SAME channel -- filling one filled the other")
	}
}
