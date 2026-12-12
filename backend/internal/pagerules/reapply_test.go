package pagerules

import "testing"

// formerReprocessorPipeline is Reprocessor.Run's per-row decision as it was written inline before
// Reapply existed (pulse-backend 85a58814, internal/pagerules/reprocess.go), kept verbatim as the
// oracle: both rewrite paths now call Reapply, so Reapply must reach exactly what the Postgres path
// always wrote, for every shape.
func formerReprocessorPipeline(rules []Rule, autoGroup bool, learned []LearnedDynamicParent, path string, rawPath *string) (string, *string, bool) {
	sourcePath := path
	if rawPath != nil {
		sourcePath = *rawPath
	}
	action, label := Evaluate(rules, sourcePath)
	switch action {
	case ActionExclude:
		return sourcePath, rawPath, true
	case ActionKeep:
		return sourcePath, nil, false
	case ActionGroup:
		rp := sourcePath
		return label, &rp, false
	default:
		if autoGroup {
			grouped, didShapeGroup := AutoGroup(sourcePath)
			if learnedGrouped, didLearn := GroupLearnedParent(learned, grouped); didLearn {
				return learnedGrouped, nil, false
			}
			if didShapeGroup {
				rp := sourcePath
				return grouped, &rp, false
			}
		}
		return sourcePath, nil, false
	}
}

func TestReapplyMatchesTheReprocessorsFormerInlinePipeline(t *testing.T) {
	sp := func(s string) *string { return &s }
	ruleSets := [][]Rule{
		nil,
		{{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"}, {Type: "exclude", Pattern: "/admin/**"}, {Type: "keep", Pattern: "/products/*"}},
		{{Type: "exclude", Pattern: "/users/*/profile"}},
	}
	learned := []LearnedDynamicParent{{Template: "/sites/:id/visitors"}}
	inputs := []struct {
		path string
		raw  *string
	}{
		{"/", nil}, {"/about", nil}, {"/blog/post-1", nil}, {"/blog/:slug", sp("/blog/post-1")},
		{"/admin/12345", nil}, {"/admin/:id", sp("/admin/12345")}, {"/products/123456", nil},
		{"/users/123456/profile", nil}, {"/users/:id/profile", sp("/users/123456/profile")},
		{"/sites/123456/visitors/9f8e7d6c5b4a39281706f5e4d3c2b1a0", nil}, {"/sites/:id/visitors/:id", nil},
		{"/old/:x", sp("/old/abc")}, {"/orders/550e8400-e29b-41d4-a716-446655440000/items", nil},
	}
	cases := 0
	for _, rules := range ruleSets {
		for _, autoGroup := range []bool{false, true} {
			for _, in := range inputs {
				wp, wr, we := formerReprocessorPipeline(rules, autoGroup, learned, in.path, in.raw)
				gp, gr, ge := Reapply(rules, autoGroup, learned, in.path, in.raw)
				if gp != wp || ge != we || (gr == nil) != (wr == nil) || (gr != nil && *gr != *wr) {
					t.Errorf("rules=%v autoGroup=%v (%q, %v): Reapply = (%q, %v, %v), the former pipeline = (%q, %v, %v)",
						rules, autoGroup, in.path, in.raw, gp, gr, ge, wp, wr, we)
				}
				cases++
			}
		}
	}
	if cases < 70 {
		t.Fatalf("only %d cases ran", cases)
	}
}
