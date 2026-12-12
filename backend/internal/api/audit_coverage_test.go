package api

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// countAudit returns the number of org_audit_log rows for an org+action.
//
// 🔴 PULSE-94 Phase 7: this file used to also hold
// TestInternalSyncMember_WritesAudit, the last test of the legacy
// /internal/organizations/:id/members sync route (member_added vs
// member_role_changed) — deleted along with that route and
// setupSyncMemberRouter (members_internal_test.go). countAudit is a shared
// helper other DB-backed tests in this package still use (billing_org_delete_test.go,
// team_delete_test.go), so this file survives as just that.
func countAudit(t *testing.T, db *database.Client, orgID, action string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(
		`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = $2`, orgID, action,
	).Scan(&n); err != nil {
		t.Fatalf("count audit %q: %v", action, err)
	}
	return n
}
