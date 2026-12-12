package api

// R1's read: GET /api/v1/roles answers every member of the team, not only the
// owner. main.go's wiring (no requirePerm on the route) is pinned by
// cmd/server's TestRolesListRoute_IsReadableByEveryMemberOfTheTeam; this runs
// the route's remaining gate, ResolveTeam + RequireTeam, and the handler over
// real SQL. DB-backed; self-skips without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/settings-roles-and-keys.txt.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// rolesListServe is GET /api/v1/roles as userID acting on team orgID, through
// the same team gate rolesGroup mounts.
func rolesListServe(db *database.Client, userID, orgID string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", userID)
		c.Next()
	})
	r.Use(ResolveTeam(db), RequireTeam())
	r.GET("/api/v1/roles", ListRolesHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/roles", nil)
	req.Header.Set("X-Pulse-Team", orgID)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestListRolesHandler_EveryMemberOfTheTeamReadsItsRoles(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Team", "team-roles-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "admin")
	member := dbtesting.SeedOrgMemberAs(t, db, org.ID, uuid.New().String(), "member")

	wantMember := make([]string, len(permissions.DefaultMemberPermissions))
	for i, p := range permissions.DefaultMemberPermissions {
		wantMember[i] = string(p)
	}

	for name, userID := range map[string]string{"owner": owner, "admin": admin, "member": member} {
		w := rolesListServe(db, userID, org.ID)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (%s)", name, w.Code, w.Body.String())
		}
		var body struct {
			Roles []struct {
				Slug        string   `json:"slug"`
				Permissions []string `json:"permissions"`
				SiteIDs     []string `json:"site_ids"`
			} `json:"roles"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode: %v (%s)", name, err, w.Body.String())
		}
		var slugs []string
		for _, r := range body.Roles {
			slugs = append(slugs, r.Slug)
			if r.Slug == "member" && !reflect.DeepEqual(r.Permissions, wantMember) {
				t.Errorf("%s: member role's permissions = %v, want %v", name, r.Permissions, wantMember)
			}
			if r.SiteIDs == nil {
				t.Errorf("%s: role %s answered site_ids null, want []", name, r.Slug)
			}
		}
		sort.Strings(slugs)
		if !reflect.DeepEqual(slugs, []string{"admin", "member", "owner"}) {
			t.Errorf("%s: roles = %v, want the three built-ins", name, slugs)
		}
	}

	// Somebody outside the team never reaches the handler.
	w := rolesListServe(db, uuid.New().String(), org.ID)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-member: status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
	var refusal struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &refusal)
	if refusal.Code != "NOT_A_MEMBER" {
		t.Errorf("non-member: code = %q, want NOT_A_MEMBER", refusal.Code)
	}
}
