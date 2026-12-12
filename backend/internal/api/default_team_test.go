package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// DefaultTeamID is pure: no DB, no context. teams must already be in
// ListUserTeams' own order (most recently active first) — these tests supply
// that order by hand, exactly the way the real query would.

func onboardedAt(t time.Time) *time.Time { return &t }

func TestDefaultTeamID_onboardedBeatsMoreRecentNonOnboarded(t *testing.T) {
	teams := []database.UserTeam{
		{OrganizationID: "recent-not-onboarded", OnboardingCompletedAt: nil},
		{OrganizationID: "older-onboarded", OnboardingCompletedAt: onboardedAt(time.Now().Add(-time.Hour))},
	}
	got := DefaultTeamID(teams)
	if got == nil || *got != "older-onboarded" {
		t.Errorf("DefaultTeamID = %v, want %q (the onboarded team, even though it is not first by activity)", got, "older-onboarded")
	}
}

func TestDefaultTeamID_mostRecentOnboardedWins(t *testing.T) {
	teams := []database.UserTeam{
		{OrganizationID: "most-recent-onboarded", OnboardingCompletedAt: onboardedAt(time.Now())},
		{OrganizationID: "also-onboarded-but-older", OnboardingCompletedAt: onboardedAt(time.Now().Add(-24 * time.Hour))},
	}
	got := DefaultTeamID(teams)
	if got == nil || *got != "most-recent-onboarded" {
		t.Errorf("DefaultTeamID = %v, want %q (the FIRST onboarded team in the given order)", got, "most-recent-onboarded")
	}
}

func TestDefaultTeamID_noneOnboardedFallsBackToFirst(t *testing.T) {
	teams := []database.UserTeam{
		{OrganizationID: "first-in-order", OnboardingCompletedAt: nil},
		{OrganizationID: "second-in-order", OnboardingCompletedAt: nil},
	}
	got := DefaultTeamID(teams)
	if got == nil || *got != "first-in-order" {
		t.Errorf("DefaultTeamID = %v, want %q (the first team when nothing is onboarded)", got, "first-in-order")
	}
}

func TestDefaultTeamID_emptyIsNil(t *testing.T) {
	if got := DefaultTeamID(nil); got != nil {
		t.Errorf("DefaultTeamID(nil) = %v, want nil", got)
	}
	if got := DefaultTeamID([]database.UserTeam{}); got != nil {
		t.Errorf("DefaultTeamID([]) = %v, want nil", got)
	}
}

// A single onboarded team, alone, is still returned — the base case the two
// "beats"/"wins" tests above are variations of.
func TestDefaultTeamID_singleOnboardedTeam(t *testing.T) {
	teams := []database.UserTeam{
		{OrganizationID: "only-team", OnboardingCompletedAt: onboardedAt(time.Now())},
	}
	got := DefaultTeamID(teams)
	if got == nil || *got != "only-team" {
		t.Errorf("DefaultTeamID = %v, want %q", got, "only-team")
	}
}
