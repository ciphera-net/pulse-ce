package database_test

// R34: ChangeMemberRoleGuarded, the guarded role change behind PUT
// /api/v1/organizations/:id/members/:userId/role. DB-backed; self-skips
// without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/database/member-role-change.txt.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func roleIDBySlug(t *testing.T, db *database.Client, orgID, slug string) string {
	t.Helper()
	var id string
	if err := db.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = $2`, orgID, slug,
	).Scan(&id); err != nil {
		t.Fatalf("role %q of %s: %v", slug, orgID, err)
	}
	return id
}

// roleChangeTeam is a team with its three built-ins, an owner and one member.
func roleChangeTeam(t *testing.T, db *database.Client) (org, owner, target string) {
	t.Helper()
	org = dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	owner = dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	target = dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")
	return org, owner, target
}

func TestChangeMemberRoleGuarded_PromotesAndDemotes(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, target := roleChangeTeam(t, db)
	adminRole := roleIDBySlug(t, db, org, "admin")
	memberRole := roleIDBySlug(t, db, org, "member")

	up, err := db.ChangeMemberRoleGuarded(ctx, org, owner, target, adminRole)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if !up.Changed || up.FromRole != "member" || up.ToRole != "admin" {
		t.Errorf("promote = %+v, want a change from member to admin", up)
	}
	if !slices.Contains(up.ToPermissions, "integrations.manage") {
		t.Errorf("admin's permissions %v lack integrations.manage", up.ToPermissions)
	}
	if up.Member.OrganizationID != org || up.Member.UserID != target || up.Member.Role != "admin" {
		t.Errorf("promoted member = %+v, want %s in %s as admin", up.Member, target, org)
	}
	if got := ownerRoleSlug(t, db, org, target); got != "admin" {
		t.Errorf("stored role after promotion = %q, want admin", got)
	}

	down, err := db.ChangeMemberRoleGuarded(ctx, org, owner, target, memberRole)
	if err != nil {
		t.Fatalf("demote: %v", err)
	}
	if !down.Changed || down.FromRole != "admin" || down.ToRole != "member" || down.Member.Role != "member" {
		t.Errorf("demote = %+v, want a change from admin to member", down)
	}
	if slices.Contains(down.ToPermissions, "integrations.manage") {
		t.Errorf("member's permissions %v hold integrations.manage", down.ToPermissions)
	}
	if got := ownerRoleSlug(t, db, org, target); got != "member" {
		t.Errorf("stored role after demotion = %q, want member", got)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Errorf("owner count = %d, want 1", n)
	}

	// The answer is the members list's own row for the person.
	list, err := db.ListOrgMembersRoute(ctx, org)
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	found := false
	for _, m := range list {
		if m.UserID != target {
			continue
		}
		found = true
		if m.OrganizationID != down.Member.OrganizationID || m.Role != down.Member.Role ||
			!m.JoinedAt.Equal(down.Member.JoinedAt) || (m.LastActiveAt == nil) != (down.Member.LastActiveAt == nil) {
			t.Errorf("list row %+v differs from the change's answer %+v", m, down.Member)
		}
	}
	if !found {
		t.Fatal("the changed member is missing from the members list")
	}
}

func TestChangeMemberRoleGuarded_SameRoleIsANoOp(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, target := roleChangeTeam(t, db)

	got, err := db.ChangeMemberRoleGuarded(context.Background(), org, owner, target, roleIDBySlug(t, db, org, "member"))
	if err != nil {
		t.Fatalf("same role: %v", err)
	}
	if got.Changed || got.FromRole != "member" || got.ToRole != "member" || got.Member.Role != "member" {
		t.Errorf("same role = %+v, want an unchanged member", got)
	}
}

// Upper-case ids are the same ids: they must not read as "not a member".
func TestChangeMemberRoleGuarded_AcceptsNonCanonicalIDs(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, target := roleChangeTeam(t, db)

	got, err := db.ChangeMemberRoleGuarded(context.Background(), org,
		strings.ToUpper(owner), strings.ToUpper(target), strings.ToUpper(roleIDBySlug(t, db, org, "admin")))
	if err != nil {
		t.Fatalf("upper-case ids: %v", err)
	}
	if !got.Changed || got.Member.Role != "admin" {
		t.Errorf("upper-case ids = %+v, want a change to admin", got)
	}
}

func TestChangeMemberRoleGuarded_RefusesTheOwnersRow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, _ := roleChangeTeam(t, db)

	_, err := db.ChangeMemberRoleGuarded(context.Background(), org, owner, owner, roleIDBySlug(t, db, org, "admin"))
	if !errors.Is(err, database.ErrTargetIsOwner) {
		t.Fatalf("err = %v, want ErrTargetIsOwner", err)
	}
	if got := ownerRoleSlug(t, db, org, owner); got != "owner" {
		t.Errorf("owner's role = %q after a refused change, want owner", got)
	}
}

func TestChangeMemberRoleGuarded_RefusesACallerWhoIsNotTheOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, _, target := roleChangeTeam(t, db)
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	_, err := db.ChangeMemberRoleGuarded(context.Background(), org, admin, target, roleIDBySlug(t, db, org, "admin"))
	if !errors.Is(err, database.ErrCallerNotOwner) {
		t.Fatalf("err = %v, want ErrCallerNotOwner", err)
	}
	if got := ownerRoleSlug(t, db, org, target); got != "member" {
		t.Errorf("target's role = %q after a refused change, want member", got)
	}
}

func TestChangeMemberRoleGuarded_RefusesATargetWhoIsNotAMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, _ := roleChangeTeam(t, db)

	_, err := db.ChangeMemberRoleGuarded(context.Background(), org, owner, uuid.New().String(), roleIDBySlug(t, db, org, "admin"))
	if !errors.Is(err, database.ErrTargetNotMember) {
		t.Fatalf("err = %v, want ErrTargetNotMember", err)
	}
}

// Only this team's built-in admin and member: never the owner role, another
// team's role or an id that names no role.
func TestChangeMemberRoleGuarded_RefusesRolesThatAreNotAdminOrMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, target := roleChangeTeam(t, db)

	other := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, other)
	dbtesting.SeedBuiltinRoles(t, db, other)

	for name, roleID := range map[string]string{
		"owner role":          roleIDBySlug(t, db, org, "owner"),
		"another team's role": roleIDBySlug(t, db, other, "admin"),
		"no such role":        uuid.New().String(),
		"not a uuid":          "admin",
	} {
		_, err := db.ChangeMemberRoleGuarded(context.Background(), org, owner, target, roleID)
		if !errors.Is(err, database.ErrRoleNotAssignable) {
			t.Errorf("%s: err = %v, want ErrRoleNotAssignable", name, err)
		}
	}
	if got := ownerRoleSlug(t, db, org, target); got != "member" {
		t.Errorf("target's role = %q after refused changes, want member", got)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Errorf("owner count = %d, want 1", n)
	}
}

func TestChangeMemberRoleGuarded_UnknownOrganization(t *testing.T) {
	db := dbtesting.OpenDB(t)
	_, err := db.ChangeMemberRoleGuarded(context.Background(), uuid.New().String(), uuid.New().String(), uuid.New().String(), uuid.New().String())
	if !errors.Is(err, database.ErrOrgNotFound) {
		t.Fatalf("err = %v, want ErrOrgNotFound", err)
	}
}

// A role change racing an ownership transfer to the same person serialises
// behind the membership lock: whichever runs second sees the first's result,
// and the team ends with exactly one owner either way.
func TestChangeMemberRoleGuarded_RacingATransferEndsWithOneOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, target := roleChangeTeam(t, db)
	adminRole := roleIDBySlug(t, db, org, "admin")

	var wg sync.WaitGroup
	var changeErr, transferErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, changeErr = db.ChangeMemberRoleGuarded(ctx, org, owner, target, adminRole)
	}()
	go func() {
		defer wg.Done()
		_, transferErr = db.TransferOwnershipGuarded(ctx, org, owner, target)
	}()
	wg.Wait()

	if transferErr != nil {
		t.Fatalf("transfer: %v", transferErr)
	}
	// Change first: the target became admin, then owner. Transfer first: the
	// caller is no longer the owner when the change runs.
	if changeErr != nil && !errors.Is(changeErr, database.ErrCallerNotOwner) {
		t.Errorf("change: err = %v, want nil or ErrCallerNotOwner", changeErr)
	}
	if got := ownerRoleSlug(t, db, org, target); got != "owner" {
		t.Errorf("target's role = %q, want owner (the transfer always succeeds)", got)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Fatalf("owner count = %d after the race, want 1", n)
	}
}
