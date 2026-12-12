package main

import (
	"strings"
	"testing"
)

// TestHeardFromRoute_IsOnTheTeamWriteGroup pins the "How did you hear about Pulse?" write (rulings R166 to R169): POST
// /api/v1/organizations/:id/heard-from, registered once, on organizationsGroup (the session team-write chain: auth,
// CSRF, JSON body, rate limit), served by HeardFromHandler, which itself refuses everyone but the team's owner. The
// handler's own tests never pass through main.go, so this reads it.
//
// MUST FAIL ON: the route not mounted, mounted twice, or mounted on a group without the session chain.
func TestHeardFromRoute_IsOnTheTeamWriteGroup(t *testing.T) {
	mounts := mainGoMounts(t, `"/:id/heard-from"`)
	if len(mounts) != 1 {
		t.Fatalf("/:id/heard-from must be registered exactly once, found %d: %v", len(mounts), mounts)
	}
	if !strings.HasPrefix(mounts[0], "organizationsGroup.POST(") || !strings.Contains(mounts[0], "api.HeardFromHandler(db)") {
		t.Errorf("the heard-from route must be a POST on organizationsGroup served by HeardFromHandler:\n  %s", mounts[0])
	}
}
