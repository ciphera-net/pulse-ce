package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestCustomRolesAreDropped proves migration 157 against the committed file,
// in the 152/153/155/156 shape. Two halves:
//
//  1. The GUARD: a custom role still held by a member must abort the whole
//     migration with the NAMED error — not a raw FK message. The name is the
//     point: a raw FK error would also stop the delete, but it wedges the
//     initContainer with text that says nothing about what to decide. Asserting
//     the message is what makes the guard itself mutation-testable.
//  2. The DELETE: a clean custom role goes (its site grant cascades, per 105)
//     and the builtin roles are untouched — which is what separates "dropped
//     the custom roles" from "dropped the wrong predicate".
func TestCustomRolesAreDropped(t *testing.T) {
	db := dbtesting.OpenDB(t)

	// 157 is a GLOBAL delete — it sees every custom role in the database, not
	// just this test's. A shared dev DB accumulates residue from other tests
	// (a key-bound custom role aborted this very test's first run), so make
	// the world deterministic before seeding: unbind and remove every
	// pre-existing custom role. CI's fresh DB makes this a no-op.
	for _, stmt := range []string{
		`DELETE FROM api_keys WHERE role_id IN (SELECT id FROM organization_roles WHERE NOT is_builtin)`,
		`DELETE FROM organization_members WHERE role_id IN (SELECT id FROM organization_roles WHERE NOT is_builtin)`,
		`DELETE FROM organization_roles WHERE NOT is_builtin`,
	} {
		if _, err := db.DB().Exec(stmt); err != nil {
			t.Fatalf("pre-clean custom-role residue: %v", err)
		}
	}

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	// Builtins are seeded lazily in production (first member sync); seed them
	// here so the builtins-intact assertion below counts 3, not a vacuous 0.
	dbtesting.SeedBuiltinRoles(t, db, org)

	// A clean custom role with a site grant — the thing 157 exists to remove.
	cleanRole := seedRoleWithPermissions(t, db, org, []string{"analytics.view"})
	if _, err := db.DB().Exec(`UPDATE organization_roles SET site_scoped = TRUE WHERE id = $1`, cleanRole); err != nil {
		t.Fatalf("mark site_scoped: %v", err)
	}
	if err := db.AddSiteGrant(t.Context(), cleanRole, org, site.ID); err != nil {
		t.Fatalf("AddSiteGrant: %v", err)
	}

	// A custom role HELD BY A MEMBER — the state the guard exists for.
	// (Seeded directly: dbtesting.SeedOrgMember still writes the pre-104
	// `role` slug column and fails against the current schema.)
	heldRole := seedRoleWithPermissions(t, db, org, []string{"analytics.view"})
	member := "00000000-0000-4000-8000-" + heldRole[24:]
	if _, err := db.DB().Exec(`INSERT INTO organization_members (user_id, organization_id, role_id) VALUES ($1, $2, $3)`, member, org, heldRole); err != nil {
		t.Fatalf("seed member on custom role: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE user_id = $1 AND organization_id = $2`, member, org)
	})

	var builtinsBefore int
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_roles WHERE organization_id = $1 AND is_builtin`, org).Scan(&builtinsBefore); err != nil {
		t.Fatalf("count builtins: %v", err)
	}

	sqlText := readMigration(t, "*_drop_custom_roles.sql")

	// 1. Guard: the held role aborts with the named message.
	_, err := db.DB().Exec(sqlText)
	if err == nil {
		t.Fatalf("migration succeeded with a member-held custom role present; the guard is gone")
	}
	if !strings.Contains(err.Error(), "custom roles still held") {
		t.Fatalf("expected the NAMED guard error, got the raw failure: %v", err)
	}

	// Nothing was deleted on the failed pass — the guard runs before the DELETE
	// and the failed statement rolls back atomically.
	var stillThere int
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_roles WHERE id IN ($1, $2)`, cleanRole, heldRole).Scan(&stillThere); err != nil {
		t.Fatalf("recount: %v", err)
	}
	if stillThere != 2 {
		t.Fatalf("a failed guard pass deleted rows: %d of 2 remain", stillThere)
	}

	// 2. Release the member (back to a builtin), apply again: custom roles go,
	// the grant cascades, builtins survive.
	if _, err := db.DB().Exec(`UPDATE organization_members SET role_id = (SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'member' AND is_builtin) WHERE user_id = $2 AND organization_id = $3`, org, member, org); err != nil {
		t.Fatalf("release member: %v", err)
	}
	if _, err := db.DB().Exec(sqlText); err != nil {
		t.Fatalf("migration failed on the clean state: %v", err)
	}

	var customLeft, grantsLeft, builtinsAfter int
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_roles WHERE organization_id = $1 AND NOT is_builtin`, org).Scan(&customLeft); err != nil {
		t.Fatalf("count custom: %v", err)
	}
	if err := db.DB().QueryRow(`SELECT count(*) FROM role_site_grants WHERE role_id = $1`, cleanRole).Scan(&grantsLeft); err != nil {
		t.Fatalf("count grants: %v", err)
	}
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_roles WHERE organization_id = $1 AND is_builtin`, org).Scan(&builtinsAfter); err != nil {
		t.Fatalf("count builtins after: %v", err)
	}
	if customLeft != 0 {
		t.Fatalf("%d custom roles survived the migration", customLeft)
	}
	if grantsLeft != 0 {
		t.Fatalf("the site grant did not cascade with its role")
	}
	if builtinsAfter != builtinsBefore {
		t.Fatalf("builtin roles changed: %d -> %d — the delete lost its is_builtin predicate", builtinsBefore, builtinsAfter)
	}
}
