package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// eventDeletionGauges reads the four per-reason gauges for one reason.
func eventDeletionGauges(reason string) (open, failing, oldest, attempts float64) {
	return testutil.ToFloat64(EventDeletionsOpen.WithLabelValues(reason)),
		testutil.ToFloat64(EventDeletionsFailing.WithLabelValues(reason)),
		testutil.ToFloat64(EventDeletionsOldestOpenSeconds.WithLabelValues(reason)),
		testutil.ToFloat64(EventDeletionsMaxAttempts.WithLabelValues(reason))
}

// resetEventDeletions puts every gauge back to its never-read state, so the tests do not depend on order.
func resetEventDeletions() {
	SetEventDeletions(nil, time.Time{})
	EventDeletionsStatsLastSuccess.Set(0)
}

// A drained backlog must read 0, never its last value: a reason absent from the stats query is a reason
// with nothing open. The reason names are written longhand, not ranged from EventDeletionReasons, so a
// list that stops matching the migrations fails here.
// TestSetEventDeletionsZeroesAnUnknownReasonOnceItDrains: a reason outside EventDeletionReasons is
// exported while present and zeroed once the queue no longer holds it.
//
// MUTATION CHECK (19-10-2026): stop iterating exportedReasons in SetEventDeletions and the second
// half of this test fails.
func TestSetEventDeletionsZeroesAnUnknownReasonOnceItDrains(t *testing.T) {
	const r = "a_reason_added_later"
	SetEventDeletions([]EventDeletionGroup{{Reason: r, Open: 2, Failing: 1, MaxAttempts: 5, OldestOpenSeconds: 4000}}, time.Unix(1800000000, 0))
	if got := testutil.ToFloat64(EventDeletionsOldestOpenSeconds.WithLabelValues(r)); got != 4000 {
		t.Fatalf("while present: oldest_open = %v, want 4000", got)
	}
	SetEventDeletions(nil, time.Unix(1800000030, 0))
	for name, g := range map[string]float64{
		"open":         testutil.ToFloat64(EventDeletionsOpen.WithLabelValues(r)),
		"failing":      testutil.ToFloat64(EventDeletionsFailing.WithLabelValues(r)),
		"oldest_open":  testutil.ToFloat64(EventDeletionsOldestOpenSeconds.WithLabelValues(r)),
		"max_attempts": testutil.ToFloat64(EventDeletionsMaxAttempts.WithLabelValues(r)),
	} {
		if g != 0 {
			t.Errorf("after the queue drained: %s{reason=%q} = %v, want 0", name, r, g)
		}
	}
}

func TestSetEventDeletionsSetsEveryReasonAndZeroesTheRest(t *testing.T) {
	t.Cleanup(resetEventDeletions)

	SetEventDeletions([]EventDeletionGroup{{Reason: "site_deleted", Open: 3, Failing: 1, MaxAttempts: 7, OldestOpenSeconds: 5400}}, time.Unix(1800000000, 0))
	open, failing, oldest, attempts := eventDeletionGauges("site_deleted")
	if open != 3 || failing != 1 || oldest != 5400 || attempts != 7 {
		t.Errorf("site_deleted = open %v failing %v oldest %v attempts %v, want 3/1/5400/7", open, failing, oldest, attempts)
	}
	for _, reason := range []string{"orphan", "site_reset"} {
		if open, failing, oldest, attempts := eventDeletionGauges(reason); open != 0 || failing != 0 || oldest != 0 || attempts != 0 {
			t.Errorf("%s = %v/%v/%v/%v, want every gauge 0", reason, open, failing, oldest, attempts)
		}
	}
	if got := testutil.ToFloat64(EventDeletionsStatsLastSuccess); got != 1.8e9 {
		t.Errorf("last success = %v, want 1.8e9", got)
	}

	// The backlog drains: the query returns nothing, and every gauge goes back to 0 while the read is
	// still stamped as a success.
	SetEventDeletions(nil, time.Unix(1800000060, 0))
	for _, reason := range []string{"site_deleted", "orphan", "site_reset"} {
		if open, failing, oldest, attempts := eventDeletionGauges(reason); open != 0 || failing != 0 || oldest != 0 || attempts != 0 {
			t.Errorf("after a drain %s = %v/%v/%v/%v, want every gauge 0", reason, open, failing, oldest, attempts)
		}
	}
	if got := testutil.ToFloat64(EventDeletionsStatsLastSuccess); got != 1800000060 {
		t.Errorf("last success = %v, want 1800000060", got)
	}
}

// Warming creates the cells a rule reads, at 0, and must not claim a read happened.
func TestWarmEventDeletionsCreatesEveryReasonAtZero(t *testing.T) {
	WarmEventDeletions()

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]map[string]float64{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "reason" {
					if have[mf.GetName()] == nil {
						have[mf.GetName()] = map[string]float64{}
					}
					have[mf.GetName()][l.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	for _, name := range []string{
		"pulse_event_deletions_open", "pulse_event_deletions_failing",
		"pulse_event_deletions_oldest_open_seconds", "pulse_event_deletions_max_attempts",
	} {
		for _, reason := range []string{"site_deleted", "orphan", "site_reset"} {
			v, ok := have[name][reason]
			if !ok {
				t.Errorf("%s{reason=%q} is not exported after warming", name, reason)
			} else if v != 0 {
				t.Errorf("%s{reason=%q} = %v after warming, want 0", name, reason, v)
			}
		}
	}
	if got := testutil.ToFloat64(EventDeletionsStatsLastSuccess); got != 0 {
		t.Errorf("warming stamped the last-success gauge (%v): a pod that has not read the table yet would look healthy", got)
	}
}

// A reason a future migration adds still exports, even before EventDeletionReasons names it.
func TestSetEventDeletionsExportsAnUnknownReason(t *testing.T) {
	t.Cleanup(resetEventDeletions)
	SetEventDeletions([]EventDeletionGroup{{Reason: "future", Open: 2, OldestOpenSeconds: 90}}, time.Unix(1800000000, 0))
	if open, _, oldest, _ := eventDeletionGauges("future"); open != 2 || oldest != 90 {
		t.Errorf("future = open %v oldest %v, want 2/90", open, oldest)
	}
}
