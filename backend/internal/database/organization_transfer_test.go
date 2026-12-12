package database_test

// PULSE-92 Phase 5 (§4): the guarded ownership transfer, both paths —
// TransferOwnershipGuarded (customer) and PromoteAdminToOwner (operator) —
// ported against Pulse's role_id schema from ciphera-id's own
// organization_transfer_test.go. DB-backed; self-skips without
// TEST_DATABASE_URL.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func ownerRoleSlug(t *testing.T, db *database.Client, orgID, userID string) string {
	t.Helper()
	slug, exists, err := db.GetOrgMemberRoleSlug(context.Background(), orgID, userID)
	if err != nil {
		t.Fatalf("read role slug: %v", err)
	}
	if !exists {
		return ""
	}
	return slug
}

func countOwners(t *testing.T, db *database.Client, orgID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(`
		SELECT COUNT(*) FROM organization_members m
		  JOIN organization_roles r ON r.id = m.role_id
		 WHERE m.organization_id = $1 AND r.slug = 'owner'`, orgID).Scan(&n); err != nil {
		t.Fatalf("count owners: %v", err)
	}
	return n
}

// ── Customer path: TransferOwnershipGuarded ─────────────────────────────────

func TestTransferOwnershipGuarded_SwapsBothRoles(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	target := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	result, err := db.TransferOwnershipGuarded(ctx, org, owner, target)
	if err != nil {
		t.Fatalf("TransferOwnershipGuarded: %v", err)
	}
	if result.FromUserID != owner || result.ToUserID != target {
		t.Errorf("result = %+v, want from=%s to=%s", result, owner, target)
	}
	if got := ownerRoleSlug(t, db, org, owner); got != "member" {
		t.Errorf("former owner's role = %q, want member", got)
	}
	if got := ownerRoleSlug(t, db, org, target); got != "owner" {
		t.Errorf("target's role = %q, want owner", got)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Errorf("owner count = %d, want 1", n)
	}
}

func TestTransferOwnershipGuarded_RefusesANonMemberTarget(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	_, err := db.TransferOwnershipGuarded(ctx, org, owner, uuid.New().String())
	if !errors.Is(err, database.ErrTargetNotMember) {
		t.Fatalf("err = %v, want ErrTargetNotMember", err)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Errorf("owner count changed to %d on a refused transfer, want unchanged 1", n)
	}
}

func TestTransferOwnershipGuarded_RefusesWhenCallerIsNotTheOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")
	target := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	// admin is not the owner — the guard must refuse even though the handler
	// is expected to have already checked this before calling in.
	_, err := db.TransferOwnershipGuarded(ctx, org, admin, target)
	if !errors.Is(err, database.ErrCallerNotOwner) {
		t.Fatalf("err = %v, want ErrCallerNotOwner", err)
	}
}

func TestTransferOwnershipGuarded_UnknownOrganizationIs404Shaped(t *testing.T) {
	db := dbtesting.OpenDB(t)
	_, err := db.TransferOwnershipGuarded(context.Background(), uuid.New().String(), uuid.New().String(), uuid.New().String())
	if !errors.Is(err, database.ErrOrgNotFound) {
		t.Fatalf("err = %v, want ErrOrgNotFound", err)
	}
}

// TestTransferOwnershipGuarded_ConcurrentTransfersEndWithExactlyOneOwner is
// §4's required concurrency test: two goroutines both try to transfer the
// SAME organization's ownership to two DIFFERENT targets at once. The
// FOR UPDATE lock must serialise them — one succeeds, the other's caller-role
// re-check fails (the winner already demoted the shared owner) — and the
// organization ends with exactly one owner, never zero, never two.
func TestTransferOwnershipGuarded_ConcurrentTransfersEndWithExactlyOneOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	targetA := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")
	targetB := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	targets := []string{targetA, targetB}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = db.TransferOwnershipGuarded(ctx, org, owner, targets[i])
		}(i)
	}
	wg.Wait()

	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, database.ErrCallerNotOwner) {
			t.Errorf("a losing transfer returned an unexpected error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d of 2 concurrent transfers succeeded, want exactly 1", succeeded)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Fatalf("%d owners after two concurrent transfers, want exactly 1", n)
	}
}

// ── Operator path: PromoteAdminToOwner ──────────────────────────────────────

func TestPromoteAdminToOwner_SwapsBothRoles(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	result, err := db.PromoteAdminToOwner(ctx, org, admin)
	if err != nil {
		t.Fatalf("PromoteAdminToOwner: %v", err)
	}
	if result.FromUserID != owner || result.ToUserID != admin || result.FilledVacancy {
		t.Errorf("result = %+v, want from=%s to=%s filled_vacancy=false", result, owner, admin)
	}
	if got := ownerRoleSlug(t, db, org, admin); got != "owner" {
		t.Errorf("promoted admin's role = %q, want owner", got)
	}
	if got := ownerRoleSlug(t, db, org, owner); got != "member" {
		t.Errorf("demoted owner's role = %q, want member", got)
	}
}

func TestPromoteAdminToOwner_RefusesAPlainMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	member := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	_, err := db.PromoteAdminToOwner(ctx, org, member)
	if !errors.Is(err, database.ErrTargetNotAdmin) {
		t.Fatalf("err = %v, want ErrTargetNotAdmin", err)
	}
}

func TestPromoteAdminToOwner_RefusesANonMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	_, err := db.PromoteAdminToOwner(ctx, org, uuid.New().String())
	if !errors.Is(err, database.ErrTargetNotMember) {
		t.Fatalf("err = %v, want ErrTargetNotMember", err)
	}
}

func TestPromoteAdminToOwner_RefusesWhenAnotherOwnerExists(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	// A second owner row — a state that should never exist in practice, but
	// the guard must refuse rather than silently demote both.
	ownerRoleID, err := db.GetOrganizationRoleBySlug(ctx, org, "owner")
	if err != nil {
		t.Fatalf("resolve owner role: %v", err)
	}
	secondOwner := uuid.New().String()
	if _, err := db.DB().Exec(`INSERT INTO organization_members (organization_id, user_id, role_id, joined_at) VALUES ($1, $2, $3, NOW())`,
		org, secondOwner, ownerRoleID.ID); err != nil {
		t.Fatalf("seed second owner: %v", err)
	}
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	_, err = db.PromoteAdminToOwner(ctx, org, admin)
	if !errors.Is(err, database.ErrOrgHasAnotherOwner) {
		t.Fatalf("err = %v, want ErrOrgHasAnotherOwner", err)
	}
}

func TestPromoteAdminToOwner_RepairsAnOwnerlessOrganizationAndSaysSo(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	// No owner at all — the ownerless-org repair case.
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	result, err := db.PromoteAdminToOwner(ctx, org, admin)
	if err != nil {
		t.Fatalf("PromoteAdminToOwner: %v", err)
	}
	if !result.FilledVacancy {
		t.Error("FilledVacancy = false, want true for an ownerless organization")
	}
	if result.FromUserID != "" {
		t.Errorf("FromUserID = %q, want empty (nobody was demoted)", result.FromUserID)
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Errorf("owner count = %d, want 1", n)
	}
}

func TestPromoteAdminToOwner_UnknownOrganizationIs404Shaped(t *testing.T) {
	db := dbtesting.OpenDB(t)
	_, err := db.PromoteAdminToOwner(context.Background(), uuid.New().String(), uuid.New().String())
	if !errors.Is(err, database.ErrOrgNotFound) {
		t.Fatalf("err = %v, want ErrOrgNotFound", err)
	}
}

// TestPromoteAdminToOwner_ConcurrentTransfersEndWithExactlyOneOwner mirrors
// the customer-path concurrency test above for the operator path: two
// operators promoting two DIFFERENT admins on the same organization at once.
//
// Unlike the customer path, the operator route carries no "this specific
// caller must still be the owner" precondition — only "at most one owner,
// target is an admin" — so the FOR UPDATE lock's serialisation can
// legitimately let BOTH calls succeed as a chain (the original owner is
// demoted by whichever call runs first; that call's own target becomes the
// owner the second call then demotes in turn). What must NEVER happen is
// ending with zero or two owners, which is what this test actually pins.
func TestPromoteAdminToOwner_ConcurrentTransfersEndWithExactlyOneOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	adminA := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")
	adminB := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	targets := []string{adminA, adminB}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = db.PromoteAdminToOwner(ctx, org, targets[i])
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("promotion %d returned an unexpected error: %v", i, err)
		}
	}
	if n := countOwners(t, db, org); n != 1 {
		t.Fatalf("%d owners after two concurrent promotions, want exactly 1", n)
	}
}
