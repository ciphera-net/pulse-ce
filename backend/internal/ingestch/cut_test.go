package ingestch

import "testing"

// TestMarkerPolicyFollowsTheCut (Phase 4 step 7): the shadow's markers stay in its own table; the cut's
// events write pulse.ds_dirty BEFORE their rows at the batch version (the ingest watermark covers
// them); engagement writes none before the cut and pulse.ds_dirty AFTER its rows under it (the ingest
// watermark does not cover the engagement lane, so only a marker written after the insert is sound).
func TestMarkerPolicyFollowsTheCut(t *testing.T) {
	before, after := &Writer{}, &Writer{cut: true}
	for _, tc := range []struct {
		w      *Writer
		target string
		want   markerPolicy
	}{
		{before, TargetShadow, markerPolicy{table: "ds_dirty_shadow"}},
		{after, TargetShadow, markerPolicy{table: "ds_dirty_shadow"}},
		{after, TargetEvents, markerPolicy{table: "ds_dirty"}},
		{before, TargetEngagement, markerPolicy{}},
		{after, TargetEngagement, markerPolicy{table: "ds_dirty", after: true}},
	} {
		got, ok := tc.w.markerPolicy(tc.target)
		if !ok || got != tc.want {
			t.Errorf("cut=%v %s: %+v, %v; want %+v", tc.w.cut, tc.target, got, ok, tc.want)
		}
	}
	if _, ok := after.markerPolicy("events_typo"); ok {
		t.Error("an unknown target has a marker policy")
	}
	if s, ok := targetSchemas[TargetEvents]; !ok || len(splitSQLStatements(s)) != 0 {
		t.Error("the cut's target must exist and must not be created by the writer (pulse.events is pulse-cdc's table)")
	}
}
