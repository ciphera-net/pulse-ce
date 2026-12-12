package api

// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry) — the two erase-blockers
// reads: ciphera-id's service-to-service check and the settings screen's own
// session-scoped preview. DB-backed; self-skips without TEST_DATABASE_URL.

import (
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

const eraseBlockersSecret = "test-internal-secret"

func eraseBlockersRouter(db *database.Client) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(&config.Config{InternalSecretID: eraseBlockersSecret}))
	g.GET("/users/:user_id/erase-blockers", InternalErasureBlockersHandler(db))
	return r
}

func doEraseBlockers(t *testing.T, r *gin.Engine, userID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/internal/users/"+userID+"/erase-blockers", nil)
	req.Header.Set("X-Internal-Secret", eraseBlockersSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

type erasureBlockersBody struct {
	Organizations []SoleOwnerOrgEntry `json:"organizations"`
}

func TestEraseBlockersHandlerEmptyWhenNoBlockers(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := uuid.New().String()

	w := doEraseBlockers(t, eraseBlockersRouter(db), userID)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body erasureBlockersBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Organizations == nil || len(body.Organizations) != 0 {
		t.Errorf("organizations = %#v, want a non-nil empty list", body.Organizations)
	}
}

func TestEraseBlockersHandlerRejectsNonUUID(t *testing.T) {
	db := dbtesting.OpenDB(t)
	w := doEraseBlockers(t, eraseBlockersRouter(db), "not-a-uuid")
	if w.Code != http.StatusBadRequest {
		t.Errorf("code = %d, want 400", w.Code)
	}
}

func TestEraseBlockersHandlerMissingSecret(t *testing.T) {
	db := dbtesting.OpenDB(t)
	req := httptest.NewRequest(http.MethodGet, "/internal/users/"+uuid.New().String()+"/erase-blockers", nil)
	w := httptest.NewRecorder()
	eraseBlockersRouter(db).ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401 without the internal secret", w.Code)
	}
}

// The sole-owner rule's two branches — transfer_ownership when another admin
// could take over, delete_workspace when nobody could — and the contents
// this endpoint reads alongside them (live sites, billing).
func TestEraseBlockersHandlerReturnsSoleOwnedTeamWithContents(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")
	dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, plan_id, billing_interval, pageview_limit, subscription_status, billing_country, created_at, updated_at)
		VALUES ($1, 'solo', 'month', 100000, 'active', 'BE', NOW(), NOW())`, org); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })

	w := doEraseBlockers(t, eraseBlockersRouter(db), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body erasureBlockersBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Organizations) != 1 {
		t.Fatalf("organizations = %d, want 1", len(body.Organizations))
	}
	entry := body.Organizations[0]
	if entry.ID != org {
		t.Errorf("ID = %q, want %q", entry.ID, org)
	}
	if entry.ActionRequired != orgActionTransferOwnership {
		t.Errorf("ActionRequired = %q, want %q — an admin exists to promote", entry.ActionRequired, orgActionTransferOwnership)
	}
	if len(entry.PromotableAdmins) != 1 || entry.PromotableAdmins[0] != admin {
		t.Errorf("PromotableAdmins = %v, want [%s]", entry.PromotableAdmins, admin)
	}
	if entry.Contents == nil {
		t.Fatal("Contents = nil, want a populated read")
	}
	if entry.Contents.SiteCount != 1 || len(entry.Contents.Domains) != 1 {
		t.Errorf("Contents = %+v, want one site", entry.Contents)
	}
	if entry.Contents.PlanID != "solo" || entry.Contents.SubscriptionStatus != "active" {
		t.Errorf("Contents billing = %+v, want plan solo/active", entry.Contents)
	}
}

// The alone-owner case: no admin, so the caller must be told to delete the
// team rather than transfer it, and Contents is a populated EMPTY read
// (never nil) for a team with nothing in it.
func TestEraseBlockersHandlerAloneOwnerIsDeleteWorkspace(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	w := doEraseBlockers(t, eraseBlockersRouter(db), owner)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body erasureBlockersBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Organizations) != 1 {
		t.Fatalf("organizations = %d, want 1", len(body.Organizations))
	}
	entry := body.Organizations[0]
	if entry.ActionRequired != orgActionDeleteWorkspace {
		t.Errorf("ActionRequired = %q, want %q", entry.ActionRequired, orgActionDeleteWorkspace)
	}
	if entry.Contents == nil {
		t.Fatal("Contents = nil, want a populated (empty) read")
	}
	if entry.Contents.SiteCount != 0 || len(entry.Contents.Domains) != 0 {
		t.Errorf("Contents = %+v, want an empty read", entry.Contents)
	}
}

// A per-team contents read failure must leave THAT entry's Contents nil —
// logged, never a zero struct that reads as "nothing to lose" — while the
// rest of the entry (and the 200) survives. Fault injection mirrors
// TestBillingOrgDeleteBillingReadErrorAborts: a real Postgres error, not a
// mock.
func TestEraseBlockersContentsNilOnReadFailure(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	if _, err := db.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, plan_id, billing_interval, pageview_limit, subscription_status, billing_country, created_at, updated_at)
		VALUES ($1, 'solo', 'month', 100000, 'active', 'BE', NOW(), NOW())`, org); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })

	if _, err := db.DB().Exec(`ALTER TABLE organization_billing RENAME COLUMN plan_id TO plan_id_broken`); err != nil {
		t.Fatalf("inject fault: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := db.DB().Exec(`ALTER TABLE organization_billing RENAME COLUMN plan_id_broken TO plan_id`); err != nil {
			t.Fatalf("RESTORE FAULT INJECTION FAILED — schema left broken: %v", err)
		}
	}
	defer restore()

	w := doEraseBlockers(t, eraseBlockersRouter(db), owner)
	restore()

	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 even when a team's contents could not be read (%s)", w.Code, w.Body.String())
	}
	var raw struct {
		Organizations []map[string]any `json:"organizations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(raw.Organizations) != 1 {
		t.Fatalf("organizations = %d, want 1", len(raw.Organizations))
	}
	if _, present := raw.Organizations[0]["contents"]; present {
		t.Errorf("contents key present = %v, want ABSENT (omitempty on a nil pointer) — a read failure must never look like an empty team", raw.Organizations[0]["contents"])
	}
	if raw.Organizations[0]["id"] != org {
		t.Errorf("id = %v, want %q — the rest of the entry must survive a contents failure", raw.Organizations[0]["id"], org)
	}
}

func deletionPreviewRouter(t *testing.T, db *database.Client, userID string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// Stands in for AuthMiddleware + RequireAuth, and — deliberately — ALSO
	// sets an organizationID/X-Pulse-Team, exactly as a real session with an
	// active team would. DeletionPreviewHandler must ignore both: what an
	// account owns is not scoped to whichever team happens to be active.
	auth := func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Set("organizationID", uuid.New().String())
		c.Request.Header.Set("X-Pulse-Team", uuid.New().String())
	}
	r.GET("/api/v1/account/deletion-preview", auth, DeletionPreviewHandler(db))
	return r
}

func TestDeletionPreviewHandlerUnauthorizedWithoutSession(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := deletionPreviewRouter(t, db, "")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/account/deletion-preview", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("code = %d, want 401 with no session", w.Code)
	}
}

// The settings screen's own read must answer the SAME thing the internal
// erase-blockers route does for the same person, and must not be scoped by
// the active team a session happens to carry (see deletionPreviewRouter).
func TestDeletionPreviewHandlerMatchesErasureBlockersAndIgnoresActiveTeam(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	owner := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")

	internalW := doEraseBlockers(t, eraseBlockersRouter(db), owner)
	var internalBody erasureBlockersBody
	if err := json.Unmarshal(internalW.Body.Bytes(), &internalBody); err != nil {
		t.Fatalf("decode internal: %v", err)
	}

	r := deletionPreviewRouter(t, db, owner)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/account/deletion-preview", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var previewBody erasureBlockersBody
	if err := json.Unmarshal(w.Body.Bytes(), &previewBody); err != nil {
		t.Fatalf("decode preview: %v", err)
	}

	if len(previewBody.Organizations) != 1 || len(internalBody.Organizations) != 1 {
		t.Fatalf("internal = %d, preview = %d, want 1 each", len(internalBody.Organizations), len(previewBody.Organizations))
	}
	if previewBody.Organizations[0].ID != internalBody.Organizations[0].ID {
		t.Errorf("preview names %q, internal names %q — the two reads must agree",
			previewBody.Organizations[0].ID, internalBody.Organizations[0].ID)
	}
	if previewBody.Organizations[0].ID != org {
		t.Errorf("preview named %q, want the owned team %q — an unrelated active team must not change this", previewBody.Organizations[0].ID, org)
	}
}
