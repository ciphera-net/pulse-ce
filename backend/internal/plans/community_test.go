//go:build community

package plans

import "testing"

// In the Community Edition every team has the same entitlements, whatever plan id its (absent) billing row carries.
func TestCommunityEntitlementsIgnoreThePlanID(t *testing.T) {
	ids := []string{"", "free", "business", "solo", "pioneer", "opensource", "price_legacy", CommunityMirrorsPlan}
	for _, id := range ids {
		if got := SiteLimit(id); got != 0 {
			t.Errorf("SiteLimit(%q) = %d, want 0 (no cap)", id, got)
		}
		if got, want := APIUnitsPerMonth(id), APIUnitsPerMonth(CommunityMirrorsPlan); got != want {
			t.Errorf("APIUnitsPerMonth(%q) = %d, want Business's %d", id, got, want)
		}
		if got, want := BarryQuestionsPerMonth(id), BarryQuestionsPerMonth(CommunityMirrorsPlan); got != want {
			t.Errorf("BarryQuestionsPerMonth(%q) = %d, want Business's %d", id, got, want)
		}
		if got, want := MaxAPIKeys(id), MaxAPIKeys(CommunityMirrorsPlan); got != want {
			t.Errorf("MaxAPIKeys(%q) = %d, want Business's %d", id, got, want)
		}
		if got, want := SiteRetentionMonths(id), communityRetentionMonths(); got != want {
			t.Errorf("SiteRetentionMonths(%q) = %d, want the operator's %d", id, got, want)
		}
		if got, want := MaxRetentionMonths(id), communityRetentionMonths(); got != want {
			t.Errorf("MaxRetentionMonths(%q) = %d, want the operator's %d", id, got, want)
		}
	}
	// * The mirror is Business's Cloud numbers, not a copy that can drift.
	if got, want := APIUnitsPerMonth(""), int64(500_000); got != want {
		t.Errorf("APIUnitsPerMonth = %d, want Business's %d", got, want)
	}
}

func TestCommunityRetentionMonths(t *testing.T) {
	cases := map[string]struct {
		value   string
		want    int
		wantErr bool
	}{
		"unset":        {"", DefaultCommunityRetentionMonths, false},
		"two years":    {"24", 24, false},
		"spaces":       {" 36 ", 36, false},
		"zero":         {"0", 0, true},
		"negative":     {"-1", 0, true},
		"too long":     {"1201", 0, true},
		"not a number": {"forever", 0, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RETENTION_MONTHS", tc.value)
			got, err := CommunityRetentionMonths()
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("CommunityRetentionMonths() = %d, %v; want %d, error %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
