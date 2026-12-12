//go:build !community

package api

// PULSE-90 (Phase 3, design §7): GET /internal/admin/orgs and
// GET /internal/admin/orgs/:id gain name/slug/organization_created_at/
// onboarding_completed_at from Pulse's own organizations copy
// (internal/database/organizations.go). These tests pin the wire contract:
// present when Pulse has a row for that id, ALL FOUR keys absent — never
// empty-stringed — when it does not, and every existing key (including
// OrganizationBilling's own `created_at`, a different fact from the team's
// creation) untouched. DB-backed: self-skips without TEST_DATABASE_URL
// (dbtesting.OpenDB).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// orgDirectoryRouter mirrors how main.go wires the two org-directory routes
// under /internal/admin — a bare-mounted handler tests a route shape
// production does not have (same rationale as internalAdminRouter above).
func orgDirectoryRouter(db *database.Client, cfg *config.Config) *gin.Engine {
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	ga.GET("/orgs", ListAdminOrgsHandler(db))
	ga.GET("/orgs/:id", GetAdminOrgHandler(db))
	return r
}

func getInternalAdmin(t *testing.T, r *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// seedBilledOrgWithDirectoryRow creates a team Pulse has BOTH a directory row
// for (dbtesting.SeedOrg writes migration 196's organizations table: name
// "Test Org", slug = the org's own id) AND a billing row, so it appears in
// both the admin list's population (organization_billing UNION sites) and the
// batch directory read this phase adds.
func seedBilledOrgWithDirectoryRow(t *testing.T, db *database.Client) string {
	t.Helper()
	orgID := dbtesting.SeedOrg(t, db)
	if err := db.EnsureOrganizationBillingExists(context.Background(), orgID); err != nil {
		t.Fatalf("seedBilledOrgWithDirectoryRow: ensure billing row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
	return orgID
}

// seedBilledOrgWithoutDirectoryRow creates a billing row for an id that is
// NEVER written to organizations — the "created in the last 60s, before the
// poller has copied it" shape (§7 Phase 1), which is exactly what an id with
// no row means today: not yet copied, not an error.
func seedBilledOrgWithoutDirectoryRow(t *testing.T, db *database.Client) string {
	t.Helper()
	orgID := uuid.New().String()
	if err := db.EnsureOrganizationBillingExists(context.Background(), orgID); err != nil {
		t.Fatalf("seedBilledOrgWithoutDirectoryRow: ensure billing row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
	return orgID
}

func TestListAdminOrgsHandler_NamesPresentOnlyWhenPulseHasTheRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := orgDirectoryRouter(db, cfg)

	withDirectory := seedBilledOrgWithDirectoryRow(t, db)
	withoutDirectory := seedBilledOrgWithoutDirectoryRow(t, db)

	// The row SET and ORDER the handler must reproduce exactly: a plain call
	// to the same database method the handler's billing half uses, taken
	// immediately before the request against a container nothing else
	// writes to.
	want, err := db.ListOrganizationBilling(context.Background())
	if err != nil {
		t.Fatalf("baseline ListOrganizationBilling: %v", err)
	}
	wantIDs := make([]string, len(want))
	for i, o := range want {
		wantIDs[i] = o.OrganizationID
	}

	w := getInternalAdmin(t, r, "/internal/admin/orgs")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Organizations []map[string]any `json:"organizations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(resp.Organizations) != len(wantIDs) {
		t.Fatalf("row set changed: handler returned %d rows, ListOrganizationBilling returned %d",
			len(resp.Organizations), len(wantIDs))
	}
	for i, row := range resp.Organizations {
		gotID, _ := row["organization_id"].(string)
		if gotID != wantIDs[i] {
			t.Fatalf("row %d: organization_id = %q, want %q at the SAME position — "+
				"the row set and its order must not change", i, gotID, wantIDs[i])
		}
	}

	var foundWith, foundWithout bool
	for _, row := range resp.Organizations {
		id, _ := row["organization_id"].(string)
		switch id {
		case withDirectory:
			foundWith = true
			for _, key := range []string{"name", "slug", "organization_created_at", "onboarding_completed_at"} {
				if _, ok := row[key]; !ok {
					t.Errorf("org WITH a directory row is missing %q", key)
				}
			}
			if name, _ := row["name"].(string); name != "Test Org" {
				t.Errorf("name = %q, want %q (dbtesting.SeedOrg's fixture name)", name, "Test Org")
			}
			if _, ok := row["created_at"]; !ok {
				t.Error("existing billing key \"created_at\" (the BILLING row's own creation) was dropped")
			}
		case withoutDirectory:
			foundWithout = true
			for _, key := range []string{"name", "slug", "organization_created_at", "onboarding_completed_at"} {
				if v, ok := row[key]; ok {
					t.Errorf("org with NO directory row published %q = %v, want the key OMITTED entirely", key, v)
				}
			}
			if _, ok := row["plan_id"]; !ok {
				t.Error("existing billing key \"plan_id\" was dropped")
			}
		}
	}
	if !foundWith {
		t.Fatal("the seeded org WITH a directory row is missing from the response")
	}
	if !foundWithout {
		t.Fatal("the seeded org WITHOUT a directory row is missing from the response")
	}
}

func TestGetAdminOrgHandler_NamesPresentOnlyWhenPulseHasTheRow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := orgDirectoryRouter(db, cfg)

	withDirectory := seedBilledOrgWithDirectoryRow(t, db)
	withoutDirectory := seedBilledOrgWithoutDirectoryRow(t, db)

	w := getInternalAdmin(t, r, "/internal/admin/orgs/"+withDirectory)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var withResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &withResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"billing", "sites", "name", "slug", "organization_created_at", "onboarding_completed_at"} {
		if _, ok := withResp[key]; !ok {
			t.Errorf("response for an org WITH a directory row is missing %q", key)
		}
	}
	if name, _ := withResp["name"].(string); name != "Test Org" {
		t.Errorf("name = %q, want %q", name, "Test Org")
	}
	billing, _ := withResp["billing"].(map[string]any)
	if billing == nil {
		t.Fatal("\"billing\" is not an object")
	}
	if _, ok := billing["created_at"]; !ok {
		t.Error("billing.created_at (the BILLING row's own creation) was dropped")
	}

	w2 := getInternalAdmin(t, r, "/internal/admin/orgs/"+withoutDirectory)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w2.Code, w2.Body.String())
	}
	var withoutResp map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &withoutResp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"name", "slug", "organization_created_at", "onboarding_completed_at"} {
		if v, ok := withoutResp[key]; ok {
			t.Errorf("org with NO directory row published %q = %v, want the key OMITTED", key, v)
		}
	}
	for _, key := range []string{"billing", "sites"} {
		if _, ok := withoutResp[key]; !ok {
			t.Errorf("response for an org WITHOUT a directory row is missing existing key %q", key)
		}
	}
}
