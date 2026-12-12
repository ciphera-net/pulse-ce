package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// Integration; self-skips without TEST_DATABASE_URL.
//
// D15: POST /sites/:id/verify carried no permission check while its neighbours
// in main.go (PUT /sites/:id -> sites.edit, DELETE /sites/:id -> sites.delete)
// both do. VerifySiteHandler already refuses cross-org access via
// verifySiteOwnership, so the gap this pins is role-level, not tenant-level:
// any member of the OWNING org — even one holding no edit permission at all —
// could mark a site verified. The fix is the same requirePerm(sites.edit) gate
// its siblings already carry, applied here the way main.go applies it: as
// middleware in front of the handler, not a check inside it.
//
// Two cases:
//   - a role without sites.edit -> 403, and the row's verified state unchanged
//   - a role with sites.edit    -> 200, and the row is verified
func TestVerifySite_RequiresSitesEditPermission(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	// "sites.view" is a pre-launch-triage permission string (see
	// internal/permissions/permissions.go) — no longer in AllPermissions, but
	// still a plain string a role row can hold, which is exactly what makes it
	// useful here: a role that carries some unrelated permission but not
	// sites.edit.
	viewerOnly := seedRoleWithPermissions(t, db, org, []string{"sites.view"})
	editor := seedRoleWithPermissions(t, db, org, []string{"sites.edit"})
	resolver := permissions.NewResolver(db)

	verify := func(roleID string) *httptest.ResponseRecorder {
		t.Helper()
		router := gin.New()
		router.Use(setOrg(org), func(c *gin.Context) {
			c.Set("roleID", roleID)
			c.Next()
		})
		router.POST("/sites/:id/verify", RequirePermission(db, resolver, permissions.SitesEdit), VerifySiteHandler(db))
		req := httptest.NewRequest(http.MethodPost, "/sites/"+site.ID+"/verify", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	isVerified := func() bool {
		t.Helper()
		var v bool
		if err := db.DB().QueryRow(`SELECT is_verified FROM sites WHERE id = $1`, site.ID).Scan(&v); err != nil {
			t.Fatalf("read is_verified: %v", err)
		}
		return v
	}

	if got := isVerified(); got {
		t.Fatalf("a freshly seeded site must start unverified, got %t", got)
	}

	if w := verify(viewerOnly); w.Code != http.StatusForbidden {
		t.Fatalf("a role without sites.edit must 403, got %d (%s)", w.Code, w.Body.String())
	}
	if got := isVerified(); got {
		t.Fatalf("a refused verify must write nothing: is_verified went false -> %t", got)
	}

	if w := verify(editor); w.Code != http.StatusOK {
		t.Fatalf("a role with sites.edit must succeed, got %d (%s)", w.Code, w.Body.String())
	}
	if got := isVerified(); !got {
		t.Fatalf("the permitted verify must land: is_verified is %t, want true", got)
	}
}
