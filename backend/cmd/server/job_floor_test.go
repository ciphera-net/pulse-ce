package main

import (
	"testing"
	"time"
)

// TestJobFloorRefusesAMissingOrUnparsableFloor pins the one boot rule every sending job shares,
// whatever its mode: a job with no NOT_BEFORE floor, or one that is not RFC3339, is not started at
// all. A job started without its floor announces every historical candidate on its first live pass.
//
// MUTATION CHECKS: return the parsed time whatever the parse error → the non-RFC3339 rows are
// accepted. (Dropping the empty check alone changes only the log line: time.Parse refuses "" too.)
func TestJobFloorRefusesAMissingOrUnparsableFloor(t *testing.T) {
	for _, value := range []string{
		"",
		"2026-10-29",
		"2026-10-29 12:00:00",
		"29-10-2026T12:00:00Z",
		"now",
	} {
		if got, ok := jobFloor("test job", "TEST_NOT_BEFORE", value); ok || !got.IsZero() {
			t.Errorf("jobFloor(%q) = %v, %v; want refused with a zero time", value, got, ok)
		}
	}

	want := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	for _, value := range []string{"2026-10-29T12:00:00Z", "2026-10-29T13:00:00+01:00"} {
		got, ok := jobFloor("test job", "TEST_NOT_BEFORE", value)
		if !ok || !got.Equal(want) {
			t.Errorf("jobFloor(%q) = %v, %v; want %v, true", value, got, ok, want)
		}
	}
}
