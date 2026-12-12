package api

// PULSE-92 Phase 5 (§3, §5): handler tests for the five invite-link routes.
// DB-backed; self-skips without TEST_DATABASE_URL. Selected in CI by the
// TestCreateInviteLinkHandler/TestListInviteLinksHandler/TestUpdateInviteLinkHandler/
// TestRevokeInviteLinkHandler/TestGetInviteLinkPreviewHandler/TestAcceptInviteLinkHandler
// prefixes in .woodpecker/test.yml.
//
// TestParseExpiresIn_AllOptions, TestCreateInviteLinkHandler_NoAuth,
// TestCreateInviteLinkHandler_BadRequest_MissingFields,
// TestCreateInviteLinkHandler_InvalidRole, TestCreateInviteLinkHandler_InvalidExpiresIn,
// TestGetInviteLinkPreviewHandler_NoCode and TestAcceptInviteLinkHandler_NoAuth are
// this repo's versions of ciphera-id's own ten invite-link tests (design §9's
// "what the ID tests become") — same behaviour, adapted to Pulse's route
// shapes, RBAC and test harness (orgRoutesRouter's c.Set("userID", ...)
// stand-in rather than a signed JWT, the same shape organizations_test.go
// already uses).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func inviteRoutesHMACKey() []byte { return []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") }
func inviteRoutesEncKey() []byte  { return []byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb") }

// inviteRoutesCfg carries the two invite-link keys every handler in this
// file needs — organizations_test.go's own helper leaves them nil, which is
// fine for its routes but would make every encrypt/decrypt call here fail.
func inviteRoutesCfg() *config.Config {
	return &config.Config{
		FrontendURL:             "http://localhost:3000",
		InviteLinkHMACKey:       inviteRoutesHMACKey(),
		InviteLinkEncryptionKey: inviteRoutesEncKey(),
	}
}

// inviteRoutesRouter mounts all five invite-link routes. The public preview
// and accept carry no rate limiter here — that middleware is wired in
// cmd/server/main.go, not in the handler, and is exercised by its own test.
func inviteRoutesRouter(db *database.Client, cfg *config.Config, userID string) *gin.Engine {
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
	g.GET("/:id/invite-links", ListInviteLinksHandler(db, cfg))
	g.POST("/:id/invite-links", CreateInviteLinkHandler(db, cfg))
	g.PATCH("/:id/invite-links/:linkId", UpdateInviteLinkHandler(db, cfg))
	g.DELETE("/:id/invite-links/:linkId", RevokeInviteLinkHandler(db, cfg))

	r.GET("/api/v1/invite-links/:code", GetInviteLinkPreviewHandler(db, cfg))

	accept := r.Group("/api/v1/invite-links")
	accept.Use(auth)
	accept.POST("/:code/accept", AcceptInviteLinkHandler(db, cfg, nil))

	return r
}

func inviteRoutesDo(t *testing.T, r *gin.Engine, method, path string, body interface{}) *httptest.ResponseRecorder {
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

// seedInviteRoutesOrg creates a live team with an owner, an admin and a
// plain member — the three RBAC positions every invite-link route branches
// on — and registers cleanup.
func seedInviteRoutesOrg(t *testing.T, db *database.Client) (orgID, owner, admin, member string) {
	t.Helper()
	ctx := context.Background()
	owner = uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Invite Routes Org", "invite-routes-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed org: %v", err)
	}
	t.Cleanup(func() {
		db.DB().Exec(`DELETE FROM iris_outbox WHERE dedup_key LIKE $1`, "team_member_joined_via_link:"+org.ID+":%")
		db.DB().Exec(`DELETE FROM organization_invite_links WHERE organization_id = $1`, org.ID)
		db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, org.ID)
		db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, org.ID)
		db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org.ID)
		db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, org.ID)
	})
	admin = dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
	member = dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")
	return org.ID, owner, admin, member
}

// ── parseExpiresIn (ported verbatim from ciphera-id) ────────────────────────

func TestParseExpiresIn_AllOptions(t *testing.T) {
	cases := []struct {
		input string
		want  time.Duration
	}{
		{"1h", time.Hour},
		{"24h", 24 * time.Hour},
		{"7d", 168 * time.Hour},
		{"30d", 720 * time.Hour},
		{"never", 168 * time.Hour},
		{"", 168 * time.Hour},
		{"99y", 168 * time.Hour},
	}
	for _, tc := range cases {
		if got := parseExpiresIn(tc.input); got != tc.want {
			t.Errorf("parseExpiresIn(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

// ── POST /api/v1/organizations/:id/invite-links ─────────────────────────────

func TestCreateInviteLinkHandler_NoAuth(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), "")
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+uuid.New().String()+"/invite-links",
		map[string]string{"name": "Team invite", "role": "member", "expires_in": "7d"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (%s)", w.Code, w.Body.String())
	}
}

// The three tests below need a REAL org with the caller as a real member —
// unlike ciphera-id, whose RBAC lookup happens AFTER body validation,
// Pulse's own order (requireOrgMembership before ShouldBindJSON, the same
// order every other §3 route uses) means a caller pointed at a non-existent
// team 404s before its body is ever read, which would make these into 404
// tests instead of the 400 tests they are meant to be.

func TestCreateInviteLinkHandler_BadRequest_MissingFields(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
		map[string]string{"name": "Team invite"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestCreateInviteLinkHandler_InvalidRole(t *testing.T) {
	for _, role := range []string{"superadmin", "owner"} {
		t.Run(role, func(t *testing.T) {
			db := dbtesting.OpenDB(t)
			org, owner, _, _ := seedInviteRoutesOrg(t, db)
			r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
			w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
				map[string]string{"name": "Team invite", "role": role, "expires_in": "7d"})
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 for role=%q (%s)", w.Code, role, w.Body.String())
			}
		})
	}
}

func TestCreateInviteLinkHandler_InvalidExpiresIn(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
		map[string]string{"name": "Team invite", "role": "member", "expires_in": "never"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestCreateInviteLinkHandler_NonMemberGets404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, _, _, _ := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), uuid.New().String())
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
		map[string]string{"name": "Team invite", "role": "member", "expires_in": "7d"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

func TestCreateInviteLinkHandler_PlainMemberIsForbidden(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, _, _, member := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), member)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
		map[string]string{"name": "Team invite", "role": "member", "expires_in": "7d"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

func TestCreateInviteLinkHandler_AdminSucceedsAndAudits(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, _, admin, _ := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), admin)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
		map[string]string{"name": "Team invite", "role": "member", "expires_in": "7d"})
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	var link database.InviteLink
	if err := json.Unmarshal(w.Body.Bytes(), &link); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if link.Code == "" {
		t.Error("Code is empty on the creation response — the raw code must be surfaced exactly once")
	}
	if link.URL == "" || link.URL[len(link.URL)-len(link.Code):] != link.Code {
		t.Errorf("URL = %q, want it to end with the code %q", link.URL, link.Code)
	}
	if link.CreatedBy == nil || *link.CreatedBy != admin {
		t.Errorf("CreatedBy = %v, want %q", link.CreatedBy, admin)
	}

	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'invite_link_created'`, org).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("invite_link_created audit rows = %d, want 1", auditCount)
	}
}

func TestCreateInviteLinkHandler_LinkLimit(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, _ := seedInviteRoutesOrg(t, db)

	for i := 0; i < database.MaxInviteLinksPerOrg; i++ {
		code, err := database.GenerateInviteCode()
		if err != nil {
			t.Fatalf("generate code: %v", err)
		}
		link := &database.InviteLink{
			OrganizationID: org,
			Name:           "Filler",
			Role:           "member",
			ExpiresAt:      time.Now().Add(time.Hour),
			CreatedBy:      &owner,
		}
		if err := db.CreateInviteLink(ctx, link, code, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
			t.Fatalf("seed link %d: %v", i, err)
		}
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/organizations/"+org+"/invite-links",
		map[string]string{"name": "One too many", "role": "member", "expires_in": "7d"})
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Error != "LINK_LIMIT" {
		t.Errorf("error = %q, want LINK_LIMIT", body.Error)
	}
}

// ── GET /api/v1/organizations/:id/invite-links ──────────────────────────────

// TestListInviteLinksHandler_Works pins the list read — PULSE-94 Phase 7
// deleted TEAM_WRITES, so there is only one mode to prove this in now (it
// used to run this same body under both "id" and "pulse", since reads
// worked in either).
func TestListInviteLinksHandler_Works(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "Existing", Role: "member", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/organizations/"+org+"/invite-links", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		InviteLinks []database.InviteLink `json:"invite_links"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.InviteLinks) != 1 {
		t.Fatalf("len(invite_links) = %d, want 1", len(body.InviteLinks))
	}
	if body.InviteLinks[0].Code != "" {
		t.Errorf("Code = %q, want empty on a list response", body.InviteLinks[0].Code)
	}
	if body.InviteLinks[0].URL == "" {
		t.Error("URL is empty, want the rebuilt shareable link")
	}
}

func TestListInviteLinksHandler_PlainMemberIsForbidden(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, _, _, member := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), member)
	w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/organizations/"+org+"/invite-links", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

// ── PATCH /api/v1/organizations/:id/invite-links/:linkId ────────────────────

func TestUpdateInviteLinkHandler_PartialUpdateWritesNoAuditRow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, admin, _ := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "Existing", Role: "member", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), admin)
	w := inviteRoutesDo(t, r, http.MethodPatch, "/api/v1/organizations/"+org+"/invite-links/"+link.ID,
		map[string]interface{}{"max_uses": 3})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var updated database.InviteLink
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if updated.MaxUses == nil || *updated.MaxUses != 3 {
		t.Errorf("MaxUses = %v, want 3", updated.MaxUses)
	}

	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND resource_type = 'invite_link'`, org).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 0 {
		t.Errorf("audit rows after an update = %d, want 0 (§6 decision 6: no audit label for an edit)", auditCount)
	}
}

func TestUpdateInviteLinkHandler_UnknownIDIs404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodPatch, "/api/v1/organizations/"+org+"/invite-links/"+uuid.New().String(),
		map[string]interface{}{"name": "New name"})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

// ── DELETE /api/v1/organizations/:id/invite-links/:linkId ───────────────────

func TestRevokeInviteLinkHandler_SucceedsAndAudits(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "Existing", Role: "member", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org+"/invite-links/"+link.ID, nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", w.Code, w.Body.String())
	}

	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'invite_link_revoked'`, org).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("invite_link_revoked audit rows = %d, want 1", auditCount)
	}
}

func TestRevokeInviteLinkHandler_UnknownIDIs404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), owner)
	w := inviteRoutesDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org+"/invite-links/"+uuid.New().String(), nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

// ── GET /api/v1/invite-links/:code (public preview) ─────────────────────────

func TestGetInviteLinkPreviewHandler_NoCode(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), "")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/invite-links/", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code == http.StatusOK {
		t.Errorf("expected non-200 for a missing code segment, got %d", w.Code)
	}
}

func TestGetInviteLinkPreviewHandler_UnknownCodeIs404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), "")
	w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/invite-links/NOSUCHCODE12", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

func TestGetInviteLinkPreviewHandler_ActiveLinkReturnsThePreviewShape(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "Come join", Role: "member", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), "")
	w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/invite-links/"+rawCode, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID   string `json:"organization_id"`
		OrganizationName string `json:"organization_name"`
		Role             string `json:"role"`
		Name             string `json:"name"`
		Code             string `json:"code"`
		UseCount         int    `json:"use_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.OrganizationID != org {
		t.Errorf("organization_id = %q, want %q", body.OrganizationID, org)
	}
	if body.Role != "member" || body.Name != "Come join" {
		t.Errorf("role/name = %q/%q, want member/Come join", body.Role, body.Name)
	}
	if body.Code != "" {
		t.Error("the public preview must never include the raw code")
	}
	if w.Body.String() != "" && bytes.Contains(w.Body.Bytes(), []byte(`"use_count"`)) {
		t.Error("the public preview must never include use_count (pre-auth)")
	}
}

func TestGetInviteLinkPreviewHandler_RevokedExpiredExhausted(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, _ := seedInviteRoutesOrg(t, db)

	mk := func(t *testing.T) (string, *database.InviteLink) {
		t.Helper()
		code, err := database.GenerateInviteCode()
		if err != nil {
			t.Fatalf("generate code: %v", err)
		}
		l := &database.InviteLink{OrganizationID: org, Name: "x", Role: "member", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
		if err := db.CreateInviteLink(ctx, l, code, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
			t.Fatalf("seed link: %v", err)
		}
		return code, l
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), "")

	t.Run("revoked", func(t *testing.T) {
		code, l := mk(t)
		if err := db.RevokeInviteLink(ctx, l.ID, org); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/invite-links/"+code, nil)
		assertGoneReason(t, w, "revoked")
	})

	t.Run("expired", func(t *testing.T) {
		code, l := mk(t)
		if _, err := db.DB().Exec(`UPDATE organization_invite_links SET expires_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, l.ID); err != nil {
			t.Fatalf("backdate: %v", err)
		}
		w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/invite-links/"+code, nil)
		assertGoneReason(t, w, "expired")
	})

	t.Run("exhausted", func(t *testing.T) {
		code, l := mk(t)
		one := 1
		if _, err := db.DB().Exec(`UPDATE organization_invite_links SET max_uses = $2, use_count = 1 WHERE id = $1`, l.ID, one); err != nil {
			t.Fatalf("exhaust: %v", err)
		}
		w := inviteRoutesDo(t, r, http.MethodGet, "/api/v1/invite-links/"+code, nil)
		assertGoneReason(t, w, "exhausted")
	})
}

func assertGoneReason(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	if w.Code != http.StatusGone {
		t.Fatalf("status = %d, want 410 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Reason != want {
		t.Errorf("reason = %q, want %q", body.Reason, want)
	}
}

// ── POST /api/v1/invite-links/:code/accept ──────────────────────────────────

func TestAcceptInviteLinkHandler_NoAuth(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), "")
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/invite-links/SOMECODE123/accept", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (%s)", w.Code, w.Body.String())
	}
}

func TestAcceptInviteLinkHandler_UnknownCodeIs404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := inviteRoutesRouter(db, inviteRoutesCfg(), uuid.New().String())
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/invite-links/NOSUCHCODE12/accept", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

func TestAcceptInviteLinkHandler_SuccessAddsMemberAndAudits(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, _ := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "Come join", Role: "admin", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	newUser := uuid.New().String()
	r := inviteRoutesRouter(db, inviteRoutesCfg(), newUser)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/invite-links/"+rawCode+"/accept", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID string `json:"organization_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.OrganizationID != org {
		t.Errorf("organization_id = %q, want %q", body.OrganizationID, org)
	}

	slug, exists, err := db.GetOrgMemberRoleSlug(ctx, org, newUser)
	if err != nil || !exists || slug != "admin" {
		t.Errorf("member role = (slug=%q exists=%v err=%v), want (admin true nil)", slug, exists, err)
	}

	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'member_added'`, org).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("member_added audit rows = %d, want 1", auditCount)
	}
}

// TestAcceptInviteLinkHandler_TellsTheOtherOwnersAndAdmins: the join's email (copy round 18) against the real schema.
// Iris is not configured in tests, so a produce spools: the request lands in iris_outbox, read back here. Selected in CI
// by the baseline's TestAcceptInviteLinkHandler.*.
//
// MUST FAIL ON: no email on a join, the team fan-out, a member told, the person who joined told (an admin link makes
// them an admin), a payload without the link's role or the day.
func TestAcceptInviteLinkHandler_TellsTheOtherOwnersAndAdmins(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, admin, _ := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "Agency", Role: "admin", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	newUser := uuid.New().String()
	w := inviteRoutesDo(t, inviteRoutesRouter(db, inviteRoutesCfg(), newUser), http.MethodPost, "/api/v1/invite-links/"+rawCode+"/accept", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}

	rows, err := db.DB().QueryContext(ctx, `SELECT request FROM iris_outbox WHERE dedup_key LIKE $1`, "team_member_joined_via_link:"+org+":%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type produced struct {
		TypeKey    string `json:"type_key"`
		FanOutOrg  bool   `json:"fan_out_org"`
		Recipients []struct {
			SubjectRef string `json:"subject_ref"`
		} `json:"recipients"`
		Payload map[string]string `json:"payload"`
	}
	var got []produced
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p produced
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("a join spooled %d events, want 1", len(got))
	}
	var to []string
	for _, r := range got[0].Recipients {
		to = append(to, r.SubjectRef)
	}
	sort.Strings(to)
	want := []string{owner, admin}
	sort.Strings(want)
	if got[0].TypeKey != "team_member_joined_via_link" || got[0].FanOutOrg || strings.Join(to, ",") != strings.Join(want, ",") {
		t.Errorf("produced %+v, want team_member_joined_via_link to the owner and the admin by name, no fan-out, "+
			"never the member or the person who joined", got[0])
	}
	if got[0].Payload["user_id"] != newUser || got[0].Payload["role"] != "admin" || got[0].Payload["joined_on"] != time.Now().UTC().Format(time.DateOnly) {
		t.Errorf("payload %v, want the member who joined, the link's role and today (UTC)", got[0].Payload)
	}
}

func TestAcceptInviteLinkHandler_AlreadyMemberIs409(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, owner, _, member := seedInviteRoutesOrg(t, db)
	rawCode, err := database.GenerateInviteCode()
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	link := &database.InviteLink{OrganizationID: org, Name: "x", Role: "member", ExpiresAt: time.Now().Add(time.Hour), CreatedBy: &owner}
	if err := db.CreateInviteLink(ctx, link, rawCode, inviteRoutesHMACKey(), inviteRoutesEncKey()); err != nil {
		t.Fatalf("seed link: %v", err)
	}

	r := inviteRoutesRouter(db, inviteRoutesCfg(), member)
	w := inviteRoutesDo(t, r, http.MethodPost, "/api/v1/invite-links/"+rawCode+"/accept", nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
	}
}

// ── InviteLinkPreviewRateLimitMiddleware (§3: 20/min per SHA-256(client IP)) ─

func TestInviteLinkPreviewRateLimitMiddleware_TwentyPerMinutePerIPFixedWindow(t *testing.T) {
	mr, rdb := quotaRedis(t)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/v1/invite-links/:code", InviteLinkPreviewRateLimitMiddleware(rdb), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	doReq := func(ip string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/invite-links/SOMECODE123", nil)
		req.RemoteAddr = ip + ":12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	for i := 0; i < inviteLinkPreviewRateLimit; i++ {
		if code := doReq("203.0.113.5"); code != http.StatusOK {
			t.Fatalf("request %d from the first IP: status = %d, want 200", i+1, code)
		}
	}
	if code := doReq("203.0.113.5"); code != http.StatusTooManyRequests {
		t.Fatalf("the 21st request in one minute: status = %d, want 429", code)
	}

	// A different client IP hashes to a different bucket key and is
	// unaffected by the first IP's limit.
	if code := doReq("198.51.100.9"); code != http.StatusOK {
		t.Fatalf("a different IP's first request: status = %d, want 200", code)
	}

	// The window is FIXED (§3), not sliding: advancing past it resets the
	// bucket rather than requiring individual requests to age out.
	mr.FastForward(61 * time.Second)
	if code := doReq("203.0.113.5"); code != http.StatusOK {
		t.Fatalf("after the 60s window elapses: status = %d, want 200", code)
	}
}
