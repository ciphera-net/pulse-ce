//go:build !community

package api

import (
	"bytes"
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

// Mirrors how main.go wires /internal/admin: auth lives on the group, so a test
// that mounts a handler bare is testing a route shape production does not have.
func internalAdminRouter(db *database.Client, cfg *config.Config) *gin.Engine {
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	ga.POST("/orgs/:id/grant-plan", GrantPlanHandler(db))
	ga.GET("/orgs/:id/members", AdminOrgMembersHandler(db))
	ga.POST("/notifications/audience", AdminBroadcastAudienceHandler(db))
	return r
}

const testInternalSecret = "test-internal-secret-value"

func grantPlanBody(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"plan_id":          "team",
		"billing_interval": "year",
		"pageview_limit":   1000000,
		"period_end":       "2026-12-31",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestInternalAdmin_RequiresInternalSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := internalAdminRouter(database.NewTestClient(), cfg)

	req := httptest.NewRequest(http.MethodGet, "/internal/admin/orgs/"+uuid.New().String()+"/members", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("an unauthenticated call to the internal admin surface must be 401, got %d", w.Code)
	}
}

// 🔴 THESE TWO TESTS ASSERT ON DATABASE STATE, NOT ON THE STATUS CODE, AND THE
// FIRST VERSION OF THEM WAS WRONG.
//
// It checked only that the response was 400 — which a mutant with the
// `if !ok { return }` deleted still produced, because adminActor calls
// BadRequest, the 400 header is committed at that moment, and the later
// c.JSON(500) cannot change it. The test passed while the guard did nothing.
// Status codes are a side effect here; the thing that matters is whether the
// plan changed. The audit write in GrantPlanHandler is best-effort, so an
// unattributable call that still mutated would grant a plan with no record of
// who did it.
func billingRowCount(t *testing.T, db *database.Client, orgID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(
		`SELECT COUNT(*) FROM organization_billing WHERE organization_id = $1`, orgID).Scan(&n); err != nil {
		t.Fatalf("count billing rows: %v", err)
	}
	return n
}

func postGrantPlan(t *testing.T, r *gin.Engine, orgID, operator string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost,
		"/internal/admin/orgs/"+orgID+"/grant-plan",
		bytes.NewReader(grantPlanBody(t)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	if operator != "" {
		req.Header.Set(OperatorIDHeader, operator)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestInternalAdmin_GrantPlanDoesNotMutateWithoutAnOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := internalAdminRouter(db, cfg)

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })
	if before := billingRowCount(t, db, org); before != 0 {
		t.Fatalf("fixture is not clean: %d billing rows before the call", before)
	}

	w := postGrantPlan(t, r, org, "")

	if w.Code != http.StatusBadRequest {
		t.Errorf("missing %s should answer 400, got %d", OperatorIDHeader, w.Code)
	}
	if after := billingRowCount(t, db, org); after != 0 {
		t.Fatalf("THE PLAN WAS GRANTED ANYWAY: %d billing rows exist after a call with no resolvable operator", after)
	}
}

func TestInternalAdmin_GrantPlanDoesNotMutateForANonUUIDOperator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := internalAdminRouter(db, cfg)

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })

	// org_audit_log.actor_id is a UUID column, so a non-UUID would fail the
	// audit insert AFTER the plan had already changed.
	w := postGrantPlan(t, r, org, "not-a-uuid")

	if w.Code != http.StatusBadRequest {
		t.Errorf("a non-UUID operator id should answer 400, got %d", w.Code)
	}
	if after := billingRowCount(t, db, org); after != 0 {
		t.Fatalf("THE PLAN WAS GRANTED ANYWAY: %d billing rows exist after a call with a malformed operator", after)
	}
}

// The complement, and the reason the two above mean anything: a guard that
// refused EVERYTHING would satisfy them both. With a well-formed operator the
// mutation must actually happen.
func TestInternalAdmin_GrantPlanMutatesOnceTheOperatorResolves(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := internalAdminRouter(db, cfg)

	org := dbtesting.SeedOrg(t, db)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })

	w := postGrantPlan(t, r, org, uuid.New().String())

	if w.Code != http.StatusOK {
		t.Fatalf("a valid operator must be allowed through: got %d — %s", w.Code, w.Body.String())
	}
	var plan string
	if err := db.DB().QueryRow(
		`SELECT plan_id FROM organization_billing WHERE organization_id = $1`, org).Scan(&plan); err != nil {
		t.Fatalf("expected a billing row to exist after a successful grant: %v", err)
	}
	if plan != "team" {
		t.Errorf("plan_id = %q, want \"team\"", plan)
	}
}

// Where there IS an authenticated user, the relayed header must not be able to
// override them — otherwise anyone who could reach that surface could attribute
// their writes to someone else.
//
// Since P3 removed /api/admin (27-08-2026) no live route reaches adminActor
// with "userID" set, so this is a unit test of the precedence rule rather than
// of a route. That is deliberate: the rule is what makes it safe to ever mount
// an adminActor caller behind AuthMiddleware again, so it is pinned BEFORE such
// a surface exists, not after. See the ⚠️ note on adminActor.
func TestAdminActor_AuthenticatedUserBeatsTheRelayedHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authenticated := uuid.New().String()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/internal/admin/orgs/x/grant-plan", nil)
	c.Request.Header.Set(OperatorIDHeader, uuid.New().String()) // someone else
	c.Set("userID", authenticated)

	got, ok := adminActor(c)
	if !ok {
		t.Fatal("an authenticated user must always resolve")
	}
	if got != authenticated {
		t.Fatalf("the session user must win over the header: got %q, want %q", got, authenticated)
	}
}

func TestAdminBroadcastAudience_RejectsNonUUIDOrgIDs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := internalAdminRouter(database.NewTestClient(), cfg)

	body, _ := json.Marshal(map[string]any{"org_ids": []string{uuid.New().String(), "nope"}})
	req := httptest.NewRequest(http.MethodPost, "/internal/admin/notifications/audience", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("a malformed org id must be refused with 400, got %d", w.Code)
	}
}
