package database_test

// PULSE-84 phase 1 (design §4.3): last_active_at's DB half. Self-skips
// without TEST_DATABASE_URL (dbtesting.OpenDB).

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestTouchOrgMemberLastActive(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, db)
	userID := dbtesting.SeedOrgMember(t, db, orgID, "member")

	readLastActive := func() *time.Time {
		t.Helper()
		var ts sql.NullTime
		if err := db.DB().QueryRow(
			`SELECT last_active_at FROM organization_members WHERE organization_id = $1 AND user_id = $2`,
			orgID, userID).Scan(&ts); err != nil {
			t.Fatalf("read last_active_at: %v", err)
		}
		if !ts.Valid {
			return nil
		}
		return &ts.Time
	}

	if got := readLastActive(); got != nil {
		t.Fatalf("last_active_at before any touch = %v, want nil (untouched, like every membership row today)", got)
	}

	before := time.Now()
	if err := db.TouchOrgMemberLastActive(ctx, orgID, userID); err != nil {
		t.Fatalf("TouchOrgMemberLastActive: %v", err)
	}
	got := readLastActive()
	if got == nil {
		t.Fatal("last_active_at is still nil after a touch")
	}
	if got.Before(before.Add(-time.Second)) {
		t.Errorf("last_active_at = %v, want close to %v", got, before)
	}

	// A miss (no such membership) is a silent no-op, never an error — the
	// same best-effort contract EnsureMembership's throttled caller relies on.
	if err := db.TouchOrgMemberLastActive(ctx, orgID, "00000000-0000-4000-8000-000000000000"); err != nil {
		t.Errorf("TouchOrgMemberLastActive on an unknown member returned an error: %v", err)
	}
}
