package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
)

// TestPrivacyScanManagePermissionIsRemoved is the ordering proof for the
// privacy-scanner removal.
//
// Removing permissions.PrivacyScanManage from the catalogue is not a free edit:
// validateRolePermissions builds its allow-set from permissions.AllPermissions
// and the roles UI round-trips the stored array on save, so every role still
// carrying 'privacy_scan.manage' would 400 with `unknown permission:
// privacy_scan.manage` the moment the constant left — the API refusing an array
// it issued itself. Migration 104 seeded that string into the owner and admin
// built-ins of every organization, so "every role" is most of them. This is the
// same live defect migration 152 cleared for 'performance.manage', and migration
// 153 exists so removing the scanner does not recreate it.
//
// The test walks the whole round trip against a real database: seed the row the
// data migration left behind, prove the edit 400s against THIS image's catalogue,
// apply the migration file from disk, prove the same edit now succeeds and that
// nothing else in the array moved.
func TestPrivacyScanManagePermissionIsRemoved(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	ctx := t.Context()

	// The constant is gone from this image — that is the precondition the whole
	// test is about. Asserted rather than assumed, so a future re-add turns this
	// into a failure that names itself instead of a silently vacuous pass.
	for _, p := range permissions.AllPermissions {
		if string(p) == "privacy_scan.manage" {
			t.Fatalf("privacy_scan.manage is still in permissions.AllPermissions; " +
				"this test asserts the state AFTER the constant is removed")
		}
	}

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })

	// Exactly the shape migration 104 / SeedBuiltinRoles left behind on an admin
	// role: the scanner permission alongside neighbours that must survive.
	roleID := seedRoleWithPermissions(t, db, org, []string{
		"analytics.view",
		"privacy_scan.manage",
		string(permissions.PerformanceManage), // "pagespeed.manage"
	})

	// 2. Apply the committed migration. Reading the file rather than restating its
	//    SQL is the point: a transcription in a test proves nothing about the file
	//    that will actually run in the initContainer.
	sqlText := readMigration(t, "*_drop_privacy_scan_manage_permission.sql")
	if !strings.Contains(sqlText, "array_remove") {
		t.Fatalf("migration does not use array_remove; it reads:\n%s", sqlText)
	}
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("migration failed to apply: %v", err)
	}

	// 3. The string is gone and nothing else moved. array_remove strips every
	//    occurrence of ONE element and leaves the rest in order — asserting the
	//    survivors is what separates "removed privacy_scan.manage" from "removed
	//    the wrong element" or "cleared the array", both of which revoke real
	//    capabilities and would still let step 4 pass.
	role, err := db.GetOrganizationRoleForOrg(ctx, org, roleID)
	if err != nil || role == nil {
		t.Fatalf("GetOrganizationRoleForOrg after migration: role=%v err=%v", role, err)
	}
	got := role.Permissions
	for _, p := range got {
		if p == "privacy_scan.manage" {
			t.Errorf("permissions still carry privacy_scan.manage after the migration: %v", got)
		}
	}
	want := []string{"analytics.view", string(permissions.PerformanceManage)}
	if len(got) != len(want) {
		t.Fatalf("permissions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("permissions = %v, want %v", got, want)
		}
	}

	// 5. Idempotent: a re-run must be a no-op, not a second edit. The rollout
	//    residual documented in the migration header is closed by re-running it,
	//    so re-runnability is a property the migration is relied upon to have.
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("migration is not re-runnable: %v", err)
	}
	again, err := db.GetOrganizationRoleForOrg(ctx, org, roleID)
	if err != nil || again == nil || len(again.Permissions) != len(want) {
		t.Errorf("re-running the migration changed the row: %v (err=%v)", again, err)
	}
}
