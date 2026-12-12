package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
)

// TestCreateAPIKeyHandler_RefusesOwnerOnlyRole pins the mint fuse — the one
// surviving privileged consumer of role rows. A role carrying an owner-only
// permission (roles.manage is the single entry left after batch 4) must never
// be attachable to an API key: a long-lived credential in someone's CI has no
// business holding owner authority. Emptying OwnerOnlyPermissions or dropping
// the loop in CreateAPIKeyHandler mints such a key silently; this test is what
// makes that mutation visible. The allow direction is asserted too — a role
// without owner-only permissions must still mint — so the fuse cannot rot into
// refusing everything. DB-backed; self-skips without TEST_DATABASE_URL; must
// stay named in .woodpecker/test.yml's anchored ./internal/api -run list.
func TestCreateAPIKeyHandler_RefusesOwnerOnlyRole(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	privileged := seedRoleWithPermissions(t, db, org, []string{"analytics.export", "roles.manage"})
	harmless := seedRoleWithPermissions(t, db, org, []string{"analytics.export"})
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM api_keys WHERE organization_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
	})

	router := gin.New()
	router.Use(setOrg(org))
	router.POST("/api-keys", CreateAPIKeyHandler(db))

	mint := func(roleID string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"name":"ci key","role_id":"` + roleID + `","expires_in_days":30,"scope_all_sites":true}`
		req := httptest.NewRequest(http.MethodPost, "/api-keys", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	if w := mint(privileged); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "owner-only") {
		t.Fatalf("minting against a roles.manage role must 400 with the owner-only refusal, got %d (%s)", w.Code, w.Body.String())
	}

	if w := mint(harmless); w.Code != http.StatusCreated {
		t.Fatalf("minting against a role without owner-only permissions must succeed, got %d (%s)", w.Code, w.Body.String())
	}
}
