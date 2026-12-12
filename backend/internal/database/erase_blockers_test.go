package database_test

// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry): ListSoleOwnerTeams
// mirrors ciphera-id's GetSoleOwnerOrganizationsForUser, adapted to Pulse's
// role_id → organization_roles.slug model. DB-backed; self-skips without
// TEST_DATABASE_URL (dbtesting.OpenDB).

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestListSoleOwnerTeamsAloneOwnerRequiresDeleteWorkspace(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	teams, err := db.ListSoleOwnerTeams(ctx, owner)
	if err != nil {
		t.Fatalf("ListSoleOwnerTeams: %v", err)
	}
	if len(teams) != 1 {
		t.Fatalf("teams = %d, want 1", len(teams))
	}
	got := teams[0]
	if got.ID != org {
		t.Errorf("ID = %q, want %q", got.ID, org)
	}
	// Alone in the team: no admin to promote, so the caller must answer
	// "delete_workspace" (computed one layer up, in internal/api).
	if got.OtherAdmins != 0 {
		t.Errorf("OtherAdmins = %d, want 0", got.OtherAdmins)
	}
	if got.PromotableAdmins == nil || len(got.PromotableAdmins) != 0 {
		t.Errorf("PromotableAdmins = %#v, want a non-nil empty slice", got.PromotableAdmins)
	}
	if got.MemberCount != 1 {
		t.Errorf("MemberCount = %d, want 1", got.MemberCount)
	}
}

func TestListSoleOwnerTeamsWithAnotherAdminRequiresTransferOwnership(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	teams, err := db.ListSoleOwnerTeams(ctx, owner)
	if err != nil {
		t.Fatalf("ListSoleOwnerTeams: %v", err)
	}
	if len(teams) != 1 {
		t.Fatalf("teams = %d, want 1", len(teams))
	}
	got := teams[0]
	if got.OtherAdmins != 1 {
		t.Fatalf("OtherAdmins = %d, want 1", got.OtherAdmins)
	}
	// Same predicate as OtherAdmins on purpose (see the method's doc comment)
	// — the count and the list must never disagree.
	if len(got.PromotableAdmins) != 1 || got.PromotableAdmins[0] != admin {
		t.Errorf("PromotableAdmins = %v, want [%s]", got.PromotableAdmins, admin)
	}
	if got.MemberCount != 2 {
		t.Errorf("MemberCount = %d, want 2", got.MemberCount)
	}
}

// Another OWNER already has full authority, so this user leaving orphans
// nothing — the row must not appear at all, not appear with OtherAdmins=0.
func TestListSoleOwnerTeamsWithAnotherOwnerIsNotListed(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	teams, err := db.ListSoleOwnerTeams(ctx, owner)
	if err != nil {
		t.Fatalf("ListSoleOwnerTeams: %v", err)
	}
	if len(teams) != 0 {
		t.Fatalf("teams = %d, want 0 — another owner already has full authority", len(teams))
	}
}

// A member (or admin) who is NOT themselves an owner never blocks their own
// erasure on this team, regardless of who else is in it.
func TestListSoleOwnerTeamsMemberRoleIsNotListed(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	member := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	teams, err := db.ListSoleOwnerTeams(ctx, member)
	if err != nil {
		t.Fatalf("ListSoleOwnerTeams: %v", err)
	}
	if len(teams) != 0 {
		t.Fatalf("teams = %d, want 0 — this person does not own the team", len(teams))
	}
}

// A team Pulse has already destroyed must never block the erase that is
// still cleaning it up. PULSE-94 Phase 7: a deleted team's membership row is
// gone outright (migration 200's foreign key), not tombstoned — this deletes
// the organization row directly rather than writing to the table Phase 7
// drops.
func TestListSoleOwnerTeamsExcludesADeletedTeam(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	if _, err := db.DeleteOrganizationRow(ctx, org); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	teams, err := db.ListSoleOwnerTeams(ctx, owner)
	if err != nil {
		t.Fatalf("ListSoleOwnerTeams: %v", err)
	}
	if len(teams) != 0 {
		t.Fatalf("teams = %d, want 0 — a deleted team must not block an erase", len(teams))
	}
}

// dbtesting.SeedOrg always names its row "Test Org" — proves the name/slug
// come from Pulse's copy, not fabricated.
func TestListSoleOwnerTeamsNameFromTheCopy(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	teams, err := db.ListSoleOwnerTeams(ctx, owner)
	if err != nil {
		t.Fatalf("ListSoleOwnerTeams: %v", err)
	}
	if len(teams) != 1 || teams[0].Name != "Test Org" {
		t.Fatalf("teams = %+v, want one team named %q", teams, "Test Org")
	}
}

// 🔴 PULSE-94 Phase 7: TestListSoleOwnerTeamsEmptyWhenCopyMissing used to sit
// here, proving ListSoleOwnerTeams read name/slug as empty strings for a
// member row the Phase 1 poller had not yet copied an organizations row for.
// That state is no longer reachable at all: migration 200 gave
// organization_members a foreign key to organizations, so a member row
// cannot exist without one (attempting to seed this fixture now fails with a
// foreign key violation, which is the correct behaviour — see
// TestOrganizationMembersForeignKeyRefusesAnOrgWithNoRow,
// members_tombstone_test.go). ListSoleOwnerTeams' own LEFT JOIN to
// organizations is unchanged and still correct defensively; it simply has no
// live path left to exercise this branch through.
