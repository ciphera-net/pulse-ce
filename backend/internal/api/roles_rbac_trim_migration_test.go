package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/lib/pq"
)

// TestRbacTrimMigration proves migration 156 against the committed file: the
// seven never-checked permission strings leave every stored role array with
// their neighbours intact, and the dead organization_invitations table is
// dropped when present. Unlike 152/153/155 there is no ordering half to prove
// — the validator that made ordering matter retired with role editing in this
// same release — so this is a pure data-migration proof.
func TestRbacTrimMigration(t *testing.T) {
	db := dbtesting.OpenDB(t)

	// Precondition: the constants are gone from the catalogue.
	for _, p := range permissions.AllPermissions {
		for _, dead := range []string{"sites.view", "analytics.view", "quarantine.view", "team.view", "team.invite", "team.manage", "org.delete"} {
			if string(p) == dead {
				t.Fatalf("%s is still in permissions.AllPermissions; this test asserts the state AFTER the constants are removed", dead)
			}
		}
	}

	org := dbtesting.SeedOrg(t, db)
	roleID := seedRoleWithPermissions(t, db, org, []string{
		"sites.view", "analytics.export", "team.manage", "quarantine.manage", "org.delete",
	})
	// The production viewer builtin carries EXACTLY two of the seven, so the
	// strip's rebuild subquery returns no rows for it and only the
	// COALESCE(..., '{}') stands between the UPDATE and a NOT NULL violation —
	// which, in the initContainer's single transaction, would abort the whole
	// migration and wedge the rollout. This fixture is that row.
	viewerID := seedRoleWithPermissions(t, db, org, []string{"sites.view", "analytics.view"})

	// A stand-in for the dead table so the DROP has something to prove. IF NOT
	// EXISTS because a prod-restored database genuinely has it.
	if _, err := db.DB().Exec(`CREATE TABLE IF NOT EXISTS organization_invitations (id uuid PRIMARY KEY)`); err != nil {
		t.Fatalf("create stand-in table: %v", err)
	}

	sqlText := readMigration(t, "*_rbac_trim.sql")
	if !strings.Contains(sqlText, "organization_invitations") {
		t.Fatalf("migration does not drop organization_invitations; it reads:\n%s", sqlText)
	}
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("migration failed to apply: %v", err)
	}

	// The five-string array kept exactly its two survivors, in order.
	var got []string
	if err := db.DB().QueryRow(`SELECT permissions FROM organization_roles WHERE id = $1`, roleID).Scan(pq.Array(&got)); err != nil {
		t.Fatalf("read role array: %v", err)
	}
	want := []string{"analytics.export", "quarantine.manage"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("permissions after migration = %v, want %v", got, want)
	}

	// The viewer-shaped row survived as a NON-NULL EMPTY array: the column is
	// TEXT[] NOT NULL, so a NULL here means the COALESCE guard is gone and the
	// real migration would have aborted on every production viewer role.
	var viewerPerms []string
	if err := db.DB().QueryRow(`SELECT permissions FROM organization_roles WHERE id = $1`, viewerID).Scan(pq.Array(&viewerPerms)); err != nil {
		t.Fatalf("read viewer-shaped row: %v", err)
	}
	if viewerPerms == nil {
		t.Fatalf("viewer-shaped row's permissions scanned as NULL; want a non-NULL empty array")
	}
	if len(viewerPerms) != 0 {
		t.Fatalf("viewer-shaped row kept %v; want an empty array (all its permissions were in the stripped set)", viewerPerms)
	}

	// The table is gone.
	var exists bool
	if err := db.DB().QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'organization_invitations')`).Scan(&exists); err != nil {
		t.Fatalf("table existence check: %v", err)
	}
	if exists {
		t.Fatalf("organization_invitations survived the migration")
	}

	// Idempotent: a re-run changes nothing and does not error.
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("re-run failed: %v", err)
	}
}
