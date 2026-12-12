package api

import (
	"testing"
	"time"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 gate fixer, step 1 — chDashboardRangeEligible.
// ══════════════════════════════════════════════════════════════════════════
//
// The gate is the range cap alone since the dashboard rollups were retired (PUL-17 Phase 2): its
// "raw rows only" half kept the engine away from a day the Postgres per-card path answered from an
// HLL rollup, and every Postgres per-card answer is raw now. So a closed day is eligible whether or
// not it was ever "confirmed", filtered or not, and only the length decides.
//
// MUTATION CHECK: invert the comparison (`<=`) → today is refused and seven days admitted.
func TestDashboardRangeEligibilityGate(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	end := func(day time.Time) time.Time { return day.AddDate(0, 0, 1).Add(-time.Microsecond) }

	SetDashboardCHGateConfig(25*time.Hour, 0, 0)
	t.Cleanup(func() { SetDashboardCHGateConfig(25*time.Hour, 0, 0) })

	cases := []struct {
		name       string
		start, end time.Time
		want       bool
	}{
		{"today", today, end(today), true},
		{"a closed day (no rollup decides any more)", today.AddDate(0, 0, -1), end(today.AddDate(0, 0, -1)), true},
		{"rolling 24h", now.Add(-24 * time.Hour), now, true},
		{"seven days", today.AddDate(0, 0, -6), end(today), false},
	}
	for _, tc := range cases {
		if got := chDashboardRangeEligible(tc.start, tc.end); got != tc.want {
			t.Errorf("%s: eligible = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A non-positive cap disables the check.
	SetDashboardCHGateConfig(0, 0, 0)
	if !chDashboardRangeEligible(today.AddDate(0, 0, -6), end(today)) {
		t.Error("MaxRange 0: seven days refused, want the range check disabled")
	}
}
