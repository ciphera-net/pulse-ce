package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// seedRoleWithPermissions inserts a non-builtin role owned by orgID carrying
// exactly the given permission strings, bypassing the API's validator on
// purpose — the rows this test is about were written by a migration, not by a
// request, so no validator ever saw them.
func seedRoleWithPermissions(t *testing.T, db *database.Client, orgID string, perms []string) string {
	t.Helper()
	id := uuid.New().String()
	suffix := strings.ReplaceAll(id, "-", "")[:8]
	_, err := db.DB().Exec(`
		INSERT INTO organization_roles
			(id, organization_id, name, slug, is_builtin, site_scoped, permissions, created_at, updated_at)
		VALUES ($1, $2, $3, $4, FALSE, FALSE, $5, NOW(), NOW())`,
		id, orgID, "Orphan "+suffix, "orphan-"+suffix, pq.Array(perms),
	)
	if err != nil {
		t.Fatalf("seedRoleWithPermissions: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, id)
	})
	return id
}

// readMigration returns the text of the one migration file matching pattern.
// It reads the COMMITTED file rather than restating its SQL here: a copy in a
// test is a second place to forget, and a data migration whose test asserts
// against a transcription proves nothing about the file that will actually run.
func readMigration(t *testing.T, pattern string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("..", "..", "migrations", pattern))
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly one migration matching %s, found %d: %v", pattern, len(matches), matches)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read %s: %v", matches[0], err)
	}
	return string(b)
}

// TestOrphanPerformanceManagePermissionIsRemoved covers the second half of a
// live 400: role editing was broken for every role migration 140 touched.
//
// Migration 140 appended 'performance.manage' to each role carrying
// 'pagespeed.manage'. No constant ever held that value — permissions.PerformanceManage
// is still "pagespeed.manage" — so it never entered permissions.AllPermissions,
// and validateRolePermissions rejects anything outside that set. The roles UI
// hands the stored array straight back on save, so the API refuses an array it
// issued itself: `unknown permission: performance.manage`, HTTP 400.
//
// The 400-reproduction half of this test retired with role editing itself
// (batch 4 removed UpdateRoleHandler and the validator). What remains is the
// data-migration proof: seed the post-140 row, apply the committed migration
// file from disk, and assert the orphan is gone with every neighbour intact.
func TestOrphanPerformanceManagePermissionIsRemoved(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	ctx := t.Context()

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })

	// Exactly the shape migration 140 left behind: the durable identifier the
	// code authorises on, plus the orphan it appended.
	roleID := seedRoleWithPermissions(t, db, org, []string{
		"analytics.view",
		string(permissions.PerformanceManage), // "pagespeed.manage"
		"performance.manage",
	})

	// 2. Apply the committed migration.
	sqlText := readMigration(t, "*_drop_orphan_performance_manage_permission.sql")
	if !strings.Contains(sqlText, "array_remove") {
		t.Fatalf("migration does not use array_remove; it reads:\n%s", sqlText)
	}
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("migration failed to apply: %v", err)
	}

	// 3. The orphan is gone and nothing else moved. array_remove strips every
	//    occurrence of one element and leaves the rest in order — asserting the
	//    survivors is what separates "removed the orphan" from "cleared the array",
	//    which would revoke real capabilities and still make step 4 pass.
	role, err := db.GetOrganizationRoleForOrg(ctx, org, roleID)
	if err != nil || role == nil {
		t.Fatalf("GetOrganizationRoleForOrg after migration: role=%v err=%v", role, err)
	}
	got := role.Permissions
	for _, p := range got {
		if p == "performance.manage" {
			t.Errorf("permissions still carry the orphan after the migration: %v", got)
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

	// 5. Idempotent: a re-run must be a no-op, not a second edit.
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("migration is not re-runnable: %v", err)
	}
	again, err := db.GetOrganizationRoleForOrg(ctx, org, roleID)
	if err != nil || again == nil || len(again.Permissions) != len(want) {
		t.Errorf("re-running the migration changed the row: %v (err=%v)", again, err)
	}
}
