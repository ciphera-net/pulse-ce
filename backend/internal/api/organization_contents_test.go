package api

// readOrganizationContents (erase_blockers.go) answers "what does this team
// hold?" for buildSoleOwnerEntries — the sole-owner erase-blocker read every
// account-deletion confirmation (InternalErasureBlockersHandler,
// DeletionPreviewHandler) is built on.
//
// 🔴 PULSE-94 Phase 7: this file used to test the same function through the
// now-deleted GET /internal/organizations/:id/summary route
// (InternalOrganizationSummaryHandler, organization_summary_internal.go —
// ciphera-id's account-deletion confirmation read, which ciphera-id no
// longer calls). readOrganizationContents itself is unchanged and still
// live, so its own landmine — SiteCount and Domains must come from ONE read,
// never CountSitesByOrganizationID (counts soft-deleted rows too) paired
// with a separately-filtered list — is pinned directly against the function
// instead.
//
// DB-backed; self-skips without TEST_DATABASE_URL.

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestReadOrganizationContents_CountsOnlyLiveSites(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := t.Context()

	orgID := dbtesting.SeedOrg(t, db)
	live := dbtesting.SeedSite(t, db, orgID)
	gone := dbtesting.SeedSite(t, db, orgID)
	if err := db.SoftDeleteSite(ctx, gone.ID); err != nil {
		t.Fatalf("soft-delete the second site: %v", err)
	}

	got, err := readOrganizationContents(ctx, db, orgID)
	if err != nil {
		t.Fatalf("readOrganizationContents: %v", err)
	}
	if got.SiteCount != 1 {
		t.Errorf("SiteCount = %d, want 1 (the soft-deleted site must not be counted)", got.SiteCount)
	}
	if len(got.Domains) != got.SiteCount {
		t.Errorf("Domains (%d) and SiteCount (%d) disagree — they come from one read for exactly this reason",
			len(got.Domains), got.SiteCount)
	}
	liveRow, err := db.GetSiteByID(ctx, live.ID)
	if err != nil {
		t.Fatalf("read back the live site: %v", err)
	}
	if len(got.Domains) != 1 || got.Domains[0] != liveRow.Domain {
		t.Errorf("Domains = %v, want [%s]", got.Domains, liveRow.Domain)
	}
	// No billing row was seeded, so Billing is nil — a real state, and the
	// only thing nil is ever allowed to mean here.
	if got.Billing != nil {
		t.Errorf("Billing = %+v, want nil for a workspace with no billing row", got.Billing)
	}
}

// A workspace with nothing in it answers with an EMPTY SLICE, never nil: a
// caller mapping over Domains on the wire must not have to guess whether the
// field is missing or the workspace is empty.
func TestReadOrganizationContents_EmptyWorkspaceIsAnEmptySliceNotNil(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := t.Context()
	orgID := dbtesting.SeedOrg(t, db)

	got, err := readOrganizationContents(ctx, db, orgID)
	if err != nil {
		t.Fatalf("readOrganizationContents: %v", err)
	}
	if got.SiteCount != 0 {
		t.Errorf("SiteCount = %d, want 0", got.SiteCount)
	}
	if got.Domains == nil {
		t.Fatal("Domains is nil, want a non-nil empty slice")
	}
	if len(got.Domains) != 0 {
		t.Errorf("Domains = %v, want empty", got.Domains)
	}
}
