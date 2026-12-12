//go:build !community

package jobs

import (
	"strings"
	"testing"
)

// 🔴 THE ONE THAT MATTERS MOST. The dedup key IS the exactly-once guarantee:
// pulse-backend runs two replicas and a message can be asked for more than once
// (a journey asking twice), so what stops the second send is Iris's UNIQUE INDEX
// on (product, dedup_key).
//
// That only holds while the key is stable. A key carrying the date, the day
// count, or anything else time-varying would mint a fresh one on every ask and
// produce a nudge per ask — the precise failure the key exists to prevent, and
// one that would be discovered by a customer rather than by a test.
func TestLifecycleDedupKeyIsStableOverTime(t *testing.T) {
	const org = "6cade315-b901-4e3e-a7e4-71ffc610ebb2"
	first := lifecycleDedupKey(org)
	if got := lifecycleDedupKey(org); got != first {
		t.Fatalf("dedup key is not stable: %q then %q", first, got)
	}
	if want := "lifecycle_no_site:" + org + ":s1"; first != want {
		t.Errorf("dedup key = %q, want %q", first, want)
	}
	// Nothing that varies with time may appear in it. A year is the cheapest
	// canary: any date-derived component contains one.
	for _, y := range []string{"2026", "2027"} {
		if strings.Contains(first, y) {
			t.Errorf("dedup key contains what looks like a date (%q): %q", y, first)
		}
	}
}

func TestLifecycleDedupKeyIsPerOrganisation(t *testing.T) {
	if lifecycleDedupKey("org-a") == lifecycleDedupKey("org-b") {
		t.Error("two workspaces share a dedup key — one of them would never be told")
	}
}

// ── step 2 (20-09-2026, design §8 step 4) ───────────────────────────────────

// 🔴 THE ONE THAT PREVENTS SENDING TWICE IN ONE PASS. Step 1 covers joined_at in
// [now-After-Window, now-After). Step 2 covers the same shape further back. If
// Step2AfterDays <= AfterDays+WindowDays the two ranges INTERSECT, and a
// workspace inside the intersection is due both messages on the same pass —
// two emails about the same fact, minutes apart. The dedup keys differ by
// step, so nothing downstream would refuse them.
//
// There is no arrangement of these numbers where overlapping is what somebody
// meant, so step2Enabled declines step 2 rather than trying to reconcile it.
func TestLifecycleStepTwoRefusesToOverlapStepOne(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		after, window, step2 int
		want                 bool
	}{
		{"disabled by default", 3, 4, 0, false},
		{"exactly on the boundary is still an overlap", 3, 4, 7, false},
		{"inside step 1's window", 3, 4, 5, false},
		{"before step 1 entirely", 3, 4, 2, false},
		{"clear of step 1 by one day", 3, 4, 8, true},
		{"the shipped pairing: day 3 then day 10", 3, 4, 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := LifecycleNudgeConfig{AfterDays: tc.after, WindowDays: tc.window, Step2AfterDays: tc.step2}
			if got := c.step2Enabled(); got != tc.want {
				t.Errorf("step2Enabled() = %v, want %v (after=%d window=%d step2=%d)",
					got, tc.want, tc.after, tc.window, tc.step2)
			}
		})
	}
}

// The dedup key is what makes a second message possible at all: same workspace,
// different key. If the step did not reach the key, step 2 would be refused as
// a duplicate of step 1 and nobody would ever receive it.
func TestLifecycleDedupKeyDistinguishesSteps(t *testing.T) {
	const org = "6cade315-b901-4e3e-a7e4-71ffc610ebb2"
	k1, k2 := lifecycleDedupKeyFor(org, 1), lifecycleDedupKeyFor(org, 2)
	if k1 == k2 {
		t.Fatalf("both steps share the dedup key %q — step 2 would be refused as a duplicate", k1)
	}
	// The step-1 spelling is PERMANENT: changing it re-sends step 1 to everybody
	// who already had it.
	if want := "lifecycle_no_site:" + org + ":s1"; k1 != want {
		t.Errorf("step 1 key = %q, want %q — changing this re-sends to everyone", k1, want)
	}
	if want := "lifecycle_no_site:" + org + ":s2"; k2 != want {
		t.Errorf("step 2 key = %q, want %q", k2, want)
	}
	// And the legacy helper must still spell step 1 exactly as it always did.
	if lifecycleDedupKey(org) != k1 {
		t.Errorf("lifecycleDedupKey drifted from step 1: %q vs %q", lifecycleDedupKey(org), k1)
	}
}
