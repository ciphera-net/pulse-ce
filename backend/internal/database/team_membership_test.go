package database_test

// PULSE-89 (§7 Phase 2): GetTeamMembership is ResolveTeam's single membership
// check, and ListUserTeams is GET /api/v1/me's data. DB-backed; selected in
// CI by the TestGetTeamMembership / TestListUserTeams prefixes in
// .woodpecker/test.yml, and self-skip without TEST_DATABASE_URL
// (dbtesting.OpenDB). Reuses the cleanup/tombstone helpers from
// members_tombstone_test.go — same package, same fixtures.

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestGetTeamMembership_found(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	user := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	roleID, slug, found, err := db.GetTeamMembership(ctx, org, user)
	if err != nil {
		t.Fatalf("GetTeamMembership: %v", err)
	}
	if !found {
		t.Fatal("found = false, want true for a real membership")
	}
	if slug != "admin" {
		t.Errorf("slug = %q, want %q", slug, "admin")
	}
	if roleID == "" {
		t.Error("roleID is empty, want the admin role's uuid")
	}

	// The role_id it returned must be the SAME uuid organization_roles holds
	// for this org/slug — RequirePermission's Path 1 trusts it directly.
	var want string
	if err := db.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`, org, "admin",
	).Scan(&want); err != nil {
		t.Fatalf("read role id: %v", err)
	}
	if roleID != want {
		t.Errorf("roleID = %q, want %q", roleID, want)
	}
}

func TestGetTeamMembership_noRow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)

	_, _, found, err := db.GetTeamMembership(ctx, org, uuid.New().String())
	if err != nil {
		t.Fatalf("GetTeamMembership: %v", err)
	}
	if found {
		t.Error("found = true for a user who was never a member")
	}
}

// TestGetTeamMembership_excludesADeletedOrganization pins migration 200's
// foreign key: deleting the organizations row cascades the membership row
// away with it, so GetTeamMembership simply finds nothing — and, since only
// the TEAM was deleted, not the person, MembershipRefusal (ResolveTeam's next
// question) says nil: a plain NOT_A_MEMBER, not ACCOUNT_DELETED. PULSE-94
// Phase 7 deleted TEAM_DELETED as a distinguishable outcome along with
// deleted_organizations — see team_resolution.go.
func TestGetTeamMembership_excludesADeletedOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	user := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	if _, err := db.DeleteOrganizationRow(ctx, org); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	_, _, found, err := db.GetTeamMembership(ctx, org, user)
	if err != nil {
		t.Fatalf("GetTeamMembership: %v", err)
	}
	if found {
		t.Error("found = true for a membership row in a deleted organization")
	}

	if refusal := db.MembershipRefusal(ctx, user); refusal != nil {
		t.Errorf("MembershipRefusal = %v, want nil (only the team was deleted, not the person)", refusal)
	}
}

func TestGetTeamMembership_excludesErasedUser(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	erased := uuid.New().String()
	_ = dbtesting.SeedOrgMemberAs(t, db, org, erased, "member")

	tombstoneUser(t, db, erased)

	_, _, found, err := db.GetTeamMembership(ctx, org, erased)
	if err != nil {
		t.Fatalf("GetTeamMembership: %v", err)
	}
	if found {
		t.Error("found = true for an erased user's membership row")
	}
	if refusal := db.MembershipRefusal(ctx, erased); refusal != database.ErrUserErased {
		t.Errorf("MembershipRefusal = %v, want ErrUserErased", refusal)
	}
}

// TestMembershipRefusal_notErased is the other answer a GetTeamMembership
// miss can mean: a plain "never joined" (or, since Phase 7, "team deleted"
// too — the two are indistinguishable now), which ResolveTeam reads as
// NOT_A_MEMBER.
func TestMembershipRefusal_notErased(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	if refusal := db.MembershipRefusal(ctx, uuid.New().String()); refusal != nil {
		t.Errorf("MembershipRefusal = %v, want nil for a never-erased user", refusal)
	}
}

func TestListUserTeams_order(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	user := uuid.New().String()

	// A: joined first, never touched — the oldest join, no activity.
	orgA := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, orgA)
	dbtesting.SeedOrgMemberAs(t, db, orgA, user, "member")

	// B: joined second, touched — must sort AHEAD of A despite joining later.
	orgB := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, orgB)
	dbtesting.SeedOrgMemberAs(t, db, orgB, user, "member")
	if err := db.TouchOrgMemberLastActive(ctx, orgB, user); err != nil {
		t.Fatalf("touch: %v", err)
	}

	teams, err := db.ListUserTeams(ctx, user)
	if err != nil {
		t.Fatalf("ListUserTeams: %v", err)
	}
	if len(teams) != 2 {
		t.Fatalf("len(teams) = %d, want 2", len(teams))
	}
	if teams[0].OrganizationID != orgB {
		t.Errorf("teams[0] = %s, want the touched org %s first (last_active_at DESC NULLS LAST)", teams[0].OrganizationID, orgB)
	}
	if teams[1].OrganizationID != orgA {
		t.Errorf("teams[1] = %s, want the untouched org %s last", teams[1].OrganizationID, orgA)
	}
	if teams[0].LastActiveAt == nil {
		t.Error("touched team's LastActiveAt is nil")
	}
	if teams[1].LastActiveAt != nil {
		t.Errorf("untouched team's LastActiveAt = %v, want nil", teams[1].LastActiveAt)
	}
}

// TestListUserTeams_excludesADeletedOrganization is the ListUserTeams half of
// TestGetTeamMembership_excludesADeletedOrganization: deleting the
// organizations row takes the membership row with it (migration 200), so the
// dead team simply cannot appear.
func TestListUserTeams_excludesADeletedOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	user := uuid.New().String()

	live := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, live)
	dbtesting.SeedOrgMemberAs(t, db, live, user, "member")

	dead := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, dead)
	dbtesting.SeedOrgMemberAs(t, db, dead, user, "member")
	if _, err := db.DeleteOrganizationRow(ctx, dead); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	teams, err := db.ListUserTeams(ctx, user)
	if err != nil {
		t.Fatalf("ListUserTeams: %v", err)
	}
	if len(teams) != 1 || teams[0].OrganizationID != live {
		t.Errorf("teams = %+v, want exactly the live org", teams)
	}
}

func TestListUserTeams_emptyIsAnEmptySliceNotNil(t *testing.T) {
	db := dbtesting.OpenDB(t)
	teams, err := db.ListUserTeams(context.Background(), uuid.New().String())
	if err != nil {
		t.Fatalf("ListUserTeams: %v", err)
	}
	if teams == nil {
		t.Fatal("ListUserTeams returned nil, want a non-nil empty slice (the /me response must serialise [] not null)")
	}
	if len(teams) != 0 {
		t.Errorf("len(teams) = %d, want 0", len(teams))
	}
}
