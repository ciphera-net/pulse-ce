package features

import (
	"reflect"
	"testing"
)

// TestEveryKillSwitchHasACommunityState: a kill switch added later must say whether its feature runs in the Community
// Edition, and the map holds no name that is not a kill switch.
func TestEveryKillSwitchHasACommunityState(t *testing.T) {
	for _, k := range KillSwitches() {
		switch communitySwitches[k.Flag] {
		case CommunityClear, CommunityEngaged:
		default:
			t.Errorf("kill switch %q has no Community Edition state: add it to communitySwitches (internal/features/community.go)", k.Flag)
		}
	}
	for flag := range communitySwitches {
		if !IsKillSwitch(flag) {
			t.Errorf("communitySwitches names %q, which is not a kill switch", flag)
		}
	}
}

// TestCipheraOperationsNeverRunInTheCommunityEdition pins the switches that must stay engaged: their jobs delete
// workspaces, send Cloud's own email, or depend on Cloud's edge.
func TestCipheraOperationsNeverRunInTheCommunityEdition(t *testing.T) {
	f := Community(nil)
	defer unbind(f)
	for _, flag := range []string{
		InactiveDeletionDisabled, PlanEmailsDisabled, LifecycleFeedDisabled, LifecycleNudgeDisabled,
		LifecycleFirstDataDisabled, LifecycleInstallStalledDisabled, LifecycleDormantDisabled, LifecycleWelcomeDisabled,
		SpoolReplayDisabled, SiteScanDisabled, DittofeedBypass, WordPressConnectDisabled,
	} {
		for _, failClosed := range []bool{false, true} {
			if !f.Disabled(flag, failClosed) {
				t.Errorf("Disabled(%q, %v) = false in the Community Edition, want engaged", flag, failClosed)
			}
		}
	}
}

func TestCommunityFlags(t *testing.T) {
	f := Community([]string{"new-funnels", "ga4-import", MCPDisabled})
	defer unbind(f)

	if !f.Ready() {
		t.Error("Ready() = false: the Community Edition has no rules to wait for")
	}
	if !f.Enabled("new-funnels", Subject{}) || !f.Enabled("ga4-import", Subject{OrganizationID: "o"}) {
		t.Error("a released beta must be on for every team")
	}
	if f.Enabled("new-search", Subject{}) {
		t.Error("a beta that is not released must be off")
	}
	if got, want := f.EnabledFor(Subject{}), []string{"ga4-import", "new-funnels"}; !reflect.DeepEqual(got, want) {
		t.Errorf("EnabledFor = %v, want %v (sorted, betas only: a kill switch is never listed)", got, want)
	}
	// * A kill switch in the released list is ignored: MCP stays on (its switch clear).
	if f.Disabled(MCPDisabled, false) || f.Disabled(MCPDisabled, true) {
		t.Error("MCPDisabled must be clear in the Community Edition whatever its fail mode")
	}
	// * A product switch that fails closed is still clear: summaries are sent.
	if f.Disabled(WeeklySummaryDisabled, FailClosed) {
		t.Error("WeeklySummaryDisabled must be clear in the Community Edition")
	}
	// * A name with no state answers its fail mode, as with no Unleash.
	if !f.Disabled("not-a-switch", true) || f.Disabled("not-a-switch", false) {
		t.Error("an unknown switch must answer its fail mode")
	}
}
