package api

// PULSE-89 (§7 Phase 2): ResolveTeam and RequireTeam, DB-backed. Self-skips
// without TEST_DATABASE_URL (dbtesting.OpenDB). Selected in CI by the
// TestResolveTeam prefix in .woodpecker/test.yml.
//
// Helper shape follows membership_tombstone_test.go in this same file: a
// fake auth step sets exactly what AuthMiddleware would have set, so these
// tests exercise ResolveTeam/RequireTeam alone, not the JWT parsing ahead of
// them (that is middleware_test.go's job).
//
// 🔴 PULSE-94 Phase 7: header mode is the only mode now — claim mode, the
// heal (a lost-or-slow ciphera-id push healing through the JWT's org_id/role
// claim), and TEAM_DELETED (a member row can no longer outlive its team,
// migration 200's foreign key, so that case is now a plain NOT_A_MEMBER) are
// all deleted. Every test that pinned one of those is deleted with it; see
// the git history of this file for what they proved while true.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// trPrincipal is everything a fake session can carry into ResolveTeam.
type trPrincipal struct {
	userID     string
	authModeIs string // ctxAuthMode, e.g. AuthModeAPIKey — empty for a real session
}

func trRouter(db *database.Client, p trPrincipal) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if p.userID != "" {
			c.Set("userID", p.userID)
		}
		if p.authModeIs != "" {
			c.Set(ctxAuthMode, p.authModeIs)
		}
		c.Next()
	})
	r.Use(ResolveTeam(db))
	r.Use(RequireTeam())
	r.GET("/x", func(c *gin.Context) {
		orgID, _ := c.Get("organizationID")
		roleID, _ := c.Get("roleID")
		role, _ := c.Get("organizationRole")
		c.JSON(http.StatusOK, gin.H{
			"organizationID":   orgID,
			"roleID":           roleID,
			"organizationRole": role,
		})
	})
	return r
}

func trServe(r *gin.Engine, teamHeader string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if teamHeader != "" {
		req.Header.Set("X-Pulse-Team", teamHeader)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func trAssertCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d (%s)", w.Code, status, w.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Code != code {
		t.Fatalf("code = %q, want %q (%s)", body.Code, code, w.Body.String())
	}
}

func trAssertBody(t *testing.T, w *httptest.ResponseRecorder, wantOrgID, wantRoleID, wantRole string) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID   string `json:"organizationID"`
		RoleID           string `json:"roleID"`
		OrganizationRole string `json:"organizationRole"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, w.Body.String())
	}
	if body.OrganizationID != wantOrgID {
		t.Errorf("organizationID = %q, want %q", body.OrganizationID, wantOrgID)
	}
	if wantRoleID != "" && body.RoleID != wantRoleID {
		t.Errorf("roleID = %q, want %q", body.RoleID, wantRoleID)
	}
	if body.OrganizationRole != wantRole {
		t.Errorf("organizationRole = %q, want %q", body.OrganizationRole, wantRole)
	}
}

func TestResolveTeam_NoHeader_TeamRequired(t *testing.T) {
	db := dbtesting.OpenDB(t)
	before := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("team_required"))

	w := trServe(trRouter(db, trPrincipal{userID: uuid.New().String()}), "")
	trAssertCode(t, w, http.StatusForbidden, "TEAM_REQUIRED")

	after := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("team_required"))
	if after-before != 1 {
		t.Errorf("team_required counter grew by %v, want 1", after-before)
	}
}

func TestResolveTeam_MalformedHeader_TeamRequired(t *testing.T) {
	db := dbtesting.OpenDB(t)
	w := trServe(trRouter(db, trPrincipal{userID: uuid.New().String()}), "not-a-uuid")
	trAssertCode(t, w, http.StatusForbidden, "TEAM_REQUIRED")
}

func TestResolveTeam_Member_SetsContextCorrectly(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	user := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "admin")

	var wantRoleID string
	if err := db.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'admin'`, org,
	).Scan(&wantRoleID); err != nil {
		t.Fatalf("read role id: %v", err)
	}

	before := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("ok"))
	w := trServe(trRouter(db, trPrincipal{userID: user}), org)
	trAssertBody(t, w, org, wantRoleID, "admin")
	after := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("ok"))
	if after-before != 1 {
		t.Errorf("ok counter grew by %v, want 1", after-before)
	}
}

func TestResolveTeam_NonMember_NotAMember(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)

	before := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("not_a_member"))
	w := trServe(trRouter(db, trPrincipal{userID: uuid.New().String()}), org)
	trAssertCode(t, w, http.StatusForbidden, "NOT_A_MEMBER")
	after := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("not_a_member"))
	if after-before != 1 {
		t.Errorf("not_a_member counter grew by %v, want 1", after-before)
	}
}

// TestResolveTeam_DeletedTeam_NotAMember pins migration 200's replacement for
// TEAM_DELETED: a member row cannot outlive its team any more, so a caller
// naming a deleted team's id gets the same NOT_A_MEMBER a caller naming a
// team they were never in gets — the two are indistinguishable by
// construction, which is the design's own stated tradeoff (§7 Phase 7).
func TestResolveTeam_DeletedTeam_NotAMember(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)
	user := uuid.New().String()
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, user, "member")
	deletedOrgForTest(t, db, org)

	before := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("not_a_member"))
	w := trServe(trRouter(db, trPrincipal{userID: user}), org)
	trAssertCode(t, w, http.StatusForbidden, "NOT_A_MEMBER")
	after := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("not_a_member"))
	if after-before != 1 {
		t.Errorf("not_a_member counter grew by %v, want 1", after-before)
	}
}

func TestResolveTeam_ErasedUser_AccountDeleted(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)
	erased := uuid.New().String()
	dbtesting.SeedBuiltinRoles(t, db, org)
	dbtesting.SeedOrgMemberAs(t, db, org, erased, "member")
	if _, err := db.TombstoneUser(ctx, erased); err != nil {
		t.Fatalf("tombstone user: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, erased) })

	before := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("account_deleted"))
	w := trServe(trRouter(db, trPrincipal{userID: erased}), org)
	trAssertCode(t, w, http.StatusForbidden, "ACCOUNT_DELETED")
	after := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("account_deleted"))
	if after-before != 1 {
		t.Errorf("account_deleted counter grew by %v, want 1", after-before)
	}
}

func TestResolveTeam_MachinePrincipal_HeaderIgnored(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)

	// A machine principal carries no userID either (APIKeyAuthMiddleware
	// never sets it) — the important thing here is authModeIs, which is what
	// isMachineAuthMode reads.
	w := trServe(trRouter(db, trPrincipal{authModeIs: AuthModeAPIKey}), org)
	if w.Code != http.StatusOK {
		t.Fatalf("machine principal: status %d, want 200 (header must be ignored, not enforced): %s", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID string `json:"organizationID"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.OrganizationID != "" {
		t.Errorf("organizationID = %q, want empty — ResolveTeam/RequireTeam must not touch a machine principal's own team", body.OrganizationID)
	}
}

// --- RequirePermission after ResolveTeam: Path 1 (roleID) ---

// A member of team A, sending header A (a team they really belong to), must
// still be refused a site that belongs to team B. This proves RequirePermission
// resolves through Path 1 (the "roleID" ResolveTeam set) and that ResolveTeam's
// header-mode wiring does not weaken UpdateSiteHandler's own cross-team
// defence (its organizationID equality check).
func TestResolveTeam_RequirePermissionPath1_CrossTeamSiteDenied(t *testing.T) {
	db := dbtesting.OpenDB(t)
	resolver := permissions.NewResolver(db)

	teamA := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, teamA)
	dbtesting.SeedBuiltinRoles(t, db, teamA)
	user := dbtesting.SeedOrgMemberAs(t, db, teamA, uuid.New().String(), "admin")

	teamB := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, teamB)
	site := dbtesting.SeedSite(t, db, teamB)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", user) })
	r.Use(ResolveTeam(db))
	r.Use(RequireTeam())
	r.PUT("/sites/:id", RequirePermission(db, resolver, permissions.SitesEdit), UpdateSiteHandler(db, resolver))

	req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, nil)
	req.Header.Set("X-Pulse-Team", teamA)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Code != "" {
		t.Errorf("code = %q, want none — a coded 403 here would be misread by the frontend as something OTHER than the cross-team isOtherTeam case", body.Code)
	}
}

// --- fake-store unit tests: DB errors must fail CLOSED ---
//
// These do not touch a database at all — TeamResolutionStore is an
// interface precisely so a DB error path can be tested without needing one.

type fakeTeamStore struct {
	getRoleID, getSlug string
	getFound           bool
	getErr             error
	refusalErr         error
}

func (f *fakeTeamStore) GetTeamMembership(_ context.Context, _, _ string) (string, string, bool, error) {
	return f.getRoleID, f.getSlug, f.getFound, f.getErr
}
func (f *fakeTeamStore) MembershipRefusal(_ context.Context, _ string) error           { return f.refusalErr }
func (f *fakeTeamStore) TouchOrgMemberLastActive(_ context.Context, _, _ string) error { return nil }

func fakeStoreRouter(store TeamResolutionStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", uuid.New().String()) })
	r.Use(ResolveTeam(store))
	r.Use(RequireTeam())
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func TestResolveTeam_MembershipCheckDBError_FailsClosedWithTeamCheckFailed(t *testing.T) {
	store := &fakeTeamStore{getErr: errors.New("connection reset")}
	before := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("error"))

	w := trServe(fakeStoreRouter(store), uuid.New().String())
	trAssertCode(t, w, http.StatusInternalServerError, "TEAM_CHECK_FAILED")

	after := testutil.ToFloat64(metrics.TeamResolutionTotal.WithLabelValues("error"))
	if after-before != 1 {
		t.Errorf("error counter grew by %v, want 1", after-before)
	}
}

func TestResolveTeam_RefusalCheckDBError_FailsClosedWithTeamCheckFailed(t *testing.T) {
	// found=false with no erased-user refusal error but a DIFFERENT error from
	// the follow-up MembershipRefusal call — a transient failure on the
	// question "why was there no row", not the row lookup itself.
	store := &fakeTeamStore{getFound: false, refusalErr: errors.New("connection reset")}

	w := trServe(fakeStoreRouter(store), uuid.New().String())
	trAssertCode(t, w, http.StatusInternalServerError, "TEAM_CHECK_FAILED")
}

// TestResolveTeam_UpperCaseHeaderResolvesToTheCanonicalTeam: uuid.Parse
// accepts upper case, but every downstream comparison of organizationID is a
// plain string against lower-case database ids. An upper-case header must
// therefore land in the context in canonical form, or the team would match
// none of its own sites.
func TestResolveTeam_UpperCaseHeaderResolvesToTheCanonicalTeam(t *testing.T) {
	db := dbtesting.OpenDB(t)

	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	user := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "member")

	var roleID string
	if err := db.DB().QueryRow(
		`SELECT id FROM organization_roles WHERE organization_id = $1 AND slug = 'member'`, org,
	).Scan(&roleID); err != nil {
		t.Fatalf("read role id: %v", err)
	}

	w := trServe(trRouter(db, trPrincipal{userID: user}), strings.ToUpper(org))
	trAssertBody(t, w, org, roleID, "member")
}
