package api

// PULSE-92 Phase 5 (§3): handler tests for the session-authenticated team
// routes in organizations.go — create, list, ensure-default, get, rename,
// delete, complete-onboarding. DB-backed; self-skips without
// TEST_DATABASE_URL. Selected in CI by the TestOrganizations prefix in
// .woodpecker/test.yml.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func orgRoutesCfg() *config.Config { return &config.Config{} }

// orgRoutesRouter stands in for AuthMiddleware+RequireAuth, the same shape
// mePrefsRouter (me_preferences_test.go) uses: the user is set directly from
// the test's fixture, never derived from a JWT, since that parsing is a
// different file's job.
func orgRoutesRouter(db *database.Client, cfg *config.Config, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	auth := func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Next()
	}
	g := r.Group("/api/v1/organizations")
	g.Use(auth)
	g.POST("", CreateOrganizationHandler(db, cfg, nil, nil, nil, nil))
	g.GET("", ListMyOrganizationsHandler(db))
	g.POST("/ensure-default", EnsureDefaultOrganizationHandler(db, cfg, nil))
	g.GET("/:id", GetOrganizationHandler(db))
	g.PUT("/:id", RenameOrganizationHandler(db, cfg, nil))
	g.DELETE("/:id", DeleteOrganizationHandler(db, cfg, nil, nil))
	g.POST("/:id/complete-onboarding", CompleteOnboardingHandler(db, cfg))
	return r
}

func orgRoutesDo(t *testing.T, r *gin.Engine, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func cleanupOrgRoute(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, orgID)
	})
}

// ── POST /api/v1/organizations ──────────────────────────────────────────────

func TestCreateOrganizationHandler_Success(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()
	r := orgRoutesRouter(db, orgRoutesCfg(), userID)
	slug := "quiet-forge-" + uuid.New().String()[:8]
	w := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations", map[string]string{"name": "Quiet Forge", "slug": slug})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	var org database.Organization
	if err := json.Unmarshal(w.Body.Bytes(), &org); err != nil {
		t.Fatalf("decode: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	if org.Name != "Quiet Forge" || org.Slug != slug {
		t.Errorf("org = %+v", org)
	}

	roleSlug, exists, err := db.GetOrgMemberRoleSlug(context.Background(), org.ID, userID)
	if err != nil || !exists || roleSlug != "owner" {
		t.Errorf("creator membership = (exists=%v role=%q err=%v), want (true owner nil)", exists, roleSlug, err)
	}

	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'org_created'`, org.ID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("org_created audit rows = %d, want 1", auditCount)
	}
}

func TestCreateOrganizationHandler_BadSlugFormat(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := orgRoutesRouter(db, orgRoutesCfg(), uuid.New().String())
	w := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations", map[string]string{"name": "Quiet Forge", "slug": "NOT VALID"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestCreateOrganizationHandler_SlugTaken(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	slug := "taken-" + uuid.New().String()[:8]
	existing, err := db.CreateOrganizationWithOwner(ctx, "Existing", slug, uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, existing.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), uuid.New().String())
	w := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations", map[string]string{"name": "New", "slug": slug})
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
	}
}

// ── GET /api/v1/organizations ───────────────────────────────────────────────

// TestListMyOrganizationsHandler_Works pins the list read — PULSE-94 Phase 7
// deleted TEAM_WRITES, so there is only one mode to prove this in now (it
// used to run this same body under both "id" and "pulse", since reads
// worked in either).
func TestListMyOrganizationsHandler_Works(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	userID := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Listed", "listed-"+uuid.New().String()[:8], userID)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), userID)
	w := orgRoutesDo(t, r, http.MethodGet, "/api/v1/organizations", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Organizations []organizationsListItem `json:"organizations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	found := false
	for _, item := range body.Organizations {
		if item.OrganizationID == org.ID {
			found = true
			if item.Role != "owner" {
				t.Errorf("role = %q, want owner", item.Role)
			}
		}
	}
	if !found {
		t.Errorf("listed orgs did not include %s", org.ID)
	}
}

// ── POST /api/v1/organizations/ensure-default ───────────────────────────────

func TestEnsureDefaultOrganizationHandler_CreatesOnFirstCall(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()
	r := orgRoutesRouter(db, orgRoutesCfg(), userID)

	w := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/ensure-default", nil)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Created bool `json:"created"`
		Org     struct {
			ID string `json:"id"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Created {
		t.Error("created = false on the first call, want true")
	}
	cleanupOrgRoute(t, db, body.Org.ID)
}

func TestEnsureDefaultOrganizationHandler_IsIdempotent(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()
	r := orgRoutesRouter(db, orgRoutesCfg(), userID)

	first := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/ensure-default", nil)
	var firstBody struct {
		Org struct {
			ID string `json:"id"`
		} `json:"organization"`
	}
	_ = json.Unmarshal(first.Body.Bytes(), &firstBody)
	cleanupOrgRoute(t, db, firstBody.Org.ID)

	second := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/ensure-default", nil)
	if second.Code != http.StatusOK {
		t.Fatalf("second call status = %d, want 200 (no write) (%s)", second.Code, second.Body.String())
	}
	var secondBody struct {
		Created bool `json:"created"`
		Org     struct {
			ID string `json:"id"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondBody); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if secondBody.Created {
		t.Error("created = true on the second call, want false")
	}
	if secondBody.Org.ID != firstBody.Org.ID {
		t.Errorf("second call returned a DIFFERENT team (%s vs %s) — calling twice must be free", secondBody.Org.ID, firstBody.Org.ID)
	}
}

// ── GET/PUT/DELETE /api/v1/organizations/:id ────────────────────────────────

func TestGetOrganizationHandler_NonMemberGets404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Private", "private-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), uuid.New().String())
	w := orgRoutesDo(t, r, http.MethodGet, "/api/v1/organizations/"+org.ID, nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

func TestGetOrganizationHandler_MemberReadsIt(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Readable", "readable-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), owner)
	w := orgRoutesDo(t, r, http.MethodGet, "/api/v1/organizations/"+org.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
}

func TestRenameOrganizationHandler_OwnerAndAdminBothAllowed(t *testing.T) {
	for _, role := range []string{"owner", "admin"} {
		t.Run(role, func(t *testing.T) {
			db := dbtesting.OpenDB(t)
			ctx := context.Background()
			owner := uuid.New().String()
			org, err := db.CreateOrganizationWithOwner(ctx, "Before", "before-"+uuid.New().String()[:8], owner)
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			cleanupOrgRoute(t, db, org.ID)
			caller := owner
			if role == "admin" {
				caller = dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
			}

			r := orgRoutesRouter(db, orgRoutesCfg(), caller)
			newSlug := "after-" + uuid.New().String()[:8]
			w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID, map[string]string{"name": "After", "slug": newSlug})
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
			}
			var got database.Organization
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if got.Name != "After" || got.Slug != newSlug {
				t.Errorf("org = %+v", got)
			}
		})
	}
}

// The Team page renames with the name alone: the stored slug stays, and the audit row records it unchanged. An older
// client that still sends a slug is held to its format, and a body with no name is refused.
//
// MUTATION CHECK: binding the slug as required again fails the name-only request (400); validating a slug that was
// not sent fails it too; skipping validation of a sent slug lets "Not A Slug" through.
func TestRenameOrganizationHandler_NameAloneKeepsTheSlug(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	slug := "kept-" + uuid.New().String()[:8]
	org, err := db.CreateOrganizationWithOwner(ctx, "Before", slug, owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	r := orgRoutesRouter(db, orgRoutesCfg(), owner)
	path := "/api/v1/organizations/" + org.ID

	w := orgRoutesDo(t, r, http.MethodPut, path, map[string]string{"name": "After"})
	if w.Code != http.StatusOK {
		t.Fatalf("name only: status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var got database.Organization
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.Name != "After" || got.Slug != slug {
		t.Errorf("answer = %+v, want name After and the stored slug %q", got, slug)
	}
	var to string
	if err := db.DB().QueryRow(`
		SELECT payload->'to'->>'slug' FROM org_audit_log
		 WHERE org_id = $1 AND action = 'org_renamed' ORDER BY occurred_at DESC LIMIT 1`, org.ID).Scan(&to); err != nil || to != slug {
		t.Errorf("org_renamed's to.slug = %q (%v), want the stored %q", to, err, slug)
	}

	for name, body := range map[string]any{
		"a malformed slug": map[string]string{"name": "After", "slug": "Not A Slug"},
		"an empty slug":    map[string]string{"name": "After", "slug": ""},
		"no name":          map[string]string{"slug": slug},
	} {
		if w := orgRoutesDo(t, r, http.MethodPut, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%s)", name, w.Code, w.Body.String())
		}
	}
	if stored, err := db.GetOrganizationByID(ctx, org.ID); err != nil || stored == nil || stored.Slug != slug {
		t.Errorf("after the refused requests the team is %+v (%v), want slug %q", stored, err, slug)
	}
}

func TestRenameOrganizationHandler_PlainMemberRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Name", "name-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := orgRoutesRouter(db, orgRoutesCfg(), member)
	w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID, map[string]string{"name": "New Name", "slug": "new-slug-x"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

func TestRenameOrganizationHandler_UnchangedSlugSkipsCollisionCheck(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	slug := "same-" + uuid.New().String()[:8]
	org, err := db.CreateOrganizationWithOwner(ctx, "Name", slug, owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), owner)
	w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID, map[string]string{"name": "Renamed", "slug": slug})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
}

func TestRenameOrganizationHandler_ChangedSlugColliding(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	takenSlug := "taken-rename-" + uuid.New().String()[:8]
	other, err := db.CreateOrganizationWithOwner(ctx, "Other", takenSlug, uuid.New().String())
	if err != nil {
		t.Fatalf("seed other: %v", err)
	}
	cleanupOrgRoute(t, db, other.ID)
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Mine", "mine-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed mine: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), owner)
	w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID, map[string]string{"name": "Mine", "slug": takenSlug})
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
	}
}

func TestDeleteOrganizationHandler_OwnerOnly(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Doomed", "doomed-route-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_organizations WHERE organization_id = $1`, org.ID) })
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), member)
	w := orgRoutesDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("admin delete status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

func TestDeleteOrganizationHandler_OwnerSucceeds(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Doomed", "doomed-route2-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_organizations WHERE organization_id = $1`, org.ID) })
	cleanupOrgRoute(t, db, org.ID)

	r := orgRoutesRouter(db, orgRoutesCfg(), owner)
	w := orgRoutesDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	got, err := db.GetOrganizationByID(ctx, org.ID)
	if err != nil {
		t.Fatalf("read after delete: %v", err)
	}
	if got != nil {
		t.Errorf("team still readable after delete: %+v", got)
	}
}

// ── POST /api/v1/organizations/:id/complete-onboarding ──────────────────────

func TestCompleteOnboardingHandler_OwnerOnlyAndIdempotentAudit(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Onboarding", "onboarding-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")

	adminRouter := orgRoutesRouter(db, orgRoutesCfg(), admin)
	if w := orgRoutesDo(t, adminRouter, http.MethodPost, "/api/v1/organizations/"+org.ID+"/complete-onboarding", nil); w.Code != http.StatusForbidden {
		t.Fatalf("admin call status = %d, want 403 (%s)", w.Code, w.Body.String())
	}

	ownerRouter := orgRoutesRouter(db, orgRoutesCfg(), owner)
	first := orgRoutesDo(t, ownerRouter, http.MethodPost, "/api/v1/organizations/"+org.ID+"/complete-onboarding", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("owner call status = %d, want 200 (%s)", first.Code, first.Body.String())
	}
	var firstOrg database.Organization
	_ = json.Unmarshal(first.Body.Bytes(), &firstOrg)
	if firstOrg.OnboardingCompletedAt == nil {
		t.Fatal("onboarding_completed_at is nil after completing onboarding")
	}

	// A second call is a no-op: no second audit row.
	second := orgRoutesDo(t, ownerRouter, http.MethodPost, "/api/v1/organizations/"+org.ID+"/complete-onboarding", nil)
	if second.Code != http.StatusOK {
		t.Fatalf("second call status = %d, want 200 (%s)", second.Code, second.Body.String())
	}

	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'onboarding_completed'`, org.ID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("onboarding_completed audit rows = %d, want exactly 1 (idempotent)", auditCount)
	}
}

func TestCreateOrganizationHandler_ErasedPersonIsRefused(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()
	if _, err := db.TombstoneUser(context.Background(), userID); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, userID) })
	r := orgRoutesRouter(db, orgRoutesCfg(), userID)
	w := orgRoutesDo(t, r, http.MethodPost, "/api/v1/organizations", map[string]string{"name": "Gone", "slug": "gone-" + uuid.New().String()[:8]})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Code != "ACCOUNT_DELETED" {
		t.Errorf("code = %q, want ACCOUNT_DELETED", body.Code)
	}
}
