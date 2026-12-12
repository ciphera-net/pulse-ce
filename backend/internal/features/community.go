package features

import (
	"context"
	"sort"
)

// The Community Edition's flags (an internal note, Phase 1).
//
// 🔑 THE COMMUNITY EDITION HAS NO FEATURE FLAGS FOR OPERATORS (decided 06-12-2026): no Unleash, and nothing to set.
// The code still asks "is this on?", so Community answers from two fixed lists, decided when a release is cut:
//
//   - A beta is on when it is in CommunityBetas: the ones the Community Edition turns on by its own ruling
//     (CommunityOn), and the list the release carries (CommunityReleased): the betas Cloud had released to
//     everyone when the release was cut. Every other beta is off.
//   - A kill switch is engaged or clear as communitySwitches says. A product switch is CLEAR, so its feature runs. A
//     switch that guards Ciphera's own operations is ENGAGED, so its job never runs on somebody else's server, even
//     while its code is still compiled in: lifecycle and plan email, the Dittofeed feed (and messages take the direct
//     path), the inactive-workspace deletion, the edge spool replay, and the public site scanner.
//
// 🔴 Every kill switch states its Community Edition state (TestEveryKillSwitchHasACommunityState), so a switch added
// later cannot slip into the Community Edition by default. One that somehow has no entry answers its own fail mode,
// as with no Unleash at all.

// CommunityState is a kill switch's fixed state in the Community Edition.
type CommunityState int

const (
	// communityUndecided is the zero value: a switch with no entry in communitySwitches fails the test, and at run time
	// it answers its fail mode.
	communityUndecided CommunityState = iota
	// CommunityClear means the feature runs in the Community Edition.
	CommunityClear
	// CommunityEngaged means the feature never runs in the Community Edition: it is part of Ciphera's own operations.
	CommunityEngaged
)

// communitySwitches is every kill switch's state in the Community Edition.
var communitySwitches = map[string]CommunityState{
	// * Product: the feature runs.
	MCPDisabled:                  CommunityClear,
	BarryDisabled:                CommunityClear,
	DataImportDisabled:           CommunityClear,
	DashboardWarmerDisabled:      CommunityClear,
	ReportSchedulesDisabled:      CommunityClear,
	SiteLookupDisabled:           CommunityClear,
	SitePictureDisabled:          CommunityClear,
	SiteKeyDisabled:              CommunityClear,
	CustomerEmailDisabled:        CommunityClear,
	InstallSilentNotifyDisabled:  CommunityClear,
	PageDecayWatchDisabled:       CommunityClear,
	AnalystWatchDisabled:         CommunityClear,
	RejectedEventsNotifyDisabled: CommunityClear,
	DataImportNotifyDisabled:     CommunityClear,
	WeeklySummaryDisabled:        CommunityClear,
	MonthlySummaryDisabled:       CommunityClear,
	YearlySummaryDisabled:        CommunityClear,
	DailySummaryDisabled:         CommunityClear,
	SiteMomentsDisabled:          CommunityClear,
	PerformanceReportsDisabled:   CommunityClear,
	IntegrationEmailsDisabled:    CommunityClear,
	MonitorStillDownDisabled:     CommunityClear,
	UptimeAlertsDisabled:         CommunityClear,
	GoalFirstConversionDisabled:  CommunityClear,
	DataDeletionNoticeDisabled:   CommunityClear,

	// * Ciphera's own operations: the job never runs in the Community Edition.
	SpoolReplayDisabled:             CommunityEngaged, // the bunny.net standby spool exists only in Cloud
	SiteScanDisabled:                CommunityEngaged, // the public scanner on pulse.ciphera.net/tools
	LifecycleNudgeDisabled:          CommunityEngaged, // Cloud's sign-up and onboarding email
	LifecycleFirstDataDisabled:      CommunityEngaged,
	LifecycleInstallStalledDisabled: CommunityEngaged,
	LifecycleDormantDisabled:        CommunityEngaged,
	LifecycleWelcomeDisabled:        CommunityEngaged,
	LifecycleFeedDisabled:           CommunityEngaged, // workspace facts to Dittofeed
	PlanEmailsDisabled:              CommunityEngaged, // billing plans do not exist in the Community Edition
	InactiveDeletionDisabled:        CommunityEngaged, // Cloud's rule for deleting inactive workspaces
	InstallReminderLooksDisabled:    CommunityEngaged, // the look before Cloud's install reminders (lifecycle email)
	DittofeedBypass:                 CommunityEngaged, // engaged means the direct path: there is no Dittofeed
	// * The WordPress plugin connects to Ciphera's own hosts only (fixed in the plugin), so a self-hosted server never
	// * has a plugin to answer: its "Connect to Pulse" surface stays stopped.
	WordPressConnectDisabled: CommunityEngaged,
}

// Community returns the Flags of the Community Edition: released names the betas that are on (CommunityReleased in
// the server). A kill switch named in released is ignored, because switches are set only by communitySwitches.
func Community(released []string) Flags {
	on := map[string]bool{}
	for _, flag := range released {
		if !IsKillSwitch(flag) {
			on[flag] = true
		}
	}
	f := &communityFlags{on: on}
	bind(f)
	return f
}

// communityFlags is a pointer type on purpose: the bound Flags is compared by unbind, and a struct holding a map is
// not comparable.
type communityFlags struct{ on map[string]bool }

func (c *communityFlags) Enabled(flag string, _ Subject) bool { return c.on[flag] }

func (c *communityFlags) EnabledFor(Subject) []string {
	out := make([]string, 0, len(c.on))
	for flag := range c.on {
		out = append(out, flag)
	}
	sort.Strings(out)
	return out
}

func (c *communityFlags) Ready() bool                    { return true }
func (c *communityFlags) WaitReady(context.Context) bool { return true }

func (c *communityFlags) Disabled(flag string, failClosed bool) bool {
	switch communitySwitches[flag] {
	case CommunityClear:
		return false
	case CommunityEngaged:
		return true
	default:
		return failClosed
	}
}

func (c *communityFlags) Close() error { return nil }
