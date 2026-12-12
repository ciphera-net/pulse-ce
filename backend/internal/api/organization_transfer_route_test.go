//go:build !community

package api

// PULSE-92 Phase 5 (§3, §4): the CUSTOMER transfer-ownership route. DB-backed;
// self-skips without TEST_DATABASE_URL.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/identity"
)

// alwaysExistsIdentityServer answers UserExists positively for everyone —
// the common case for tests whose subject is the transfer transaction, not
// the ghost gate.
func alwaysExistsIdentityServer(t *testing.T) *identity.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return identity.New(srv.URL, "s")
}

func neverExistsIdentityServer(t *testing.T) *identity.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"no such user"}`))
	}))
	t.Cleanup(srv.Close)
	return identity.New(srv.URL, "s")
}

func transferRouter(db *database.Client, idc *identity.Client, userID string) *gin.Engine {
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
	g.POST("/:id/transfer-ownership", TransferOwnershipHandler(db, cfg, idc))
	return r
}

func transferDo(t *testing.T, r *gin.Engine, orgID string, targetUserID string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"target_user_id": targetUserID})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations/"+orgID+"/transfer-ownership", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestTransferOwnershipHandler_Success(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-transfer-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := transferRouter(db, alwaysExistsIdentityServer(t), owner)
	w := transferDo(t, r, org.ID, target)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}

	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, target); slug != "owner" {
		t.Errorf("target's role = %q, want owner", slug)
	}
	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, owner); slug != "member" {
		t.Errorf("former owner's role = %q, want member", slug)
	}
	var auditCount int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM org_audit_log WHERE org_id = $1 AND action = 'ownership_transferred'`, org.ID).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if auditCount != 1 {
		t.Errorf("ownership_transferred audit rows = %d, want 1", auditCount)
	}
}

func TestTransferOwnershipHandler_RefusesSelfTransfer(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-self-transfer-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := transferRouter(db, alwaysExistsIdentityServer(t), owner)
	w := transferDo(t, r, org.ID, owner)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestTransferOwnershipHandler_RefusesNonOwnerCaller(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-nonowner-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := transferRouter(db, alwaysExistsIdentityServer(t), admin)
	w := transferDo(t, r, org.ID, target)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
}

func TestTransferOwnershipHandler_RefusesNonMemberTarget(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-nonmember-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	r := transferRouter(db, alwaysExistsIdentityServer(t), owner)
	w := transferDo(t, r, org.ID, uuid.New().String())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

// TestTransferOwnershipHandler_RefusesAGhostTarget pins §3's ghost gate: a
// target that IS a member row but the identity provider authoritatively does
// not know must be refused with 404, never silently promoted.
func TestTransferOwnershipHandler_RefusesAGhostTarget(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-ghost-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	target := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := transferRouter(db, neverExistsIdentityServer(t), owner)
	w := transferDo(t, r, org.ID, target)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, owner); slug != "owner" {
		t.Errorf("owner's role changed to %q despite the refusal", slug)
	}
}
