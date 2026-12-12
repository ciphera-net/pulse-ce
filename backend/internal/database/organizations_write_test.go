package database_test

// PULSE-92 Phase 5 (§3): the session-write DB layer — CreateOrganizationWithOwner,
// UpdateOrganization, GetOrganizationByID, ListUserOrganizations and the
// per-user advisory lock. DB-backed; self-skips without TEST_DATABASE_URL.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// cleanupCreatedOrg tears down a team made by CreateOrganizationWithOwner —
// unlike dbtesting.SeedOrg (whose own cleanup handles the organizations row),
// this helper's caller made the row itself, so it also deletes that row and
// this test file's own audit rows.
func cleanupCreatedOrg(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, orgID)
	})
}

func TestCreateOrganizationWithOwner_CreatesRolesAndOwnerMembership(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	slug := "quiet-forge-" + uuid.New().String()[:8]

	org, err := db.CreateOrganizationWithOwner(ctx, "Quiet Forge", slug, owner)
	if err != nil {
		t.Fatalf("CreateOrganizationWithOwner: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)

	if org.Name != "Quiet Forge" || org.Slug != slug {
		t.Errorf("org = %+v, want name=Quiet Forge slug=%s", org, slug)
	}

	var roleCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM organization_roles WHERE organization_id = $1`, org.ID).Scan(&roleCount); err != nil {
		t.Fatalf("count roles: %v", err)
	}
	if roleCount != 3 {
		t.Errorf("seeded %d roles, want 3 (owner, admin, member)", roleCount)
	}

	roleSlug, exists, err := db.GetOrgMemberRoleSlug(ctx, org.ID, owner)
	if err != nil {
		t.Fatalf("GetOrgMemberRoleSlug: %v", err)
	}
	if !exists || roleSlug != "owner" {
		t.Errorf("owner membership = (exists=%v, role=%q), want (true, owner)", exists, roleSlug)
	}
}

func TestCreateOrganizationWithOwner_SlugCollisionReturnsErrSlugTaken(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	slug := "collide-" + uuid.New().String()[:8]

	first, err := db.CreateOrganizationWithOwner(ctx, "First", slug, uuid.New().String())
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	cleanupCreatedOrg(t, db, first.ID)

	_, err = db.CreateOrganizationWithOwner(ctx, "Second", slug, uuid.New().String())
	if err != database.ErrSlugTaken {
		t.Fatalf("second create with the same slug: err = %v, want database.ErrSlugTaken", err)
	}

	// The failed attempt must not have left a partial organizations row (an
	// aborted transaction), confirming the whole thing rolled back.
	var count int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM organizations WHERE slug = $1`, slug).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Errorf("organizations with slug %q = %d, want 1 (only the first, successful create)", slug, count)
	}
}

func TestUpdateOrganization_RenamesAndReslugs(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Old Name", "old-slug-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)

	newSlug := "new-slug-" + uuid.New().String()[:8]
	updated, err := db.UpdateOrganization(ctx, org.ID, "New Name", &newSlug)
	if err != nil {
		t.Fatalf("UpdateOrganization: %v", err)
	}
	if updated.Name != "New Name" || updated.Slug != newSlug {
		t.Errorf("updated = %+v, want name=New Name slug=%s", updated, newSlug)
	}
	if !updated.UpdatedAt.After(org.UpdatedAt) && updated.UpdatedAt != org.UpdatedAt {
		t.Errorf("updated_at did not move forward: before=%v after=%v", org.UpdatedAt, updated.UpdatedAt)
	}
}

func TestUpdateOrganization_UnchangedSlugDoesNotCollide(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	slug := "steady-mill-" + uuid.New().String()[:8]
	org, err := db.CreateOrganizationWithOwner(ctx, "Name", slug, uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)

	// A rename that keeps the SAME slug must succeed — it is compared against
	// every OTHER row, and this row's current value can never collide with
	// itself.
	updated, err := db.UpdateOrganization(ctx, org.ID, "Renamed", &slug)
	if err != nil {
		t.Fatalf("UpdateOrganization with unchanged slug: %v", err)
	}
	if updated.Slug != slug {
		t.Errorf("slug = %q, want unchanged %q", updated.Slug, slug)
	}
}

// A rename that sends no slug (the Team page's, since the address left the page) keeps the stored one and renames.
//
// MUTATION CHECK: SET slug = $3 (no COALESCE) fails here with a NOT NULL violation; dropping the name write fails the
// name assertion.
func TestUpdateOrganization_NilSlugKeepsTheStoredOne(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	slug := "kept-slug-" + uuid.New().String()[:8]
	org, err := db.CreateOrganizationWithOwner(ctx, "Before", slug, uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)

	updated, err := db.UpdateOrganization(ctx, org.ID, "After", nil)
	if err != nil {
		t.Fatalf("UpdateOrganization with no slug: %v", err)
	}
	if updated.Name != "After" || updated.Slug != slug {
		t.Errorf("updated = %+v, want name After and the stored slug %q", updated, slug)
	}
	if stored, err := db.GetOrganizationByID(ctx, org.ID); err != nil || stored == nil || stored.Name != "After" || stored.Slug != slug {
		t.Errorf("stored = %+v (%v), want name After and slug %q", stored, err, slug)
	}
}

func TestUpdateOrganization_SlugCollisionWithAnotherOrg(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	takenSlug := "taken-" + uuid.New().String()[:8]
	orgA, err := db.CreateOrganizationWithOwner(ctx, "A", takenSlug, uuid.New().String())
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	cleanupCreatedOrg(t, db, orgA.ID)
	orgB, err := db.CreateOrganizationWithOwner(ctx, "B", "b-slug-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	cleanupCreatedOrg(t, db, orgB.ID)

	_, err = db.UpdateOrganization(ctx, orgB.ID, "B", &takenSlug)
	if err != database.ErrSlugTaken {
		t.Fatalf("err = %v, want database.ErrSlugTaken", err)
	}
}

func TestUpdateOrganization_UnknownIDReturnsNil(t *testing.T) {
	db := dbtesting.OpenDB(t)
	slug := "slug-" + uuid.New().String()[:8]
	org, err := db.UpdateOrganization(context.Background(), uuid.New().String(), "Name", &slug)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if org != nil {
		t.Errorf("org = %+v, want nil for an unknown id", org)
	}
}

// TestGetOrganizationByID_DeletedReturnsNil — PULSE-94 Phase 7: a deleted
// team's `organizations` row is gone outright (DeleteTeamCascade's own final
// statement, team_delete.go), never tombstoned, so a plain lookup already
// cannot answer with a team that no longer exists.
func TestGetOrganizationByID_DeletedReturnsNil(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Doomed", "doomed-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cleanupCreatedOrg(t, db, org.ID)
	if _, err := db.DeleteOrganizationRow(ctx, org.ID); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}

	got, err := db.GetOrganizationByID(ctx, org.ID)
	if err != nil {
		t.Fatalf("GetOrganizationByID: %v", err)
	}
	if got != nil {
		t.Errorf("got %+v for a deleted team, want nil", got)
	}
}

func TestListUserOrganizations_OrderAndShape(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	user := uuid.New().String()

	older, err := db.CreateOrganizationWithOwner(ctx, "Older Active", "older-active-"+uuid.New().String()[:8], user)
	if err != nil {
		t.Fatalf("create older: %v", err)
	}
	cleanupCreatedOrg(t, db, older.ID)
	newer, err := db.CreateOrganizationWithOwner(ctx, "Newer Active", "newer-active-"+uuid.New().String()[:8], user)
	if err != nil {
		t.Fatalf("create newer: %v", err)
	}
	cleanupCreatedOrg(t, db, newer.ID)

	now := time.Now()
	if _, err := db.DB().Exec(`UPDATE organization_members SET last_active_at = $2 WHERE organization_id = $1 AND user_id = $3`,
		older.ID, now.Add(-time.Hour), user); err != nil {
		t.Fatalf("set older last_active_at: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE organization_members SET last_active_at = $2 WHERE organization_id = $1 AND user_id = $3`,
		newer.ID, now, user); err != nil {
		t.Fatalf("set newer last_active_at: %v", err)
	}

	rows, err := db.ListUserOrganizations(ctx, user)
	if err != nil {
		t.Fatalf("ListUserOrganizations: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].OrganizationID != newer.ID {
		t.Errorf("first row = %s, want the most recently active (%s)", rows[0].OrganizationID, newer.ID)
	}
	if rows[0].Role != "owner" {
		t.Errorf("role = %q, want owner", rows[0].Role)
	}
	if rows[0].OrganizationName == nil || *rows[0].OrganizationName != "Newer Active" {
		t.Errorf("organization_name = %v, want \"Newer Active\"", rows[0].OrganizationName)
	}
	if rows[0].UserID != user {
		t.Errorf("user_id = %q, want %q", rows[0].UserID, user)
	}
}

func TestLockUserOrgProvisioning_UnlockReleasesTheLock(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	user := uuid.New().String()

	lock, err := db.LockUserOrgProvisioning(ctx, user)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	lock.Unlock()

	// A second lock, on a fresh connection, must succeed promptly once the
	// first was released — if Unlock left the advisory lock held, this call
	// would hang until the test's own deadline.
	done := make(chan error, 1)
	go func() {
		l2, err := db.LockUserOrgProvisioning(ctx, user)
		if err == nil {
			l2.Unlock()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second lock: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second lock did not complete — Unlock did not release the advisory lock")
	}
}

// An access token outlives an erasure by up to 15 minutes, and the team
// writers that ADD a person are the last thing that could still act on it.
// Both refuse inside their own transaction, and neither leaves a row behind.
func TestMembershipTombstone_TeamWritesRefuseAnErasedPerson(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	erased := uuid.New().String()
	tombstoneUser(t, db, erased)

	slug := "erased-create-" + uuid.New().String()[:8]
	if _, err := db.CreateOrganizationWithOwner(ctx, "Erased", slug, erased); !errors.Is(err, database.ErrUserErased) {
		t.Fatalf("create: err = %v, want ErrUserErased", err)
	}
	var n int
	if err := db.DB().QueryRow(`SELECT count(*) FROM organizations WHERE slug = $1`, slug).Scan(&n); err != nil || n != 0 {
		t.Fatalf("create left %d organizations rows (err %v), want 0", n, err)
	}

	org := dbtesting.SeedOrg(t, db)
	cleanupOrg(t, db, org)
	code, _ := seedInviteLink(t, db, org, "member", nil)
	if _, err := db.AcceptInviteLink(ctx, code, erased, inviteHMACKey()); !errors.Is(err, database.ErrUserErased) {
		t.Fatalf("accept: err = %v, want ErrUserErased", err)
	}
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_members WHERE organization_id = $1 AND user_id = $2`, org, erased).Scan(&n); err != nil || n != 0 {
		t.Fatalf("accept left %d membership rows (err %v), want 0", n, err)
	}
	if err := db.DB().QueryRow(`SELECT use_count FROM organization_invite_links WHERE organization_id = $1`, org).Scan(&n); err != nil || n != 0 {
		t.Fatalf("accept spent a use (use_count %d, err %v), want 0", n, err)
	}
}
