package api

// R3 over real SQL: POST /api/v1/api-keys without a role_id stores the team's
// built-in member role on the key; with one, the named role as before; and the
// key list answers in its unchanged shape either way. DB-backed; self-skips
// without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/settings-roles-and-keys.txt.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// apiKeyTeam is a team with its three built-in roles, and a router serving the
// key list and the key mint for it. Its keys are deleted before the team is:
// api_keys.role_id is ON DELETE RESTRICT, so a key left behind would keep the
// team's roles, and the team, in the shared CI database.
func apiKeyTeam(t *testing.T) (*database.Client, string, *gin.Engine) {
	t.Helper()
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, org)
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM api_keys WHERE organization_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, org)
	})
	router := gin.New()
	router.Use(setOrg(org))
	router.POST("/api-keys", CreateAPIKeyHandler(db))
	router.GET("/api-keys", ListAPIKeysHandler(db))
	return db, org, router
}

func apiKeyServe(router *gin.Engine, method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api-keys", strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestCreateAPIKeyHandler_WithoutARoleStoresTheTeamsMemberRole(t *testing.T) {
	for name, body := range map[string]string{
		"left out": `{"name":"no role","expires_in_days":30,"scope_all_sites":true}`,
		"empty":    `{"name":"empty role","role_id":"","expires_in_days":30,"scope_all_sites":true}`,
		"null":     `{"name":"null role","role_id":null,"expires_in_days":30,"scope_all_sites":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			db, org, router := apiKeyTeam(t)
			memberRole := teamRoleID(t, db, org, "member")

			w := apiKeyServe(router, http.MethodPost, body)
			if w.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
			}
			var created struct {
				APIKey APIKeyResponse `json:"api_key"`
				Token  string         `json:"token"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
				t.Fatalf("decode: %v (%s)", err, w.Body.String())
			}
			if created.APIKey.RoleID != memberRole || created.Token == "" {
				t.Errorf("created key role_id = %q (token set %v), want the member role %s", created.APIKey.RoleID, created.Token != "", memberRole)
			}

			var stored string
			if err := db.DB().QueryRow(`SELECT role_id FROM api_keys WHERE id = $1`, created.APIKey.ID).Scan(&stored); err != nil {
				t.Fatalf("read stored key: %v", err)
			}
			if stored != memberRole {
				t.Errorf("stored role_id = %s, want the member role %s", stored, memberRole)
			}

			// The list answers in its current shape, role_id included.
			lw := apiKeyServe(router, http.MethodGet, "")
			if lw.Code != http.StatusOK {
				t.Fatalf("list: status = %d (%s)", lw.Code, lw.Body.String())
			}
			var list struct {
				APIKeys []map[string]any `json:"api_keys"`
			}
			if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil || len(list.APIKeys) != 1 {
				t.Fatalf("list = %s (err %v), want one key", lw.Body.String(), err)
			}
			keys := make([]string, 0, len(list.APIKeys[0]))
			for k := range list.APIKeys[0] {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			const want = "created_at,expires_at,id,key_last4,key_prefix,last_used_at,name,revoked_at,role_id,scope_all_sites,site_ids"
			if strings.Join(keys, ",") != want {
				t.Errorf("list item keys = %v, want %s", keys, want)
			}
			if list.APIKeys[0]["role_id"] != memberRole {
				t.Errorf("listed role_id = %v, want %s", list.APIKeys[0]["role_id"], memberRole)
			}
		})
	}
}

func TestCreateAPIKeyHandler_ANamedRoleIsStoredAsBefore(t *testing.T) {
	db, org, router := apiKeyTeam(t)
	adminRole := teamRoleID(t, db, org, "admin")

	w := apiKeyServe(router, http.MethodPost, `{"name":"ci","role_id":"`+adminRole+`","expires_in_days":90,"scope_all_sites":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	var created struct {
		APIKey APIKeyResponse `json:"api_key"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.APIKey.RoleID != adminRole {
		t.Errorf("role_id = %q, want the named admin role %s", created.APIKey.RoleID, adminRole)
	}

	// A named role that is not a UUID is still refused, before anything is read.
	if w := apiKeyServe(router, http.MethodPost, `{"name":"ci","role_id":"admin","expires_in_days":90,"scope_all_sites":true}`); w.Code != http.StatusBadRequest {
		t.Errorf("a non-UUID role_id: status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

// A team with no built-in member row cannot mint a role-less key: a 500, and
// no key, never a key holding some other role.
func TestCreateAPIKeyHandler_WithoutARoleNeedsTheMemberRole(t *testing.T) {
	db, org, router := apiKeyTeam(t)
	if _, err := db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1 AND slug = 'member'`, org); err != nil {
		t.Fatalf("drop the member role: %v", err)
	}

	w := apiKeyServe(router, http.MethodPost, `{"name":"no role","expires_in_days":30,"scope_all_sites":true}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", w.Code, w.Body.String())
	}
	var n int
	if err := db.DB().QueryRow(`SELECT COUNT(*) FROM api_keys WHERE organization_id = $1`, org).Scan(&n); err != nil {
		t.Fatalf("count keys: %v", err)
	}
	if n != 0 {
		t.Errorf("%d keys minted for a team with no member role, want 0", n)
	}
}
