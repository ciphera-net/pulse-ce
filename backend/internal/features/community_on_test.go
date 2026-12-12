package features

import (
	"slices"
	"testing"
)

// The Community Edition's own betas are on in its flags, whatever the export writes into CommunityReleased, and
// none of them is a kill switch (Community ignores those).
func TestCommunityBetasHoldTheRuledOnes(t *testing.T) {
	betas := CommunityBetas()
	if !slices.Contains(betas, SetupFlow) {
		t.Fatalf("CommunityBetas() = %v, want %s in it", betas, SetupFlow)
	}
	if !slices.IsSorted(betas) || len(slices.Compact(slices.Clone(betas))) != len(betas) {
		t.Fatalf("CommunityBetas() = %v, want each once, sorted", betas)
	}
	for _, flag := range CommunityOn {
		if IsKillSwitch(flag) {
			t.Fatalf("%s is a kill switch: Community would ignore it in CommunityOn", flag)
		}
	}
	flags := Community(betas)
	defer unbind(flags)
	if !flags.Enabled(SetupFlow, Subject{}) {
		t.Fatalf("the Community Edition's flags have %s off", SetupFlow)
	}
}
