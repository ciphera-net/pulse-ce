//go:build !community

package api

// PULSE-92 Phase 5 (§3, §4): the OPERATOR ownership-transfer route, reached
// from Warden's admin surface. Mirrors admin_internal_test.go's router shape:
// auth lives on the group, not the handler. DB-backed; self-skips without
// TEST_DATABASE_URL.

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

func adminTransferRouter(db *database.Client, cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	ga.POST("/orgs/:id/transfer-ownership", AdminTransferOwnershipHandler(db, cfg))
	return r
}

func adminTransferDo(t *testing.T, r *gin.Engine, secret, operatorID, orgID, targetUserID string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"target_user_id": targetUserID})
	req := httptest.NewRequest(http.MethodPost, "/internal/admin/orgs/"+orgID+"/transfer-ownership", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", secret)
	if operatorID != "" {
		req.Header.Set(OperatorIDHeader, operatorID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestAdminTransferOwnershipHandler_Success(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-admin-transfer-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
	operatorID := uuid.New().String()

	r := adminTransferRouter(db, cfg)
	w := adminTransferDo(t, r, testInternalSecret, operatorID, org.ID, admin)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID string `json:"organization_id"`
		NewOwnerUserID string `json:"new_owner_user_id"`
		FromUserID     string `json:"from_user_id"`
		FilledVacancy  bool   `json:"filled_vacancy"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.NewOwnerUserID != admin || body.FromUserID != owner || body.FilledVacancy {
		t.Errorf("body = %+v", body)
	}
	if slug, _, _ := db.GetOrgMemberRoleSlug(ctx, org.ID, admin); slug != "owner" {
		t.Errorf("target's role = %q, want owner", slug)
	}

	var actorID, action string
	if err := db.DB().QueryRow(`SELECT actor_id, action FROM org_audit_log WHERE org_id = $1 AND action = 'ownership_transferred'`, org.ID).
		Scan(&actorID, &action); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if actorID != operatorID {
		t.Errorf("audit actor_id = %q, want the operator id %q", actorID, operatorID)
	}
}

func TestAdminTransferOwnershipHandler_RefusesAPlainMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-admin-refuse-"+uuid.New().String()[:8], uuid.New().String())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	r := adminTransferRouter(db, cfg)
	w := adminTransferDo(t, r, testInternalSecret, uuid.New().String(), org.ID, member)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Error != "target_not_an_admin" {
		t.Errorf("error slug = %q, want target_not_an_admin", body.Error)
	}
}

func TestAdminTransferOwnershipHandler_UnknownOrgIs404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := adminTransferRouter(db, cfg)
	w := adminTransferDo(t, r, testInternalSecret, uuid.New().String(), uuid.New().String(), uuid.New().String())
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

func TestAdminTransferOwnershipHandler_MissingOperatorIdIs400(t *testing.T) {
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := adminTransferRouter(db, cfg)
	w := adminTransferDo(t, r, testInternalSecret, "", uuid.New().String(), uuid.New().String())
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

func TestAdminTransferOwnershipHandler_RepairsAnOwnerlessOrg(t *testing.T) {
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
	})
	dbtesting.SeedBuiltinRoles(t, db, org)
	admin := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	r := adminTransferRouter(db, cfg)
	w := adminTransferDo(t, r, testInternalSecret, uuid.New().String(), org, admin)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		FilledVacancy bool `json:"filled_vacancy"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if !body.FilledVacancy {
		t.Error("filled_vacancy = false, want true for an ownerless organization")
	}
}
