package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
)

// PULSE-58, the HTTP half, and PULSE-94 Phase 7. A membership row must never
// outlive its organization or its person.
//
// 🔴 Phase 7 deleted every writer this file used to drive against a
// tombstoned org — EnsureMembership's self-heal, RequirePermission's lazy
// upsert (Paths 2 and 3), and the legacy ciphera-id sync route — because
// Pulse has been the sole writer of team membership since Phase 5 and none
// of those paths exist any more. What survives: requireOrgMembership
// (organizations.go), the authorisation gate every Phase 5 session route is
// built on, still needs to refuse a caller whose team is gone — now
// structurally guaranteed by migration 200's foreign key rather than an
// app-layer tombstone check, so this deletes the organization row directly.
//
// DB-backed; selected in CI by the TestMembershipTombstone prefix in
// .woodpecker/test.yml, and self-skips without TEST_DATABASE_URL.

// deletedOrgForTest deletes orgID's organizations row outright — migration
// 200's foreign key cascades away any member/role row that named it in the
// same statement. The replacement for this file's old tombstonedOrgForTest
// (which wrote to deleted_organizations, dropped in the same phase).
func deletedOrgForTest(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	if _, err := db.DeleteOrganizationRow(context.Background(), orgID); err != nil {
		t.Fatalf("delete organization row: %v", err)
	}
}

func cleanupTombstoneOrg(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, orgID)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, orgID)
	})
}

// requireOrgMembership (organizations.go) is the single authorisation gate
// every Phase 5 session route is built on, and it is GetOrgMemberRoleSlug's
// only caller in the API layer. A deleted team's member rows are gone with
// it (migration 200's foreign key), so ListOrganizationMembersHandler simply
// finds no membership row for either caller and 404s — proven here for BOTH
// a real caller of a live team and one naming a team that no longer exists.
func TestMembershipTombstone_ListMembersRefusesADeletedOrg(t *testing.T) {
	db := dbtesting.OpenDB(t)

	live := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, live)
	liveUser := dbtesting.SeedOrgMember(t, db, live, "owner")
	if w := membersListDo(t, db, live, liveUser); w.Code != http.StatusOK {
		t.Fatalf("live org: status %d, want 200 (%s)", w.Code, w.Body.String())
	}

	dead := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, dead)
	deadUser := dbtesting.SeedOrgMember(t, db, dead, "owner")
	deletedOrgForTest(t, db, dead)
	if w := membersListDo(t, db, dead, deadUser); w.Code != http.StatusNotFound {
		t.Fatalf("deleted org: status %d, want 404 (%s)", w.Code, w.Body.String())
	}
}

// membersListDo drives GET /api/v1/organizations/:id/members as the given
// caller — same shape as orgMembersRouter in organization_members_test.go,
// built fresh here so this file stays self-contained.
func membersListDo(t *testing.T, db *database.Client, orgID, userID string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", userID)
		c.Next()
	})
	r.GET("/api/v1/organizations/:id/members", ListOrganizationMembersHandler(db))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/organizations/"+orgID+"/members", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
