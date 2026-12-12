//go:build !community

package api

// OPS-16: GET /internal/admin/memberships returns every membership with its team
// name and role, behind Warden's key. DB-backed: self-skips without
// TEST_DATABASE_URL (dbtesting.OpenDB).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestAdminMembershipsHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}

	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/memberships", AdminMembershipsHandler(db))

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	user := uuid.New().String()
	dbtesting.SeedOrgMemberAs(t, db, orgA, user, "owner")
	dbtesting.SeedOrgMemberAs(t, db, orgB, user, "admin")

	w := getInternalAdmin(t, r, "/internal/admin/memberships")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Memberships []struct {
			OrganizationID string `json:"organization_id"`
			Name           string `json:"name"`
			UserID         string `json:"user_id"`
			Role           string `json:"role"`
		} `json:"memberships"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != len(resp.Memberships) {
		t.Fatalf("total %d != rows %d", resp.Total, len(resp.Memberships))
	}
	got := map[string]string{}
	for _, m := range resp.Memberships {
		if m.UserID == user {
			if m.Name == "" {
				t.Errorf("team %s came back without its name", m.OrganizationID)
			}
			got[m.OrganizationID] = m.Role
		}
	}
	if got[orgA] != "owner" || got[orgB] != "admin" || len(got) != 2 {
		t.Fatalf("memberships for the seeded user = %v, want %s:owner and %s:admin", got, orgA, orgB)
	}

	// Without Warden's key the route is closed.
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/memberships", nil)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("no key: expected 401, got %d", w2.Code)
	}
}
