package chdeadline

import (
	"context"
	"testing"
	"time"
)

// driverSetting is clickhouse-go's own derivation (context.go, queryOptions): the value the server
// checks against the profile's constraint.
func driverSetting(ctx context.Context) (int, bool) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, false
	}
	if sec := time.Until(deadline).Seconds(); sec > 1 {
		return int(sec + 5), true
	}
	return 0, false
}

// TestWithinKeepsTheDriverSettingUnderTheCeiling: a long deadline is shortened so the driver's
// max_execution_time is at most the ceiling; a deadline already inside it, and no deadline at all,
// pass through untouched (never extended, never invented).
func TestWithinKeepsTheDriverSettingUnderTheCeiling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration // 0 = no deadline
		want    string        // "clamped", "unchanged", "none"
	}{
		{"five-minute worker deadline", 5 * time.Minute, "clamped"},
		{"just over the window", WriterCeiling - DriverBuffer + time.Second, "clamped"},
		{"inside the window", time.Minute, "unchanged"},
		{"no deadline", 0, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				parent, cancel = context.WithTimeout(parent, tc.timeout)
				defer cancel()
			}
			ctx, cancel := Within(parent, WriterCeiling)
			defer cancel()
			got, ok := driverSetting(ctx)
			switch tc.want {
			case "none":
				if ok || ctx != parent {
					t.Fatalf("no deadline must stay no deadline; driver would send %d", got)
				}
			case "unchanged":
				if ctx != parent {
					t.Fatal("a deadline inside the window was replaced")
				}
				if got > int(WriterCeiling/time.Second) {
					t.Fatalf("driver would send %d", got)
				}
			case "clamped":
				if got > int(WriterCeiling/time.Second) {
					t.Fatalf("driver would send max_execution_time=%d, over the %v ceiling", got, WriterCeiling)
				}
				pd, _ := parent.Deadline()
				cd, _ := ctx.Deadline()
				if cd.After(pd) {
					t.Fatal("the clamp extended the deadline")
				}
			}
		})
	}
}
