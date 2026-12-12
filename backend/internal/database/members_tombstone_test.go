package database_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PULSE-58, and PULSE-94 Phase 7. A membership row must never outlive its
// organization or its person. Before Phase 7 that was an app-layer promise
// (deleted_organizations, migration 162 — a writer that forgot to check it
// could re-create a member row 28 s after its org's tombstone, measured in
// production 25-09-2026) kept by every writer capable of self-healing a
// membership from a stale claim. Phase 7 deletes every one of those writers
// and replaces the organization half of the promise with migration 200's
// foreign key (organization_members.organization_id → organizations(id) ON
// DELETE CASCADE): a member row for a team with no row is now a
// PostgreSQL guarantee, not an app-layer check to get right. The person half
// (deleted_users) is unchanged — a real tombstone table, still consulted by
// GetOrgMemberRoleSlug, IsOrgMember and GetTeamMembership.
//
// DB-backed; selected in CI by the TestMembershipTombstone prefix in
// .woodpecker/test.yml, and self-skips without TEST_DATABASE_URL.

func countMembers(t *testing.T, db *database.Client, orgID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM organization_members WHERE organization_id = $1`, orgID).Scan(&n); err != nil {
		t.Fatalf("count members: %v", err)
	}
	return n
}

func countRoles(t *testing.T, db *database.Client, orgID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM organization_roles WHERE organization_id = $1`, orgID).Scan(&n); err != nil {
		t.Fatalf("count roles: %v", err)
	}
	return n
}

func tombstoneUser(t *testing.T, db *database.Client, userID string) {
	t.Helper()
	if _, err := db.TombstoneUser(context.Background(), userID); err != nil {
		t.Fatalf("tombstone user: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, userID) })
}

func cleanupOrg(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, orgID)
	})
}

// TestOrganizationMembersForeignKeyRefusesAnOrgWithNoRow pins migration 200's
// replacement for the deleted tombstone: an INSERT into organization_members
// naming an organization_id with no row in organizations fails outright
// (a foreign key violation), and one naming a real team's id succeeds.
func TestOrganizationMembersForeignKeyRefusesAnOrgWithNoRow(t *testing.T) {
	db := dbtesting.OpenDB(t)

	live := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, live)
	dbtesting.SeedOrgMember(t, db, live, "owner")
	if n := countMembers(t, db, live); n != 1 {
		t.Fatalf("live org: %d member rows, want 1", n)
	}

	noSuchOrg := "00000000-0000-4000-8000-000000000000"
	_, err := db.DB().Exec(`
		INSERT INTO organization_members (organization_id, user_id, role_id, joined_at)
		VALUES ($1, gen_random_uuid(), gen_random_uuid(), NOW())`, noSuchOrg)
	if err == nil {
		t.Fatal("insert for a nonexistent organization succeeded, want a foreign key violation")
	}
}

// TestOrganizationRolesForeignKeyRefusesAnOrgWithNoRow is the same guarantee
// for organization_roles, the other half of migration 200.
func TestOrganizationRolesForeignKeyRefusesAnOrgWithNoRow(t *testing.T) {
	db := dbtesting.OpenDB(t)

	noSuchOrg := "00000000-0000-4000-8000-000000000001"
	_, err := db.DB().Exec(`
		INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions, created_at, updated_at)
		VALUES (gen_random_uuid(), $1, 'Owner', 'owner', TRUE, '{}', NOW(), NOW())`, noSuchOrg)
	if err == nil {
		t.Fatal("insert for a nonexistent organization succeeded, want a foreign key violation")
	}
}

// TestMembershipTombstone_DeletingTheOrganizationCascadesItsMembersAndRoles
// pins the cascade DeleteTeamCascade's final statement (team_delete.go)
// relies on: deleting the organizations row removes every member and role
// row that named it, with no separate cleanup statement required.
func TestMembershipTombstone_DeletingTheOrganizationCascadesItsMembersAndRoles(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMember(t, db, org, "owner")
	dbtesting.SeedOrgMember(t, db, org, "member")
	if n := countMembers(t, db, org); n != 2 {
		t.Fatalf("before delete: %d member rows, want 2", n)
	}
	if n := countRoles(t, db, org); n != 3 {
		t.Fatalf("before delete: %d role rows, want 3", n)
	}

	if _, err := db.DeleteOrganizationRow(ctx, org); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	if n := countMembers(t, db, org); n != 0 {
		t.Errorf("after delete: %d member rows survived, want 0", n)
	}
	if n := countRoles(t, db, org); n != 0 {
		t.Errorf("after delete: %d role rows survived, want 0", n)
	}
}

// The readers that turned a leftover row into an email and an Iris recipient
// set (PULSE-58): a deleted team must not count as a team. Before Phase 7 the
// rows here had to be seeded BEFORE a separate tombstone insert, to reach the
// leftover state a mid-cascade caller could observe; migration 200's foreign
// key makes that state unreachable, so this now deletes the organization row
// outright and checks the same readers see nothing left to find.
func TestMembershipTombstone_ReadersSkipADeletedOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	live := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, live)
	dbtesting.SeedOrgMember(t, db, live, "owner")

	dead := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, dead)
	dbtesting.SeedOrgMember(t, db, dead, "owner")
	dbtesting.SeedOrgMember(t, db, dead, "member")

	all := database.BroadcastOrgScope{All: true}
	before, err := db.CountBroadcastAudience(ctx, all, nil)
	if err != nil {
		t.Fatalf("audience before: %v", err)
	}

	if _, err := db.DeleteOrganizationRow(ctx, dead); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	ids, err := db.ListActiveOrganizationIDs(ctx)
	if err != nil {
		t.Fatalf("list active orgs: %v", err)
	}
	if !slices.Contains(ids, live) {
		t.Errorf("live org missing from ListActiveOrganizationIDs")
	}
	if slices.Contains(ids, dead) {
		t.Errorf("deleted org still listed by ListActiveOrganizationIDs (the Iris sweep would re-push it)")
	}

	// The lookup behind the site-less nudge answers for one workspace: the live one lists its owner, and a
	// deleted one is no workspace at all.
	owners, err := db.ListSiteLessOrgOwners(ctx, live)
	if err != nil {
		t.Fatalf("list site-less owners: %v", err)
	}
	if len(owners) == 0 {
		t.Errorf("live site-less org missing from the nudge lookup")
	}
	if _, err := db.ListSiteLessOrgOwners(ctx, dead); !errors.Is(err, database.ErrNoSuchWorkspace) {
		t.Errorf("deleted org offered to the site-less nudge (err = %v, want ErrNoSuchWorkspace; it emailed 'add a site' for it)", err)
	}

	after, err := db.CountBroadcastAudience(ctx, all, nil)
	if err != nil {
		t.Fatalf("audience after: %v", err)
	}
	if got := before.Organizations - after.Organizations; got != 1 {
		t.Errorf("'everyone' dropped %d organizations after the delete, want 1", got)
	}
	if got := before.Recipients - after.Recipients; got != 2 {
		t.Errorf("'everyone' dropped %d recipients after the delete, want the deleted org's 2", got)
	}

	// Named explicitly, an organization with no row contributes nothing — the
	// send's ANY() comparison simply never matches a row that does not exist.
	named, err := db.CountBroadcastAudience(ctx, database.BroadcastOrgScope{IDs: []string{dead}}, nil)
	if err != nil {
		t.Fatalf("audience named: %v", err)
	}
	if named.Organizations != 0 || named.Recipients != 0 {
		t.Errorf("explicitly named DELETED org counted as %d orgs / %d recipients, want 0 / 0", named.Organizations, named.Recipients)
	}
}

// GetOrgMemberRoleSlug is requireOrgMembership's own lookup — the single
// authorisation gate every Phase 5 session route (GET/PUT/DELETE the org,
// members, members/:userId, leave, and all four invite-link routes) is built
// on. A deleted team's member rows are gone with it (migration 200's foreign
// key), so this now deletes the organization row outright rather than
// tombstoning a still-present member row.
func TestMembershipTombstone_GetOrgMemberRoleSlugSkipsADeletedOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	live := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, live)
	liveUser := dbtesting.SeedOrgMember(t, db, live, "owner")
	if slug, exists, err := db.GetOrgMemberRoleSlug(ctx, live, liveUser); err != nil || !exists || slug != "owner" {
		t.Fatalf("live org: slug=%q exists=%v err=%v, want owner/true/nil", slug, exists, err)
	}

	dead := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, dead)
	deadUser := dbtesting.SeedOrgMember(t, db, dead, "owner")
	if _, err := db.DeleteOrganizationRow(ctx, dead); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	if slug, exists, err := db.GetOrgMemberRoleSlug(ctx, dead, deadUser); err != nil || exists {
		t.Errorf("deleted org: slug=%q exists=%v err=%v, want exists=false", slug, exists, err)
	}
}

// Same lookup, the erasure axis — the org is deliberately live, so only the
// USER tombstone can be doing the work, matching IsOrgMember's own guard.
// Unchanged by Phase 7: deleted_users stays a real tombstone table.
func TestMembershipTombstone_GetOrgMemberRoleSlugSkipsErasedUser(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	erasedUser := dbtesting.SeedOrgMember(t, db, org, "member")
	tombstoneUser(t, db, erasedUser)

	if slug, exists, err := db.GetOrgMemberRoleSlug(ctx, org, erasedUser); err != nil || exists {
		t.Errorf("erased user: slug=%q exists=%v err=%v, want exists=false", slug, exists, err)
	}
}
