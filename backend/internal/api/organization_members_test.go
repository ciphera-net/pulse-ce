package api

// PULSE-92 Phase 5 (§3): handler tests for organization_members.go — members
// list, remove member, leave. DB-backed; self-skips without
// TEST_DATABASE_URL.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func orgMembersRouter(db *database.Client, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := orgRoutesCfg()
	r := gin.New()
	auth := func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Next()
	}
	g := r.Group("/api/v1/organizations")
	g.Use(auth)
	g.GET("/:id/members", ListOrganizationMembersHandler(db))
	g.DELETE("/:id/members/:userId", RemoveOrganizationMemberHandler(db, cfg, nil))
	g.POST("/:id/leave", LeaveOrganizationHandler(db, cfg, nil))
	return r
}

func orgMembersDo(t *testing.T, r *gin.Engine, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// ── GET /api/v1/organizations/:id/members ───────────────────────────────────

func TestListOrganizationMembersHandler_AnyMemberCanRead(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-members-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := orgMembersRouter(db, member)
	w := orgMembersDo(t, r, http.MethodGet, "/api/v1/organizations/"+org.ID+"/members")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Members []database.OrgMemberRoute `json:"members"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Members) != 2 {
		t.Fatalf("got %d members, want 2", len(body.Members))
	}
	raw := w.Body.String()
	if bytesContains(raw, "user_email") {
		t.Errorf("response leaked user_email: %s", raw)
	}
}

func TestListOrganizationMembersHandler_NonMemberGets404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Private", "private-members-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgMembersRouter(db, uuid.New().String())
	w := orgMembersDo(t, r, http.MethodGet, "/api/v1/organizations/"+org.ID+"/members")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

func bytesContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// ── DELETE /api/v1/organizations/:id/members/:userId ────────────────────────

func TestRemoveOrganizationMemberHandler_RefusesSelfRemoval(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-self-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgMembersRouter(db, owner)
	w := orgMembersDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID+"/members/"+owner)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestRemoveOrganizationMemberHandler_RefusesRemovingTheOwner(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-owner-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")

	r := orgMembersRouter(db, admin)
	w := orgMembersDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID+"/members/"+owner)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

func TestRemoveOrganizationMemberHandler_RefusesAPlainMemberCaller(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-plain-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := orgMembersRouter(db, member)
	w := orgMembersDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID+"/members/"+target)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

func TestRemoveOrganizationMemberHandler_OwnerRemovesAMemberSuccessfully(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-remove-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := orgMembersRouter(db, owner)
	w := orgMembersDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID+"/members/"+target)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", w.Code, w.Body.String())
	}

	if _, exists, err := db.GetOrgMemberRoleSlug(ctx, org.ID, target); err != nil || exists {
		t.Errorf("target still a member after removal (exists=%v err=%v)", exists, err)
	}
	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'member_removed'`, org.ID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("member_removed audit rows = %d, want 1", auditCount)
	}
}

func TestRemoveOrganizationMemberHandler_UnknownTargetIs404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-unknown-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgMembersRouter(db, owner)
	w := orgMembersDo(t, r, http.MethodDelete, "/api/v1/organizations/"+org.ID+"/members/"+uuid.New().String())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

// ── POST /api/v1/organizations/:id/leave ────────────────────────────────────

func TestLeaveOrganizationHandler_OwnerRefusedWithTransferMessage(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-leave-owner-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgMembersRouter(db, owner)
	w := orgMembersDo(t, r, http.MethodPost, "/api/v1/organizations/"+org.ID+"/leave")
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Error != leaveBlockedMessage {
		t.Errorf("error = %q, want %q", body.Error, leaveBlockedMessage)
	}
	if _, exists, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, owner); !exists {
		t.Error("owner's membership was removed despite the refusal")
	}
}

func TestLeaveOrganizationHandler_MemberLeavesSuccessfully(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-leave-member-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := orgMembersRouter(db, member)
	w := orgMembersDo(t, r, http.MethodPost, "/api/v1/organizations/"+org.ID+"/leave")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", w.Code, w.Body.String())
	}
	if _, exists, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, member); exists {
		t.Error("member still has a membership row after leaving")
	}
	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'member_left'`, org.ID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("member_left audit rows = %d, want 1", auditCount)
	}
}

func TestLeaveOrganizationHandler_NonMemberGets404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-leave-non-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := orgMembersRouter(db, uuid.New().String())
	w := orgMembersDo(t, r, http.MethodPost, "/api/v1/organizations/"+org.ID+"/leave")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}
