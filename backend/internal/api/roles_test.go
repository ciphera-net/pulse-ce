package api

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// setOrg is a gin middleware that stamps an org (and a throwaway user) onto the
// request context, standing in for AuthMiddleware in handler-layer tests.
func setOrg(orgID string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set("organizationID", orgID)
		c.Set("userID", uuid.New().String())
		c.Next()
	}
}

// seedCustomRole inserts a non-builtin role owned by orgID and returns its ID.
// Custom-role CRUD is gone from the API (batch 4); rows like this still exist
// in production from before the trim, which is exactly why the read guard
// below still matters.
func seedCustomRole(t *testing.T, db *database.Client, orgID string) string {
	t.Helper()
	id := uuid.New().String()
	suffix := strings.ReplaceAll(id, "-", "")[:8]
	_, err := db.DB().Exec(`
		INSERT INTO organization_roles
			(id, organization_id, name, slug, is_builtin, site_scoped, permissions, created_at, updated_at)
		VALUES ($1, $2, $3, $4, FALSE, FALSE, $5, NOW(), NOW())`,
		id, orgID, "Custom "+suffix, "custom-"+suffix, pq.Array([]string{"analytics.export"}),
	)
	if err != nil {
		t.Fatalf("seedCustomRole: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, id)
	})
	return id
}

// TestRoleCrossTenantIDOR_QueryLayer pins the read guard on
// GetOrganizationRoleForOrg. The write half of this test retired with the
// role mutators (batch 4), but the read is still load-bearing: API-key
// minting resolves the caller-named role through this exact query
// (apikey_handlers.go), and without the org scope a caller could name a role
// UUID from another tenant and mint a key carrying its permissions.
func TestRoleCrossTenantIDOR_QueryLayer(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := t.Context()

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	roleA := seedCustomRole(t, db, orgA)

	// Owner org can read its own role.
	if r, err := db.GetOrganizationRoleForOrg(ctx, orgA, roleA); err != nil || r == nil || r.ID != roleA {
		t.Fatalf("orgA should read its own role: role=%v err=%v", r, err)
	}

	// Foreign org gets not-found (no existence leak).
	if _, err := db.GetOrganizationRoleForOrg(ctx, orgB, roleA); err == nil || !strings.Contains(err.Error(), "role not found") {
		t.Fatalf("orgB GET of orgA role must be not-found, got err=%v", err)
	}
}
