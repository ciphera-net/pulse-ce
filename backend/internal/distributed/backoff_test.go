package distributed

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newSharedLocks returns two independently-constructed *Lock values pointed at the SAME
// miniredis instance and the SAME key prefix — the shape two pods' locks actually share
// (a Redis address and a prefix, never a Go reference to each other) — plus the miniredis handle
// itself, for a test that needs to age a TTL with FastForward rather than sleeping for real.
func newSharedLocks(t *testing.T) (a, b *Lock, mr *miniredis.Miniredis) {
	t.Helper()
	mr = miniredis.RunT(t)
	clientA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	clientB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = clientA.Close(); _ = clientB.Close() })

	la, err := NewLock(LockConfig{Client: clientA, KeyPrefix: "test:backoff"})
	if err != nil {
		t.Fatalf("NewLock a: %v", err)
	}
	lb, err := NewLock(LockConfig{Client: clientB, KeyPrefix: "test:backoff"})
	if err != nil {
		t.Fatalf("NewLock b: %v", err)
	}
	return la, lb, mr
}

// TestBackoffSetByOneInstanceIsSeenByAnother is the PULSE-235 round-3 pin for the core property
// the dashboard warmer's backoff relies on: two *Lock values constructed independently, sharing
// only the same Redis client address and prefix (exactly how two pods' *distributed.Lock
// instances relate — neither holds a reference to the other), must see the SAME backoff marker.
// SetBackoff on one and IsBackingOff on the other is the whole point of moving this out of an
// in-memory map.
//
// MUTATION CHECK: make backoffKey include a per-instance random component (e.g. an instance id)
// instead of a pure function of name — the second instance's IsBackingOff would report false
// right after the first instance's SetBackoff.
func TestBackoffSetByOneInstanceIsSeenByAnother(t *testing.T) {
	la, lb, _ := newSharedLocks(t)
	ctx := context.Background()

	if backingOff, err := lb.IsBackingOff(ctx, "site-x"); err != nil || backingOff {
		t.Fatalf("setup: IsBackingOff = (%v, %v), want (false, nil) before anything is set", backingOff, err)
	}

	if err := la.SetBackoff(ctx, "site-x", "timeout:40s", time.Minute); err != nil {
		t.Fatalf("SetBackoff: %v", err)
	}

	backingOff, err := lb.IsBackingOff(ctx, "site-x")
	if err != nil {
		t.Fatalf("IsBackingOff: %v", err)
	}
	if !backingOff {
		t.Fatal("the SECOND Lock instance did not see the backoff the FIRST set — backoff is not fleet-visible")
	}

	// A success on EITHER instance clears it for BOTH.
	if err := lb.ClearBackoff(ctx, "site-x"); err != nil {
		t.Fatalf("ClearBackoff: %v", err)
	}
	if backingOff, err := la.IsBackingOff(ctx, "site-x"); err != nil || backingOff {
		t.Fatalf("after ClearBackoff on the other instance: IsBackingOff = (%v, %v), want (false, nil)", backingOff, err)
	}
}

// TestBackoffExpiresOnItsOwnTTL pins that a backoff marker is retired by Redis's own TTL
// eviction, with nothing here needing to notice or sweep it.
func TestBackoffExpiresOnItsOwnTTL(t *testing.T) {
	la, lb, mr := newSharedLocks(t)
	ctx := context.Background()

	if err := la.SetBackoff(ctx, "site-y", "error", 50*time.Millisecond); err != nil {
		t.Fatalf("SetBackoff: %v", err)
	}
	mr.FastForward(150 * time.Millisecond)

	if backingOff, err := lb.IsBackingOff(ctx, "site-y"); err != nil || backingOff {
		t.Fatalf("IsBackingOff after the TTL elapsed = (%v, %v), want (false, nil)", backingOff, err)
	}
}

// TestBackoffKeyDoesNotCollideWithTheLockItself pins the key-naming reasoning in backoffKey's own
// comment: a name's backoff marker and its ordinary lock must be two DISTINCT Redis keys, so
// acquiring the lock never has any effect on, or is affected by, a concurrent backoff marker for
// the same name.
func TestBackoffKeyDoesNotCollideWithTheLockItself(t *testing.T) {
	la, _, _ := newSharedLocks(t)
	ctx := context.Background()

	owner, err := la.Acquire(ctx, "site-z", time.Minute)
	if err != nil || owner == "" {
		t.Fatalf("Acquire: owner=%q err=%v", owner, err)
	}

	if err := la.SetBackoff(ctx, "site-z", "error", time.Minute); err != nil {
		t.Fatalf("SetBackoff: %v", err)
	}

	locked, err := la.IsLocked(ctx, "site-z")
	if err != nil {
		t.Fatalf("IsLocked: %v", err)
	}
	if !locked {
		t.Fatal("setting a backoff marker made the unrelated lock key disappear")
	}

	if err := la.Release(ctx, "site-z", owner); err != nil {
		t.Fatalf("Release: %v", err)
	}

	backingOff, err := la.IsBackingOff(ctx, "site-z")
	if err != nil {
		t.Fatalf("IsBackingOff: %v", err)
	}
	if !backingOff {
		t.Fatal("releasing the unrelated lock cleared the backoff marker")
	}
}
