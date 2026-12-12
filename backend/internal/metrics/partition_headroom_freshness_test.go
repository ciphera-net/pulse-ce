package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The alert PulsePartitionMaintenanceStale is `time() - this_gauge > threshold`, and ONE
// rule covers both failure modes only because a plain Gauge is registered eagerly and
// therefore exports 0 before anything stamps it:
//
//	never stamped      -> 0        -> time() - 0 is ~1.8e9, far over any threshold -> fires
//	stopped advancing  -> old time -> difference grows past the threshold           -> fires
//
// 🔴 Changing this to a GaugeVec would silently break the first case: a Vec exports nothing
// until a child is set, so `time() - absent` yields no sample and the comparison fires
// NOTHING — the mistake that made PulseRefundIntentGaugeStale unable to fire, in reverse.
// A Vec needs a companion absent() rule (BillingWorkerLastSuccess is a Vec and has exactly
// that pair). This test pins the property the single rule depends on.
func TestPartitionHeadroomLastSuccessStartsAtZero(t *testing.T) {
	if got := testutil.ToFloat64(PartitionHeadroomLastSuccess); got != 0 {
		t.Fatalf("PartitionHeadroomLastSuccess = %v before any stamp, want 0.\n"+
			"The staleness rule relies on an unstamped gauge reading 0 so that a manager "+
			"which has NEVER completed a pass is caught by the same `time() - gauge` "+
			"comparison as one that stopped. If this is now a GaugeVec, the rule needs a "+
			"companion absent() and this test should be replaced, not deleted.", got)
	}
}

// And once stamped it must carry a real unix time, not a duration or a count — the rule
// subtracts it from time().
func TestPartitionHeadroomLastSuccessStampsAUnixTimestamp(t *testing.T) {
	PartitionHeadroomLastSuccess.SetToCurrentTime()
	got := testutil.ToFloat64(PartitionHeadroomLastSuccess)
	// Any plausible wall clock for this codebase: after 2020-01-01, before 2100-01-01.
	if got < 1577836800 || got > 4102444800 {
		t.Fatalf("PartitionHeadroomLastSuccess = %v after SetToCurrentTime(), which is not a "+
			"unix timestamp in seconds. `time() - gauge` only means anything if this is one.", got)
	}
	// Leave the registry as the rest of the package found it.
	PartitionHeadroomLastSuccess.Set(0)
}
