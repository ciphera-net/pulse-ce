package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// seedDeletableOrg builds the full org estate the cascade must clean: billing
// row (with Mollie ids), a site, builtin roles, an OWNER member (the caller
// every test below authenticates as), and an API key pinning that role (the
// ON DELETE RESTRICT ordering trap).
func seedDeletableOrg(t *testing.T, db *database.Client) (orgID, ownerUserID string) {
	t.Helper()
	orgID = dbtesting.SeedOrg(t, db)
	dbtesting.SeedSite(t, db, orgID)

	if _, err := db.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, billing_country, created_at, updated_at)
		VALUES ($1, 'cst_del', 'sub_del', 'solo', 'month', 100000, 'active', 'BE', NOW(), NOW())`, orgID); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	dbtesting.SeedBuiltinRoles(t, db, orgID)
	ownerUserID = dbtesting.SeedOrgMemberAs(t, db, orgID, uuid.New().String(), "owner")
	var ownerRoleID string
	if err := db.DB().QueryRow(`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'owner'`, orgID).Scan(&ownerRoleID); err != nil {
		t.Fatalf("resolve owner role: %v", err)
	}
	if _, err := db.DB().Exec(`
		INSERT INTO api_keys (id, organization_id, created_by_user_id, name, key_hash, key_prefix, key_last4, role_id, scope_all_sites, expires_at)
		VALUES ($1, $2, $3, 'test key', $4, 'pk_test', '1234', $5, TRUE, NOW() + INTERVAL '1 year')`,
		uuid.New().String(), orgID, uuid.New().String(), []byte(orgID)[:32], ownerRoleID); err != nil {
		t.Fatalf("seed api key: %v", err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DELETE FROM api_keys WHERE organization_id = $1`,
			`DELETE FROM organization_members WHERE organization_id = $1`,
			`DELETE FROM organization_roles WHERE organization_id = $1`,
			`DELETE FROM organization_billing WHERE organization_id = $1`,
			`DELETE FROM org_audit_log WHERE org_id = $1`,
		} {
			_, _ = db.DB().Exec(stmt, orgID)
		}
	})
	return orgID, ownerUserID
}

// orgDeleteRouter mounts DELETE /api/v1/organizations/:id with the caller signed in as ownerUserID.
func orgDeleteRouter(db *database.Client, ownerUserID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", ownerUserID)
		c.Next()
	})
	r.DELETE("/api/v1/organizations/:id", DeleteOrganizationHandler(db, &config.Config{}, nil, nil))
	return r
}

// doOrgDelete sends DELETE /api/v1/organizations/:id through r.
func doOrgDelete(t *testing.T, r *gin.Engine, orgID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/organizations/"+orgID, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// countRows runs a COUNT(*) query taking the org id as its one argument.
func countRows(t *testing.T, db *database.Client, query, orgID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(query, orgID).Scan(&n); err != nil {
		t.Fatalf("count (%s): %v", query, err)
	}
	return n
}
