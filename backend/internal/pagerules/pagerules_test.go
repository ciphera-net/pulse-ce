package pagerules

import "testing"

func TestEvaluateKeep(t *testing.T) {
	rules := []Rule{
		{Type: "keep", Pattern: "/products/*"},
	}
	action, label := Evaluate(rules, "/products/anything-at-all")
	if action != ActionKeep {
		t.Errorf("expected ActionKeep, got %v", action)
	}
	if label != "" {
		t.Errorf("a keep rule needs no label, got %q", label)
	}

	action, _ = Evaluate(rules, "/other")
	if action != ActionNone {
		t.Errorf("expected ActionNone for a non-matching path, got %v", action)
	}
}

func TestGroupLearnedParent(t *testing.T) {
	learned := []LearnedDynamicParent{
		{Template: "/sites/:id/visitors", Children: 169, Share: 1.0},
	}

	got, didGroup := GroupLearnedParent(learned, "/sites/:id/visitors/YmlnZ2VzdC")
	if !didGroup || got != "/sites/:id/visitors/:id" {
		t.Errorf("GroupLearnedParent = (%q, %v), want (/sites/:id/visitors/:id, true)", got, didGroup)
	}

	// * A parent that isn't in the learned list is left alone.
	if got, didGroup := GroupLearnedParent(learned, "/blog/my-awesome-post"); didGroup || got != "/blog/my-awesome-post" {
		t.Errorf("unrelated parent must not be grouped: (%q, %v)", got, didGroup)
	}

	// * A path with no parent segment (single segment) never matches.
	if got, didGroup := GroupLearnedParent(learned, "/pricing"); didGroup || got != "/pricing" {
		t.Errorf("single-segment path must not be grouped: (%q, %v)", got, didGroup)
	}

	// * A last segment that is already :id is left alone rather than re-grouped.
	if got, didGroup := GroupLearnedParent(learned, "/sites/:id/visitors/:id"); didGroup || got != "/sites/:id/visitors/:id" {
		t.Errorf("an already-grouped child must not be touched: (%q, %v)", got, didGroup)
	}

	// * No learned parents at all: never touches the path.
	if got, didGroup := GroupLearnedParent(nil, "/sites/:id/visitors/YmlnZ2VzdC"); didGroup || got != "/sites/:id/visitors/YmlnZ2VzdC" {
		t.Errorf("nil learned list must not group: (%q, %v)", got, didGroup)
	}
}

func TestApplyRulesOrderAndPrivacy(t *testing.T) {
	learned := []LearnedDynamicParent{
		{Template: "/sites/:id/visitors", Children: 169, Share: 1.0},
	}

	// * Shape grouping (the uuid) composes with learned-parent grouping (the last segment) —
	// * design §3.1's worked example. raw_path is nil: the point of learned grouping is that the
	// * opaque child never lives in raw_path, even though shape grouping touched an earlier
	// * segment of the SAME path.
	stored, raw, excluded := ApplyRules(nil, true, learned, "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC")
	if excluded {
		t.Fatal("must not be excluded")
	}
	if stored != "/sites/:id/visitors/:id" {
		t.Errorf("stored = %q, want /sites/:id/visitors/:id", stored)
	}
	if raw != nil {
		t.Errorf("raw = %q, want nil (learned-parent grouping must never keep the raw child)", *raw)
	}

	// * With auto-grouping off, neither shape grouping nor learned-parent grouping runs at all —
	// * learning itself only ever happens for sites with auto-grouping on, so application follows
	// * the same gate.
	stored, raw, _ = ApplyRules(nil, false, learned, "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC")
	if stored != "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC" || raw != nil {
		t.Errorf("auto-group off: got (%q, %v)", stored, raw)
	}

	// * A manual "keep" rule wins over everything and leaves raw nil.
	rules := []Rule{{Type: "keep", Pattern: "/sites/**"}}
	stored, raw, excluded = ApplyRules(rules, true, learned, "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC")
	if excluded || raw != nil || stored != "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC" {
		t.Errorf("keep rule: got (%q, %v, %v)", stored, raw, excluded)
	}

	// * A manual exclude still wins first, ahead of keep/group/learned — first-match-wins is
	// * unchanged.
	rules = []Rule{{Type: "exclude", Pattern: "/sites/**"}}
	_, raw, excluded = ApplyRules(rules, true, learned, "/sites/anything")
	if !excluded || raw != nil {
		t.Errorf("exclude: got (raw=%v, excluded=%v)", raw, excluded)
	}
}

func TestMatchSegment(t *testing.T) {
	tests := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"/admin/*", "/admin/users", true},
		{"/admin/*", "/admin/users/123", false},
		{"/admin/**", "/admin/users", true},
		{"/admin/**", "/admin/users/123/edit", true},
		{"/admin/**", "/admin", false},
		{"/sites/*", "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083", true},
		{"/sites/*/settings", "/sites/abc-123/settings", true},
		{"/sites/*/settings", "/sites/abc-123/settings/general", false},
		{"/exact/path", "/exact/path", true},
		{"/exact/path", "/exact/path/extra", false},
		{"/*", "/anything", true},
		{"/*", "/", false},
		{"/", "/", true},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"→"+tt.path, func(t *testing.T) {
			got := MatchPattern(tt.pattern, tt.path)
			if got != tt.want {
				t.Errorf("MatchPattern(%q, %q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
			}
		})
	}
}

func TestEvaluateRules(t *testing.T) {
	rules := []Rule{
		{Type: "exclude", Pattern: "/admin/*"},
		{Type: "group", Pattern: "/sites/*/settings", Label: "/sites/:id/settings"},
		{Type: "group", Pattern: "/sites/*", Label: "/sites/:id"},
	}

	action, label := Evaluate(rules, "/admin/users")
	if action != ActionExclude {
		t.Errorf("expected ActionExclude, got %v", action)
	}

	action, label = Evaluate(rules, "/sites/abc-123/settings")
	if action != ActionGroup || label != "/sites/:id/settings" {
		t.Errorf("expected ActionGroup with /sites/:id/settings, got %v %q", action, label)
	}

	action, label = Evaluate(rules, "/sites/abc-123")
	if action != ActionGroup || label != "/sites/:id" {
		t.Errorf("expected ActionGroup with /sites/:id, got %v %q", action, label)
	}

	action, _ = Evaluate(rules, "/pricing")
	if action != ActionNone {
		t.Errorf("expected ActionNone, got %v", action)
	}
}

func TestEvaluateFirstMatchWins(t *testing.T) {
	rules := []Rule{
		{Type: "exclude", Pattern: "/sites/*"},
		{Type: "group", Pattern: "/sites/*", Label: "/sites/:id"},
	}
	action, _ := Evaluate(rules, "/sites/abc")
	if action != ActionExclude {
		t.Errorf("first-match-wins: expected ActionExclude, got %v", action)
	}
}

func TestAutoGroup(t *testing.T) {
	tests := []struct {
		path     string
		want     string
		didGroup bool
	}{
		{"/sites/3dcf0448-ef33-407a-b1a9-92503d11f083", "/sites/:id", true},
		{"/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/settings", "/sites/:id/settings", true},
		{"/posts/12345", "/posts/:id", true},
		{"/users/98765432/profile", "/users/:id/profile", true},
		// Hex tokens (16+ chars, pure hex)
		{"/verify/a1b2c3d4e5f6a7b8", "/verify/:id", true},
		{"/hash/507f1f77bcf86cd799439011", "/hash/:id", true},
		// Non-hex tokens — NOT auto-grouped (use manual rules)
		{"/reset/abc123def456ghi789", "/reset/abc123def456ghi789", false},
		{"/token/V1StGXR8_Z5jdHi6BmyT", "/token/V1StGXR8_Z5jdHi6BmyT", false},
		// Slugs — must NEVER be grouped
		{"/products/smart-temperature-humidity-monitor", "/products/smart-temperature-humidity-monitor", false},
		{"/blog/my-awesome-post-about-privacy", "/blog/my-awesome-post-about-privacy", false},
		{"/collections/smart-speaker", "/collections/smart-speaker", false},
		// Static pages
		{"/pricing", "/pricing", false},
		{"/v2/api", "/v2/api", false},
		{"/blog/my-awesome-post", "/blog/my-awesome-post", false},
		{"/step-3", "/step-3", false},
		{"/", "/", false},
		{"/en/about", "/en/about", false},
		{"/page/2", "/page/2", false},
		{"/v3", "/v3", false},
		// Short hex — below threshold, not grouped
		{"/id/deadbeef", "/id/deadbeef", false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, didGroup := AutoGroup(tt.path)
			if got != tt.want || didGroup != tt.didGroup {
				t.Errorf("AutoGroup(%q) = (%q, %v), want (%q, %v)", tt.path, got, didGroup, tt.want, tt.didGroup)
			}
		})
	}
}

func TestAutoGroupMultipleDynamic(t *testing.T) {
	got, didGroup := AutoGroup("/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/funnels/98765")
	if got != "/sites/:id/funnels/:id" || !didGroup {
		t.Errorf("got (%q, %v), want (/sites/:id/funnels/:id, true)", got, didGroup)
	}
}
