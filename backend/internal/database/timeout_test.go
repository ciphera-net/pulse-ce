package database

import (
	"context"
	"testing"
	"time"
)

// TestWithTimeoutUnflaggedBehavesAsBefore pins that an ordinary request-path context
// (never WithRelaxedDeadline) gets exactly the deadline it asked for — PULSE-201's
// relaxed-deadline addition must not change withTimeout's behaviour for a caller that
// never opts in.
//
// MUTATION CHECK: remove the `relaxed, ok := relaxedDeadline(ctx); ok && relaxed > d`
// guard so `d` is unconditionally raised to some floor — this test's deadline would
// land far from the requested 2s and fail.
func TestWithTimeoutUnflaggedBehavesAsBefore(t *testing.T) {
	withoutDeadlineFloor(t)
	got, cancel := withTimeout(context.Background(), 2*time.Second)
	defer cancel()

	dl, ok := got.Deadline()
	if !ok {
		t.Fatal("withTimeout did not set a deadline")
	}
	remaining := time.Until(dl)
	if remaining < 1800*time.Millisecond || remaining > 2200*time.Millisecond {
		t.Errorf("deadline %v from now, want ~2s (unflagged context must be unaffected)", remaining)
	}
}

// TestWithTimeoutRelaxedRaisesDeadlineAboveD pins the warmer's whole reason for
// existing: a query whose own constant (e.g. MediumQueryTimeout=8s) is shorter than
// the relaxed floor gets the LONGER of the two when the context carries the flag.
//
// MUTATION CHECK: change the guard's comparison from `relaxed > d` to `relaxed < d`
// (or drop it) — the deadline would land near 8s instead of near 25s and this fails.
func TestWithTimeoutRelaxedRaisesDeadlineAboveD(t *testing.T) {
	withoutDeadlineFloor(t)
	ctx := WithRelaxedDeadline(context.Background(), 25*time.Second)
	got, cancel := withTimeout(ctx, 8*time.Second)
	defer cancel()

	dl, ok := got.Deadline()
	if !ok {
		t.Fatal("withTimeout did not set a deadline")
	}
	remaining := time.Until(dl)
	if remaining < 24*time.Second {
		t.Errorf("deadline %v from now, want ~25s — the relaxed floor was not applied", remaining)
	}
}

// TestWithTimeoutRelaxedNeverLowersALargerD pins max(d, relaxed), not "replace d with
// relaxed": a query whose own constant is already longer than the relaxed floor keeps
// its own, longer, duration.
//
// MUTATION CHECK: change `max(d, relaxed)` to always use `relaxed` when the flag is
// present — the deadline would land near 5s instead of near 12s and this fails.
func TestWithTimeoutRelaxedNeverLowersALargerD(t *testing.T) {
	withoutDeadlineFloor(t)
	ctx := WithRelaxedDeadline(context.Background(), 5*time.Second)
	got, cancel := withTimeout(ctx, 12*time.Second)
	defer cancel()

	dl, ok := got.Deadline()
	if !ok {
		t.Fatal("withTimeout did not set a deadline")
	}
	remaining := time.Until(dl)
	if remaining < 11*time.Second {
		t.Errorf("deadline %v from now, want ~12s — a smaller relaxed floor lowered a larger d", remaining)
	}
}

// TestWithTimeoutParentDeadlineShorterStillWins pins that "a parent deadline shorter
// than d is returned unchanged" survives the relaxed-deadline addition, in BOTH the
// unflagged and the flagged case — the warmer's own 40s-per-key context must still be
// able to cut a build short even though its queries ask to be relaxed to 25s.
//
// MUTATION CHECK: drop the `time.Until(deadline) < d` short-circuit entirely (always
// wrap with context.WithTimeout) — both branches below would return a NEW context
// instead of the same ctx value, and the identity checks fail.
func TestWithTimeoutParentDeadlineShorterStillWins(t *testing.T) {
	withoutDeadlineFloor(t)
	parent, pcancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer pcancel()

	t.Run("unflagged", func(t *testing.T) {
		got, cancel := withTimeout(parent, 10*time.Second)
		defer cancel()
		if got != parent {
			t.Errorf("a shorter parent deadline should be returned unchanged, got a different context")
		}
	})

	t.Run("flagged, relaxed still longer than the parent's remaining budget", func(t *testing.T) {
		relaxedCtx := WithRelaxedDeadline(parent, 25*time.Second)
		got, cancel := withTimeout(relaxedCtx, 2*time.Second)
		defer cancel()
		if got != relaxedCtx {
			t.Errorf("a shorter parent deadline should win even over max(d, relaxed), got a different context")
		}
	})
}

// TestWithRelaxedDeadlineWhileFollowsTheConditionPerCall pins the per-query re-check behind
// ReadReplicaMiddleware: the relaxed floor applies only while the condition holds at the moment a
// query takes its deadline, so a query that falls back to the primary mid-request (replica turned
// unhealthy) keeps the ordinary budget.
//
// MUTATION CHECK: make relaxedDeadline ignore spec.while and the "unhealthy" case gets 20 s.
func TestWithRelaxedDeadlineWhileFollowsTheConditionPerCall(t *testing.T) {
	withoutDeadlineFloor(t)
	healthy := true
	ctx := WithRelaxedDeadlineWhile(context.Background(), 20*time.Second, func() bool { return healthy })

	c1, cancel1 := withTimeout(ctx, MediumQueryTimeout)
	defer cancel1()
	d1, _ := c1.Deadline()
	if got := time.Until(d1); got < 19*time.Second {
		t.Fatalf("healthy: deadline in %v, want ~20s (relaxed)", got)
	}

	healthy = false
	c2, cancel2 := withTimeout(ctx, MediumQueryTimeout)
	defer cancel2()
	d2, _ := c2.Deadline()
	if got := time.Until(d2); got > MediumQueryTimeout+time.Second {
		t.Fatalf("unhealthy: deadline in %v, want ~%v (not relaxed)", got, MediumQueryTimeout)
	}
}

// withoutDeadlineFloor is dbtesting.WithoutDeadlineFloor for this package's internal tests, which
// cannot import dbtesting (dbtesting imports this package). Every test in this file pins an exact
// deadline, so each one runs with the process-wide test floor off whatever the process set, and puts
// it back when it ends.
func withoutDeadlineFloor(t *testing.T) {
	t.Helper()
	previous := SetDeadlineFloorForTests(0)
	t.Cleanup(func() { SetDeadlineFloorForTests(previous) })
}

// withDeadlineFloor installs floor for the rest of t and restores the previous one.
func withDeadlineFloor(t *testing.T, floor time.Duration) {
	t.Helper()
	previous := SetDeadlineFloorForTests(floor)
	t.Cleanup(func() { SetDeadlineFloorForTests(previous) })
}

// TestWithTimeoutFloorRaisesEveryShortDeadline pins what the floor exists for: under a test floor of
// 30 s, a query whose own constant is FastQueryTimeout (3 s) gets 30 s, with no flag on its context.
//
// MUTATION CHECK: drop the floor comparison from withTimeout and the deadline lands near 3 s.
func TestWithTimeoutFloorRaisesEveryShortDeadline(t *testing.T) {
	withDeadlineFloor(t, 30*time.Second)
	got, cancel := withTimeout(context.Background(), FastQueryTimeout)
	defer cancel()

	dl, ok := got.Deadline()
	if !ok {
		t.Fatal("withTimeout did not set a deadline")
	}
	if remaining := time.Until(dl); remaining < 29*time.Second || remaining > 31*time.Second {
		t.Errorf("deadline %v from now, want ~30s (the floor)", remaining)
	}
}

// TestWithTimeoutFloorOffLeavesEveryDeadlineAlone is the control, and the request-path guarantee:
// with the floor at zero (every binary, always) withTimeout returns exactly the requested duration,
// for a plain context and for a relaxed one alike.
//
// MUTATION CHECK: make the floor assignment unconditional (d = floor) and both cases land near 0.
func TestWithTimeoutFloorOffLeavesEveryDeadlineAlone(t *testing.T) {
	withDeadlineFloor(t, 0)
	if got := DeadlineFloorForTests(); got != 0 {
		t.Fatalf("DeadlineFloorForTests() = %v after setting 0", got)
	}

	plain, cancel := withTimeout(context.Background(), 2*time.Second)
	defer cancel()
	dl, ok := plain.Deadline()
	if !ok {
		t.Fatal("withTimeout did not set a deadline")
	}
	if remaining := time.Until(dl); remaining < 1800*time.Millisecond || remaining > 2200*time.Millisecond {
		t.Errorf("plain: deadline %v from now, want ~2s", remaining)
	}

	relaxed, cancel2 := withTimeout(WithRelaxedDeadline(context.Background(), 25*time.Second), 8*time.Second)
	defer cancel2()
	dl2, _ := relaxed.Deadline()
	if remaining := time.Until(dl2); remaining < 24*time.Second || remaining > 26*time.Second {
		t.Errorf("relaxed: deadline %v from now, want ~25s", remaining)
	}
}

// TestWithTimeoutFloorIsAMaximumNotAReplacement pins max(d, relaxed, floor): a floor never LOWERS a
// longer own constant or a longer relaxed deadline.
//
// MUTATION CHECK: assign d = floor whenever a floor is set and both cases land near 5 s.
func TestWithTimeoutFloorIsAMaximumNotAReplacement(t *testing.T) {
	withDeadlineFloor(t, 5*time.Second)

	own, cancel := withTimeout(context.Background(), BackgroundQueryTimeout)
	defer cancel()
	dl, _ := own.Deadline()
	if remaining := time.Until(dl); remaining < BackgroundQueryTimeout-time.Second {
		t.Errorf("own constant: deadline %v from now, want ~%v — the floor lowered a longer d", remaining, BackgroundQueryTimeout)
	}

	relaxed, cancel2 := withTimeout(WithRelaxedDeadline(context.Background(), 20*time.Second), FastQueryTimeout)
	defer cancel2()
	dl2, _ := relaxed.Deadline()
	if remaining := time.Until(dl2); remaining < 19*time.Second {
		t.Errorf("relaxed: deadline %v from now, want ~20s — the floor lowered a longer relaxed deadline", remaining)
	}
}

// TestWithTimeoutFloorKeepsAShorterParentDeadline pins that the floor raises only withTimeout's own
// duration: a caller's tighter deadline (the warmer's per-key budget, a test's own timeout) still
// wins, so a test that bounds a call with its own context keeps that bound.
//
// MUTATION CHECK: apply the floor after the parent-deadline short-circuit, as a fresh
// context.WithTimeout(ctx, floor), and the returned context is no longer the parent.
func TestWithTimeoutFloorKeepsAShorterParentDeadline(t *testing.T) {
	withDeadlineFloor(t, 30*time.Second)
	parent, pcancel := context.WithTimeout(context.Background(), time.Second)
	defer pcancel()

	got, cancel := withTimeout(parent, FastQueryTimeout)
	defer cancel()
	if got != parent {
		t.Error("a shorter parent deadline should be returned unchanged under the floor too")
	}
}

// TestSetDeadlineFloorForTestsReturnsThePreviousFloor pins the restore contract the opt-out helpers
// are built on, and that a negative floor means none.
func TestSetDeadlineFloorForTestsReturnsThePreviousFloor(t *testing.T) {
	withDeadlineFloor(t, 7*time.Second)
	if prev := SetDeadlineFloorForTests(9 * time.Second); prev != 7*time.Second {
		t.Errorf("previous = %v, want 7s", prev)
	}
	if prev := SetDeadlineFloorForTests(-time.Second); prev != 9*time.Second {
		t.Errorf("previous = %v, want 9s", prev)
	}
	if got := DeadlineFloorForTests(); got != 0 {
		t.Errorf("a negative floor installed %v, want 0 (no floor)", got)
	}
}
