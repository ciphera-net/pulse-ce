package chwriter

import (
	"testing"
	"time"
)

func TestCivilDateIsTheDayInItsOwnLocation(t *testing.T) {
	tbilisi := time.FixedZone("+04", 4*3600)
	// 2026-10-01 00:00 +04:00 is 2026-09-30T20:00Z: the site's day is the 1st.
	if got := civilDate(time.Date(2026, 10, 1, 0, 0, 0, 0, tbilisi)); !got.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("civilDate = %v, want 2026-10-01 UTC midnight", got)
	}
}
