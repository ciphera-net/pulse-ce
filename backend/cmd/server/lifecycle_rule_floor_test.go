//go:build !community

package main

import (
	"testing"
	"time"
)

// TestLifecycleRuleFloorRefusesAMissingOrUnparsableFloor: the same rule for the four lifecycle emails' floors,
// which no longer start a job but configure the message path. A refused floor leaves the type unconfigured,
// so Dittofeed's messages for it are skipped instead of judged with no floor.
//
// MUTATION CHECKS: return the parsed time whatever the parse error → the non-RFC3339 rows are accepted.
func TestLifecycleRuleFloorRefusesAMissingOrUnparsableFloor(t *testing.T) {
	for _, value := range []string{"", "2026-10-29", "2026-10-29 12:00:00", "29-10-2026T12:00:00Z", "now"} {
		if got, ok := lifecycleRuleFloor("lifecycle test", "TEST_NOT_BEFORE", value); ok || !got.IsZero() {
			t.Errorf("lifecycleRuleFloor(%q) = %v, %v; want refused with a zero time", value, got, ok)
		}
	}
	want := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	for _, value := range []string{"2026-10-29T12:00:00Z", "2026-10-29T13:00:00+01:00"} {
		got, ok := lifecycleRuleFloor("lifecycle test", "TEST_NOT_BEFORE", value)
		if !ok || !got.Equal(want) {
			t.Errorf("lifecycleRuleFloor(%q) = %v, %v; want %v, true", value, got, ok, want)
		}
	}
}
