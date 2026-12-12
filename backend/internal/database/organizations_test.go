package database_test

// PULSE-90 (design §7 Phase 3): GetOrganizationsByIDs, the admin surface's
// batch read of Pulse's own copy of a team's name/slug/onboarding stamp.
// Self-skips without TEST_DATABASE_URL (dbtesting.OpenDB).
//
// 🔴 PULSE-94 Phase 7: this file used to be built around UpsertOrganization
// and TombstoneOrganization — the Phase 1 team-directory poller's own write
// and the tombstone it refused to write over. Both are deleted: Pulse has
// been the sole writer of `organizations` since Phase 5 (CreateOrganizationWithOwner,
// organizations.go), and a deleted team's row is gone outright (migration
// 200's foreign key), never tombstoned. GetOrganizationsByIDs itself is
// unchanged — still a plain batch SELECT — so its own tests are ported to
// seed rows directly rather than through the deleted poller write.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestGetOrganizationsByIDsReturnsRowsForKnownIDsAndOmitsUnknownOnes pins the
// map-read contract: an id with a row comes back populated, an id with none
// is OMITTED entirely (never a zero-valued entry) — Warden's admin list reads
// a missing key as "not copied yet / not a team", not as a team named "".
func TestGetOrganizationsByIDsReturnsRowsForKnownIDsAndOmitsUnknownOnes(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	idOnboarded := uuid.New().String()
	idNotOnboarded := uuid.New().String()
	idNeverInserted := uuid.New().String() // no row at all — must be omitted, not zero-valued
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = ANY($1)`,
			pq.Array([]string{idOnboarded, idNotOnboarded}))
	})

	created := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	onboarded := time.Date(2026, 2, 3, 12, 0, 0, 0, time.UTC)

	if _, err := db.DB().Exec(`
		INSERT INTO organizations (id, name, slug, created_at, updated_at, onboarding_completed_at)
		VALUES ($1, 'Onboarded Team', 'onboarded-team', $2, $2, $3)`,
		idOnboarded, created, onboarded); err != nil {
		t.Fatalf("seed idOnboarded: %v", err)
	}
	if _, err := db.DB().Exec(`
		INSERT INTO organizations (id, name, slug, created_at, updated_at)
		VALUES ($1, 'New Team', 'new-team', $2, $2)`,
		idNotOnboarded, created); err != nil {
		t.Fatalf("seed idNotOnboarded: %v", err)
	}

	result, err := db.GetOrganizationsByIDs(ctx, []string{idOnboarded, idNotOnboarded, idNeverInserted})
	if err != nil {
		t.Fatalf("GetOrganizationsByIDs: %v", err)
	}

	if len(result) != 2 {
		t.Fatalf("result has %d entries, want exactly 2 (idNeverInserted must be omitted): %+v", len(result), result)
	}
	if _, ok := result[idNeverInserted]; ok {
		t.Fatal("GetOrganizationsByIDs returned a row for an id with no row — want it OMITTED")
	}

	rowA, ok := result[idOnboarded]
	if !ok {
		t.Fatal("idOnboarded is missing from the result")
	}
	if rowA.Name != "Onboarded Team" || rowA.Slug != "onboarded-team" {
		t.Errorf("rowA = %+v, want name/slug Onboarded Team/onboarded-team", rowA)
	}
	if !rowA.CreatedAt.Equal(created) {
		t.Errorf("rowA.CreatedAt = %v, want %v", rowA.CreatedAt, created)
	}
	if rowA.OnboardingCompletedAt == nil || !rowA.OnboardingCompletedAt.Equal(onboarded) {
		t.Errorf("rowA.OnboardingCompletedAt = %v, want %v", rowA.OnboardingCompletedAt, onboarded)
	}

	rowB, ok := result[idNotOnboarded]
	if !ok {
		t.Fatal("idNotOnboarded is missing from the result")
	}
	if rowB.OnboardingCompletedAt != nil {
		t.Errorf("rowB.OnboardingCompletedAt = %v, want nil (no site was ever created for this team)", *rowB.OnboardingCompletedAt)
	}
}

// TestGetOrganizationsByIDsEmptyInputIsAnEmptyMapNotAQuery pins the
// zero-ids short circuit: no round trip, and an empty (never nil-panic) map
// back, so a caller that resolved zero ids (an empty billing list) needs no
// special case of its own.
func TestGetOrganizationsByIDsEmptyInputIsAnEmptyMapNotAQuery(t *testing.T) {
	db := dbtesting.OpenDB(t)
	result, err := db.GetOrganizationsByIDs(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetOrganizationsByIDs(nil): %v", err)
	}
	if len(result) != 0 {
		t.Errorf("result has %d entries, want 0", len(result))
	}
}
