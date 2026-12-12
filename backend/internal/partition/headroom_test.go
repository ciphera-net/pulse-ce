package partition

import (
	"testing"
	"time"
)

func TestMonthsBetween(t *testing.T) {
	now := time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC)
	if got := monthsBetween(now, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)); got != 3 {
		t.Fatalf("got %d, want 3", got)
	}
	if monthsBetween(now, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)) != 0 {
		t.Fatal("same-month upper bound should be 0 headroom")
	}
	if monthsBetween(now, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)) != 0 {
		t.Fatal("past upper bound must clamp to 0, not negative")
	}
}
