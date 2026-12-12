package main

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestFunnelRollupBootErrorAllowsOnlyOnWithTheWriterAndOffWithout pins the boot rule: with the
// funnel_daily writer installed only "on" boots (the Postgres funnel_daily is retired, so any other
// mode is an outage of the saved-funnel views); without it only "off" boots (nothing would write
// pulse.funnel_daily).
//
// MUTATION CHECKS: drop either case of funnelRollupBootError → the matching row boots.
func TestFunnelRollupBootErrorAllowsOnlyOnWithTheWriterAndOffWithout(t *testing.T) {
	for _, tc := range []struct {
		mode   config.CHReadMode
		writer bool
		boots  bool
	}{
		{config.CHReadOn, true, true},
		{config.CHReadOff, true, false},
		{config.CHReadShadow, true, false},
		{config.CHReadOff, false, true},
		{config.CHReadOn, false, false},
		{config.CHReadShadow, false, false},
	} {
		if err := funnelRollupBootError(tc.mode, tc.writer); (err == nil) != tc.boots {
			t.Errorf("mode %q, writer installed %v: error %v, want boots=%v", tc.mode, tc.writer, err, tc.boots)
		}
	}
}
