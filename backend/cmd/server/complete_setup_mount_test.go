package main

import (
	"strings"
	"testing"
)

// TestCompleteSetupRoute_IsOnTheTeamWriteGroup pins R146's route: POST /api/v1/organizations/:id/complete-setup,
// registered once, on organizationsGroup (the session team-write chain: auth, CSRF, JSON body, rate limit), served by
// CompleteSetupHandler, which itself refuses everyone but the team's owner. The handler's own tests never pass through
// main.go, so this reads it.
//
// MUST FAIL ON: the route not mounted, mounted twice, or mounted on a group without the session chain.
func TestCompleteSetupRoute_IsOnTheTeamWriteGroup(t *testing.T) {
	mounts := mainGoMounts(t, `"/:id/complete-setup"`)
	if len(mounts) != 1 {
		t.Fatalf("/:id/complete-setup must be registered exactly once, found %d: %v", len(mounts), mounts)
	}
	if !strings.HasPrefix(mounts[0], "organizationsGroup.POST(") || !strings.Contains(mounts[0], "api.CompleteSetupHandler(db)") {
		t.Errorf("the complete-setup route must be a POST on organizationsGroup served by CompleteSetupHandler:\n  %s", mounts[0])
	}
}
