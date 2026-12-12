package daystatebuilder_test

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// The builder must rebuild the open day well before the read path stops serving it, or every
// cycle has a window in which the read path finds today stale (measured 05-10-2026: both at 60 s
// left viewed sites' open day stale for the length of a builder pass, every minute).
func TestOpenDayDebounceLeadsTheReadPathServeBound(t *testing.T) {
	if 2*daystatebuilder.OpenDayDebounce > chdash.DaystateOpenFreshnessBound {
		t.Fatalf("OpenDayDebounce %v must be at most half of chdash.DaystateOpenFreshnessBound %v",
			daystatebuilder.OpenDayDebounce, chdash.DaystateOpenFreshnessBound)
	}
}

// The same rule for a settling day that stays dirty: the builder must rebuild it with at least a
// minute to spare before the read path's closed-day bound runs out (measured 06-10-2026: both at
// 5 minutes left the largest site's just-closed day stale for ~15-20 s of every rebuild cycle,
// PULSE-338).
func TestSettlingDebounceLeadsTheReadPathServeBound(t *testing.T) {
	if daystatebuilder.SettlingDebounce+time.Minute > chdash.DaystateClosedFreshnessBound {
		t.Fatalf("SettlingDebounce %v must lead chdash.DaystateClosedFreshnessBound %v by at least a minute",
			daystatebuilder.SettlingDebounce, chdash.DaystateClosedFreshnessBound)
	}
}
