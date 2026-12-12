package database_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListAccessibleSitesInstallTelemetry pins the install-health telemetry to
// the role-scoped sites list — the query behind GET /sites for every caller
// with a resolvable role. The list once carried its own hand-copied column
// list that omitted first_event_at / last_event_at, so every site serialized
// as install_status "never_installed" on the settings surface while events
// were flowing. Both query branches (org-wide and site-scoped role) must
// return rows whose serialized form reports the true install state.
// Runs in CI's db step via the TestListAccessible filter; self-skips without
// TEST_DATABASE_URL.
func TestListAccessibleSitesInstallTelemetry(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM role_site_grants WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, orgID)
	})

	// The real write path stamps the activity timestamps.
	seenAt := time.Now().UTC()
	if err := db.TouchSitesActivity(ctx, []string{site.ID}, seenAt); err != nil {
		t.Fatalf("touch sites activity: %v", err)
	}

	dbtesting.SeedBuiltinRoles(t, db, orgID)

	// assertTelemetry finds the seeded site in a list result and requires the
	// activity timestamps to have survived into both the struct and the JSON
	// the frontend consumes.
	assertTelemetry := func(t *testing.T, sites []*database.Site) {
		t.Helper()
		var got *database.Site
		for _, s := range sites {
			if s.ID == site.ID {
				got = s
				break
			}
		}
		if got == nil {
			t.Fatalf("seeded site %s missing from accessible-sites list (%d rows)", site.ID, len(sites))
		}
		if got.FirstEventAt == nil || got.LastEventAt == nil {
			t.Fatalf("install telemetry missing from list row: first_event_at=%v last_event_at=%v",
				got.FirstEventAt, got.LastEventAt)
		}
		if got.LastEventAt.Before(seenAt.Add(-time.Second)) {
			t.Fatalf("last_event_at = %v, want >= touched %v", got.LastEventAt, seenAt)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal site: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal site: %v", err)
		}
		if out["install_status"] != database.InstallStatusActive {
			t.Fatalf("install_status = %v, want %q (an active site must never serialize as never_installed on the list)",
				out["install_status"], database.InstallStatusActive)
		}
	}

	t.Run("org-wide role", func(t *testing.T) {
		owner, err := db.GetOrganizationRoleBySlug(ctx, orgID, "owner")
		if err != nil {
			t.Fatalf("owner role: %v", err)
		}
		sites, err := db.ListAccessibleSites(ctx, orgID, owner.ID)
		if err != nil {
			t.Fatalf("list accessible sites (org-wide): %v", err)
		}
		assertTelemetry(t, sites)
	})

	t.Run("site-scoped role", func(t *testing.T) {
		role, err := db.CreateOrganizationRole(ctx, orgID, "Telemetry Scoped", "telemetry-scoped", "", []string{"analytics.view"}, true)
		if err != nil {
			t.Fatalf("create site-scoped role: %v", err)
		}
		if err := db.AddSiteGrant(ctx, role.ID, orgID, site.ID); err != nil {
			t.Fatalf("add site grant: %v", err)
		}
		sites, err := db.ListAccessibleSites(ctx, orgID, role.ID)
		if err != nil {
			t.Fatalf("list accessible sites (site-scoped): %v", err)
		}
		assertTelemetry(t, sites)
	})
}
