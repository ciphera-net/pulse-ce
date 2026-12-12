package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/plans"
)

// * The refusal /connect shows verbatim when a person already holds their
// * connections (PULSE-52). The sentence is the ruled wording (A); the place
// * it sends the person is Settings → Developers, where connected assistants are
// * listed since the settings overhaul. A stale place name sends people to a
// * settings page that no longer exists.
// * PULSE-69 dropped "to this workspace" — the server cannot know whether the
// * reader sees a team, so the sentence names no container at all.
func TestMCPConnectionLimitMessageIsWordingAAndNamesTheDevelopersPage(t *testing.T) {
	want := "You can connect up to 3 apps here. Disconnect one in Settings → Developers to connect another."
	if plans.MaxMCPConnectionsPerMember != 3 {
		t.Fatalf("MaxMCPConnectionsPerMember = %d; the owner ruled 3 (PULSE-52)", plans.MaxMCPConnectionsPerMember)
	}
	if mcpConnectionLimitMessage != want {
		t.Errorf("mcpConnectionLimitMessage =\n  %q\nwant\n  %q", mcpConnectionLimitMessage, want)
	}
	if l := strings.ToLower(mcpConnectionLimitMessage); strings.Contains(l, "connected apps") || strings.Contains(l, "settings → mcp") {
		t.Errorf("the refusal still names the old page: %q", mcpConnectionLimitMessage)
	}
}
