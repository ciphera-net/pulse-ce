package database

import (
	"context"
	"testing"
	"time"
)

// TestReadSnapshotAtCarriesTheRequestInstant: a context carrying a snapshot answers that instant,
// and so does everything derived from it (the arms wrap the request context in their own
// timeouts before they read it).
func TestReadSnapshotAtCarriesTheRequestInstant(t *testing.T) {
	snap := time.Date(2026, 10, 5, 21, 0, 0, 0, time.UTC)
	ctx := WithReadSnapshot(context.Background(), snap)
	if got := ReadSnapshotAt(ctx); !got.Equal(snap) {
		t.Fatalf("ReadSnapshotAt = %v, want the stamped %v", got, snap)
	}
	derived, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if got := ReadSnapshotAt(derived); !got.Equal(snap) {
		t.Fatalf("ReadSnapshotAt(derived) = %v, want the stamped %v", got, snap)
	}
}

// TestReadSnapshotAtFallsBackToNow: background work carries no snapshot and keeps the per-call
// time.Now() it always had — never the zero time, which would make every watermark wait succeed.
func TestReadSnapshotAtFallsBackToNow(t *testing.T) {
	before := time.Now()
	got := ReadSnapshotAt(context.Background())
	after := time.Now()
	if got.Before(before) || got.After(after) {
		t.Fatalf("ReadSnapshotAt(no snapshot) = %v, want a time.Now() in [%v, %v]", got, before, after)
	}
	//nolint:staticcheck // SA1012: a nil context must not panic either.
	if ReadSnapshotAt(nil).IsZero() {
		t.Fatal("ReadSnapshotAt(nil) returned the zero time")
	}
}

// TestWithReadSnapshotIgnoresTheZeroTime: installing a zero snapshot is a no-op, so a caller can
// never pin "the distant past" as the instant every wait has already passed.
func TestWithReadSnapshotIgnoresTheZeroTime(t *testing.T) {
	ctx := WithReadSnapshot(context.Background(), time.Time{})
	if got := ReadSnapshotAt(ctx); got.IsZero() || time.Since(got) > time.Second {
		t.Fatalf("ReadSnapshotAt after a zero WithReadSnapshot = %v, want ~now", got)
	}
}

// TestReadSnapshotAtReadsTheGinKey: a *gin.Context resolves string keys from its Keys map and,
// without ContextWithFallback, never reaches the request context for a typed key. A context that
// answers only the string key (as a *gin.Context does after the middleware's c.Set) must still
// yield the snapshot. Mutation: drop the string-key branch from ReadSnapshotAt and this fails.
func TestReadSnapshotAtReadsTheGinKey(t *testing.T) {
	snap := time.Date(2026, 10, 5, 21, 0, 0, 0, time.UTC)
	ctx := stringKeyOnlyContext{Context: context.Background(), key: ReadSnapshotGinKey, val: snap}
	if got := ReadSnapshotAt(ctx); !got.Equal(snap) {
		t.Fatalf("ReadSnapshotAt(string-key-only ctx) = %v, want %v", got, snap)
	}
}

// stringKeyOnlyContext answers one string key, like a *gin.Context's Keys lookup, and nothing else.
type stringKeyOnlyContext struct {
	context.Context
	key string
	val any
}

func (c stringKeyOnlyContext) Value(k any) any {
	if s, ok := k.(string); ok && s == c.key {
		return c.val
	}
	return c.Context.Value(k)
}
