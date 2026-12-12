package api

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// has_password must be reported by the list endpoints, not only GetSiteByID.
// ListSitesByOrganizationID and ListAccessibleSites previously omitted
// password_hash from their SELECT, so HasPassword was always false in lists.
// Integration test; self-skips without TEST_DATABASE_URL.
func TestListSites_HasPassword_Reported(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := t.Context()

	org := dbtesting.SeedOrg(t, db)
	withPw := dbtesting.SeedSite(t, db, org)
	noPw := dbtesting.SeedSite(t, db, org)

	if _, err := db.DB().Exec(`UPDATE sites SET password_hash = $1 WHERE id = $2`, "hashed-secret", withPw.ID); err != nil {
		t.Fatalf("set password_hash: %v", err)
	}

	assert := func(name string, got map[string]bool) {
		if !got[withPw.ID] {
			t.Errorf("%s: site with password_hash should have HasPassword=true", name)
		}
		if got[noPw.ID] {
			t.Errorf("%s: site without password_hash should have HasPassword=false", name)
		}
	}

	byOrg, err := db.ListSitesByOrganizationID(ctx, org)
	if err != nil {
		t.Fatalf("ListSitesByOrganizationID: %v", err)
	}
	orgGot := map[string]bool{}
	for _, s := range byOrg {
		orgGot[s.ID] = s.HasPassword
	}
	assert("ListSitesByOrganizationID", orgGot)

	// An unknown roleID resolves to a non-site-scoped role (ErrNoRows path), so
	// ListAccessibleSites returns every site in the org.
	accessible, err := db.ListAccessibleSites(ctx, org, uuid.New().String())
	if err != nil {
		t.Fatalf("ListAccessibleSites: %v", err)
	}
	accGot := map[string]bool{}
	for _, s := range accessible {
		accGot[s.ID] = s.HasPassword
	}
	assert("ListAccessibleSites", accGot)
}
