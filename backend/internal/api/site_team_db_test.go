package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// GET /sites/:id/team (PULSE-87, ciphera-net/pulse#801). A Pulse session is
// scoped to ONE team; opening a site that lives in another of the caller's
// teams 403s every per-site read today. This endpoint tells the frontend
// WHICH team a site is in, so it can offer "This site is in <Team> —
// [Switch to <Team>]" — but ONLY when the caller actually belongs to that
// team, and its 403/404 must say nothing GetSiteHandler's already public
// error shapes don't.
//
// DB-backed; selected in CI by the TestSiteTeamLookup prefix in
// .woodpecker/test.yml, and self-skips without TEST_DATABASE_URL.

// siteTeamSessionRouter mounts a handler behind a fake session exactly as
// AuthMiddleware would leave one: organizationID and userID already in
// context, nothing else in the chain (the real chain's other members —
// EnsureMembership, CSRF, rate limiting — are exercised elsewhere and are
// orthogonal to this handler's own authorization logic).
func siteTeamSessionRouter(orgID, userID string, path string, h gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("organizationID", orgID)
		c.Set("userID", userID)
		c.Next()
	})
	r.GET(path, h)
	return r
}

func siteTeamGet(orgID, userID, path, reqPath string, h gin.HandlerFunc) *httptest.ResponseRecorder {
	r := siteTeamSessionRouter(orgID, userID, path, h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, reqPath, nil))
	return w
}

// TestSiteTeamLookup_OwnOrg_Returns200: the common case — the site is in the
// session's own team. No membership row lookup is needed for this branch;
// GetSiteHandler already grants this exact comparison.
func TestSiteTeamLookup_OwnOrg_Returns200(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	w := siteTeamGet(org, uuid.New().String(), "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db))
	if w.Code != http.StatusOK {
		t.Fatalf("own org: status %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID string `json:"organization_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.OrganizationID != org {
		t.Errorf("organization_id = %q, want %q", body.OrganizationID, org)
	}
}

// TestSiteTeamLookup_OtherOrgMember_Returns200 is the whole point of PULSE-87:
// a caller whose SESSION is scoped to team A, opening a site that lives in
// team B, where the caller is ALSO a member of team B. The switch button
// needs team B's id, and this is the one case that must produce it.
func TestSiteTeamLookup_OtherOrgMember_Returns200(t *testing.T) {
	db := dbtesting.OpenDB(t)
	sessionOrg := dbtesting.SeedOrg(t, db)
	siteOrg := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, siteOrg)
	userID := dbtesting.SeedOrgMemberAs(t, db, siteOrg, uuid.New().String(), "member")

	w := siteTeamGet(sessionOrg, userID, "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db))
	if w.Code != http.StatusOK {
		t.Fatalf("other-org member: status %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var body struct {
		OrganizationID string `json:"organization_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.OrganizationID != siteOrg {
		t.Errorf("organization_id = %q, want the SITE's org %q (not the session's %q)", body.OrganizationID, siteOrg, sessionOrg)
	}
}

// TestSiteTeamLookup_OtherOrgNotMember_Returns403ByteIdenticalToGetSiteHandler
// is the endpoint's whole safety property: a caller with no relationship to
// the site's team gets EXACTLY what GetSiteHandler already tells them today —
// not a byte more.
func TestSiteTeamLookup_OtherOrgNotMember_Returns403ByteIdenticalToGetSiteHandler(t *testing.T) {
	db := dbtesting.OpenDB(t)
	sessionOrg := dbtesting.SeedOrg(t, db)
	siteOrg := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, siteOrg)
	userID := uuid.New().String() // no membership anywhere

	teamW := siteTeamGet(sessionOrg, userID, "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db))
	if teamW.Code != http.StatusForbidden {
		t.Fatalf("team lookup: status %d, want 403 (%s)", teamW.Code, teamW.Body.String())
	}

	siteW := siteTeamGet(sessionOrg, userID, "/sites/:id", "/sites/"+site.ID, GetSiteHandler(db))
	if siteW.Code != http.StatusForbidden {
		t.Fatalf("GetSiteHandler: status %d, want 403 (%s)", siteW.Code, siteW.Body.String())
	}

	if !bytes.Equal(teamW.Body.Bytes(), siteW.Body.Bytes()) {
		t.Errorf("bodies differ:\n  team: %s\n  site: %s", teamW.Body.String(), siteW.Body.String())
	}
	if got := teamW.Body.String(); got != `{"error":"Access denied"}` {
		t.Errorf("body = %s, want the literal cross-org shape", got)
	}
}

// TestSiteTeamLookup_DeletedOrganization_Returns403: a membership row cannot
// outlive its organization's deletion any more (migration 200's foreign key,
// PULSE-94 Phase 7 — this test used to tombstone the org and prove a
// LEFTOVER member row still got refused; that leftover state is now
// structurally unreachable, so this proves the simpler fact it implies: once
// the org row is gone, the membership is gone with it, and access is denied
// exactly as it is for a caller who was never a member at all).
func TestSiteTeamLookup_DeletedOrganization_Returns403(t *testing.T) {
	db := dbtesting.OpenDB(t)
	sessionOrg := dbtesting.SeedOrg(t, db)
	siteOrg := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, siteOrg) // clears organization_members/roles/audit rows on exit
	site := dbtesting.SeedSite(t, db, siteOrg)
	userID := dbtesting.SeedOrgMemberAs(t, db, siteOrg, uuid.New().String(), "member")

	// Sanity: before the delete, this membership DOES grant access.
	if w := siteTeamGet(sessionOrg, userID, "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db)); w.Code != http.StatusOK {
		t.Fatalf("live membership: status %d, want 200 (%s)", w.Code, w.Body.String())
	}

	deletedOrgForTest(t, db, siteOrg) // from membership_tombstone_test.go, same package

	w := siteTeamGet(sessionOrg, userID, "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db))
	if w.Code != http.StatusForbidden {
		t.Fatalf("deleted org: status %d, want 403 (%s)", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != `{"error":"Access denied"}` {
		t.Errorf("body = %s, want the literal cross-org shape", got)
	}
}

// TestSiteTeamLookup_MissingSite_Returns404ByteIdenticalToGetSiteHandler
func TestSiteTeamLookup_MissingSite_Returns404ByteIdenticalToGetSiteHandler(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	missing := uuid.New().String()

	teamW := siteTeamGet(org, uuid.New().String(), "/sites/:id/team", "/sites/"+missing+"/team", GetSiteTeamHandler(db))
	if teamW.Code != http.StatusNotFound {
		t.Fatalf("team lookup: status %d, want 404 (%s)", teamW.Code, teamW.Body.String())
	}

	siteW := siteTeamGet(org, uuid.New().String(), "/sites/:id", "/sites/"+missing, GetSiteHandler(db))
	if siteW.Code != http.StatusNotFound {
		t.Fatalf("GetSiteHandler: status %d, want 404 (%s)", siteW.Code, siteW.Body.String())
	}

	if !bytes.Equal(teamW.Body.Bytes(), siteW.Body.Bytes()) {
		t.Errorf("bodies differ:\n  team: %s\n  site: %s", teamW.Body.String(), siteW.Body.String())
	}
	if got := teamW.Body.String(); got != `{"error":"Site not found"}` {
		t.Errorf("body = %s, want the literal not-found shape", got)
	}
}

// TestSiteTeamLookup_NullOrgSite_Returns403: a legacy org-less site
// (organization_id IS NULL; none exist in production, but the column is
// nullable) has no team to name. It must fall to the same 403 as a genuine
// cross-org site, never a third response shape.
func TestSiteTeamLookup_NullOrgSite_Returns403(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET organization_id = NULL WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("null out organization_id: %v", err)
	}

	w := siteTeamGet(org, uuid.New().String(), "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db))
	if w.Code != http.StatusForbidden {
		t.Fatalf("null-org site: status %d, want 403 (%s)", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != `{"error":"Access denied"}` {
		t.Errorf("body = %s, want the literal cross-org shape", got)
	}
}

// TestSiteTeamLookup_NonUUIDParam_Returns400
func TestSiteTeamLookup_NonUUIDParam_Returns400(t *testing.T) {
	db := dbtesting.OpenDB(t)
	w := siteTeamGet(uuid.New().String(), uuid.New().String(), "/sites/:id/team", "/sites/not-a-uuid/team", GetSiteTeamHandler(db))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-uuid id: status %d, want 400 (%s)", w.Code, w.Body.String())
	}
}

// TestSiteTeamLookup_NoOrgContext_Returns403ByteIdenticalToGetSiteHandler: a session
// with no team context gets ORG_REQUIRED from GetSiteHandler, so it gets the same
// bytes here, even when the caller IS a member of the site's team. Review 26-09-2026:
// without the guard this answered 200 with the team id, a second response shape to
// the question GetSiteHandler answers.
//
// MUTATION CHECK: delete the ORG_REQUIRED guard in GetSiteTeamHandler and this
// answers 200.
func TestSiteTeamLookup_NoOrgContext_Returns403ByteIdenticalToGetSiteHandler(t *testing.T) {
	db := dbtesting.OpenDB(t)
	siteOrg := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, siteOrg)
	userID := dbtesting.SeedOrgMemberAs(t, db, siteOrg, uuid.New().String(), "member")
	if ok, err := db.IsOrgMember(t.Context(), siteOrg, userID); err != nil || !ok {
		t.Fatalf("precondition: caller must be a live member of the site's team (ok=%v err=%v)", ok, err)
	}

	teamW := siteTeamGet("", userID, "/sites/:id/team", "/sites/"+site.ID+"/team", GetSiteTeamHandler(db))
	siteW := siteTeamGet("", userID, "/sites/:id", "/sites/"+site.ID, GetSiteHandler(db))
	if teamW.Code != http.StatusForbidden || siteW.Code != http.StatusForbidden {
		t.Fatalf("status team %d / site %d, want 403 / 403 (%s)", teamW.Code, siteW.Code, teamW.Body.String())
	}
	if !bytes.Equal(teamW.Body.Bytes(), siteW.Body.Bytes()) {
		t.Errorf("bodies differ:\n  team: %s\n  site: %s", teamW.Body.String(), siteW.Body.String())
	}
}
