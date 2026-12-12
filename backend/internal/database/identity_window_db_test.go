package database_test

import (
	"context"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The identity-window column's contract (migration 182).
//
// 🔴 THE DEFAULT IS 0, AND THAT IS THE WHOLE SAFETY OF THE MIGRATION. 0 means
// the site-local calendar month — the behaviour that predates the setting — so
// adding the column re-mints nobody. Defaulting to 30 would look equivalent
// (a rolling 30-day bucket averages 13–19 days of identity life against the
// calendar month's 14–23) and would in fact change every visitor_id in the
// estate on deploy, silently and unrepairably.
//
// MUTATION CHECK: change the migration's DEFAULT and this goes red.
func TestIdentityWindowDefaultsToTheBehaviourItReplaces(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	ctx := context.Background()

	got, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatalf("GetSiteByID: %v", err)
	}
	if got.IdentityWindowDays != 0 {
		t.Fatalf("a new site must default to the calendar month (0), got %d", got.IdentityWindowDays)
	}
}

// The CHECK constraint is the backstop that makes an unimplemented window
// unstorable. The API validates too, but the API is not the only writer — a
// migration, a support script or a future admin surface all reach this column.
//
// ⚠️ 14 and 2 are the plausible wrong answers: a fortnight, and "two days".
// Neither is in the menu, so neither has a visitorWindowKey branch — storing one
// would give that site a bucket nothing computes.
func TestIdentityWindowRefusesAValueNothingImplements(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	for _, bad := range []int{14, 2, 90, 365, -2} {
		_, err := db.DB().Exec(`UPDATE sites SET identity_window_days = $1 WHERE id = $2`, bad, site.ID)
		if err == nil {
			t.Errorf("identity_window_days = %d was accepted; the CHECK must refuse it", bad)
			continue
		}
		if !strings.Contains(err.Error(), "sites_identity_window_days_check") {
			t.Errorf("value %d was refused by something other than the CHECK: %v", bad, err)
		}
	}

	// And the whole menu must be storable, or the constraint is too tight —
	// the failure nobody notices until a customer picks the one value that 500s.
	for _, ok := range []int{-1, 0, 1, 7, 30} {
		if _, err := db.DB().Exec(`UPDATE sites SET identity_window_days = $1 WHERE id = $2`, ok, site.ID); err != nil {
			t.Errorf("identity_window_days = %d must be storable: %v", ok, err)
		}
	}
}

// 🔴 The column has to be READABLE, not just writable. `detected_framework` was
// missing from siteColumns/scanSiteRow until 09-08-2026, which made it
// write-only: detection persisted a value no read path selected, so every client
// saw the field absent forever. The same pair has to carry this column or the
// Settings UI will save a window and then show the default back.
//
// MUTATION CHECK: drop identity_window_days from siteColumns (or its scan) and
// this goes red — either on the scan arity or on the value.
func TestIdentityWindowSurvivesAWriteAndARead(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	ctx := context.Background()

	for _, w := range []int{-1, 1, 7, 30, 0} {
		if _, err := db.DB().Exec(`UPDATE sites SET identity_window_days = $1 WHERE id = $2`, w, site.ID); err != nil {
			t.Fatalf("store %d: %v", w, err)
		}
		got, err := db.GetSiteByID(ctx, site.ID)
		if err != nil {
			t.Fatalf("GetSiteByID after storing %d: %v", w, err)
		}
		if got.IdentityWindowDays != w {
			t.Fatalf("stored %d, read back %d — the column is write-only", w, got.IdentityWindowDays)
		}
	}
}
