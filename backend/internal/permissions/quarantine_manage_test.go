package permissions

import (
	"strings"
	"testing"
)

// After #527 the only thing quarantine.manage governs is the bot-filtering toggle. Its
// customer-visible description used to promise "Override domain reputation and manage
// quarantine rules" — both deleted features. This pins the description to what the
// permission actually does, and pins that the fix was a WORDING change: the permission is
// still in the catalogue and still granted to the built-in admin role. Changing built-in
// role membership has caused an incident in this estate before, and was deliberately not
// done here.
func TestQuarantineManageDescribesWhatItGates(t *testing.T) {
	var found bool
	for _, g := range AllPermissionGroups() {
		for _, p := range g.Permissions {
			if p.Permission != QuarantineManage {
				continue
			}
			found = true
			desc := strings.ToLower(p.Description + " " + p.Label)
			for _, stale := range []string{"domain reputation", "quarantine rule"} {
				if strings.Contains(desc, stale) {
					t.Fatalf("quarantine.manage still describes a deleted feature (%q): %q / %q", stale, p.Label, p.Description)
				}
			}
			if !strings.Contains(desc, "bot filtering") {
				t.Fatalf("quarantine.manage must say it governs bot filtering, got %q / %q", p.Label, p.Description)
			}
		}
	}
	if !found {
		t.Fatal("quarantine.manage is missing from PermissionGroups")
	}

	inList := func(list []Permission) bool {
		for _, p := range list {
			if p == QuarantineManage {
				return true
			}
		}
		return false
	}
	if !inList(AllPermissions) {
		t.Fatal("quarantine.manage must stay in AllPermissions — this was a wording fix, not a catalogue change")
	}
	if !inList(DefaultAdminPermissions) {
		t.Fatal("quarantine.manage must stay granted to the built-in admin role — role membership was deliberately not changed")
	}
}
