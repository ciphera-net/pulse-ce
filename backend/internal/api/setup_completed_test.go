package api

// R146 (07-12-2026): a team records that it passed the setup's plan step. POST
// /api/v1/organizations/:id/complete-setup stamps organizations.setup_completed_at for the team's owner only, and GET
// /api/v1/me publishes it per team. The tests named *AgainstPostgres* / *IsNullUntil* need a test database (CI's
// integration step, ci/selectors/test/integration/internal/api/setup-completed-at.txt); the others run anywhere.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
)

// fakeSetupStore stands in for the database: the caller's role in the team and the write's answer, and the teams the
// handler asked it to stamp.
type fakeSetupStore struct {
	role    string // the caller's role in the team; "" is no membership
	roleErr error
	found   bool
	err     error
	stamped []string
}

func (f *fakeSetupStore) GetOrgMemberRoleSlug(_ context.Context, _, _ string) (string, bool, error) {
	return f.role, f.role != "", f.roleErr
}

func (f *fakeSetupStore) CompleteOrganizationSetup(_ context.Context, orgID string) (bool, error) {
	f.stamped = append(f.stamped, orgID)
	return f.found, f.err
}

// completeSetupRouter mounts the route behind a stand-in for AuthMiddleware and RequireAuth: the session's user is
// userID, and "" is no session.
func completeSetupRouter(store orgSetupStore, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/organizations/:id/complete-setup", func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
		c.Next()
	}, CompleteSetupHandler(store))
	return r
}

func postCompleteSetup(r *gin.Engine, teamID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations/"+teamID+"/complete-setup", nil)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestCompleteSetupHandler_OnlyTheOwnerPassesTheStep drives the handler over a fake store: the owner's call writes the
// stamp and answers 204 with no body; an admin and a member get 403, a person outside the team 404, no session 401, and
// none of them reaches the write; a team deleted before the write is 404, and a failed read or write 500.
//
// MUST FAIL ON: the owner check dropped (an admin or a member would pass the step for the team); the membership check
// dropped (a person outside the team would learn it exists); the write before the checks; a 200 or a body on success.
func TestCompleteSetupHandler_OnlyTheOwnerPassesTheStep(t *testing.T) {
	team := uuid.New().String()
	down := errors.New("connection refused")
	for _, tc := range []struct {
		name      string
		teamID    string
		user      string
		store     fakeSetupStore
		wantCode  int
		wantWrite bool
	}{
		{"the owner", team, "owner-1", fakeSetupStore{role: "owner", found: true}, http.StatusNoContent, true},
		{"an admin", team, "admin-1", fakeSetupStore{role: "admin", found: true}, http.StatusForbidden, false},
		{"a member", team, "member-1", fakeSetupStore{role: "member", found: true}, http.StatusForbidden, false},
		{"a person outside the team", team, "stranger-1", fakeSetupStore{found: true}, http.StatusNotFound, false},
		{"no session", team, "", fakeSetupStore{role: "owner", found: true}, http.StatusUnauthorized, false},
		{"a path that is no team id", "not-a-team", "owner-1", fakeSetupStore{role: "owner", found: true}, http.StatusBadRequest, false},
		{"the role read fails", team, "owner-1", fakeSetupStore{roleErr: down}, http.StatusInternalServerError, false},
		{"the team is deleted before the write", team, "owner-1", fakeSetupStore{role: "owner"}, http.StatusNotFound, true},
		{"the write fails", team, "owner-1", fakeSetupStore{role: "owner", err: down}, http.StatusInternalServerError, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			w := postCompleteSetup(completeSetupRouter(&store, tc.user), tc.teamID)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantCode, w.Body.String())
			}
			wrote := len(store.stamped) == 1 && store.stamped[0] == tc.teamID
			if wrote != tc.wantWrite || len(store.stamped) > 1 {
				t.Errorf("the handler asked to stamp %v, want a write for %s: %v", store.stamped, tc.teamID, tc.wantWrite)
			}
			if tc.wantCode == http.StatusNoContent && w.Body.Len() != 0 {
				t.Errorf("a 204 with a body: %q", w.Body.String())
			}
		})
	}
}

// TestMeTeamResponse_SetupCompletedAtIsAlwaysSent: /me's team carries the key whether or not the step was passed, null
// until it was, then the stamp in RFC 3339. The dashboard reads an absent key as a server that does not record the
// step, so the key may never be omitted.
//
// MUST FAIL ON: omitempty on the field, or a renamed key.
func TestMeTeamResponse_SetupCompletedAtIsAlwaysSent(t *testing.T) {
	notYet, err := json.Marshal(meTeamResponse{ID: "t1", Features: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(notYet), `"setup_completed_at":null`) {
		t.Errorf("a team that has not passed the step encodes as %s, want \"setup_completed_at\":null", notYet)
	}
	at := time.Date(2026, 12, 7, 9, 15, 30, 0, time.UTC)
	passed, err := json.Marshal(meTeamResponse{ID: "t1", SetupCompletedAt: &at, Features: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(passed), `"setup_completed_at":"2026-12-07T09:15:30Z"`) {
		t.Errorf("a team that passed the step encodes as %s, want \"setup_completed_at\":\"2026-12-07T09:15:30Z\"", passed)
	}
}

// setupStampOf reads a team's setup_completed_at from the test database.
func setupStampOf(t *testing.T, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, teamID string) sql.NullTime {
	t.Helper()
	var at sql.NullTime
	if err := db.QueryRowContext(context.Background(), `SELECT setup_completed_at FROM organizations WHERE id = $1`, teamID).Scan(&at); err != nil {
		t.Fatalf("read setup_completed_at of %s: %v", teamID, err)
	}
	return at
}

// TestCompleteSetupHandler_AgainstPostgres runs the route on a test database: a person with no session, an admin, a
// member, the owner of another team and a team that does not exist are refused (401, 403, 403, 404, 404) and stamp
// nothing; the owner's call answers 204 and stamps the team; a second call answers 204 and keeps the first stamp; the
// other team is never stamped.
//
// MUST FAIL ON: a write that moves the stamp on a repeat (no COALESCE); a write by a role other than the owner; a
// statement that stamps more than the path's team.
func TestCompleteSetupHandler_AgainstPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner, stranger := uuid.New().String(), uuid.New().String()
	team, err := db.CreateOrganizationWithOwner(ctx, "Plan step", "plan-step-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed the team: %v", err)
	}
	cleanupOrgRoute(t, db, team.ID)
	other, err := db.CreateOrganizationWithOwner(ctx, "Elsewhere", "elsewhere-"+uuid.New().String()[:8], stranger)
	if err != nil {
		t.Fatalf("seed another team: %v", err)
	}
	cleanupOrgRoute(t, db, other.ID)
	admin := dbtesting.SeedOrgMemberAs(t, db, team.ID, uuid.New().String(), "admin")
	member := dbtesting.SeedOrgMemberAs(t, db, team.ID, uuid.New().String(), "member")

	if got := setupStampOf(t, db.DB(), team.ID); got.Valid {
		t.Fatalf("a new team starts with setup_completed_at = %v, want NULL", got.Time)
	}
	for _, r := range []struct {
		who, user, teamID string
		want              int
	}{
		{"no session", "", team.ID, http.StatusUnauthorized},
		{"an admin", admin, team.ID, http.StatusForbidden},
		{"a member", member, team.ID, http.StatusForbidden},
		{"the owner of another team", stranger, team.ID, http.StatusNotFound},
		{"the owner, for a team that does not exist", owner, uuid.New().String(), http.StatusNotFound},
	} {
		if w := postCompleteSetup(completeSetupRouter(db, r.user), r.teamID); w.Code != r.want {
			t.Errorf("%s: status = %d, want %d (%s)", r.who, w.Code, r.want, w.Body.String())
		}
	}
	if got := setupStampOf(t, db.DB(), team.ID); got.Valid {
		t.Fatalf("setup_completed_at = %v after refused calls only, want NULL", got.Time)
	}

	if w := postCompleteSetup(completeSetupRouter(db, owner), team.ID); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("the owner's call: status = %d, body %q; want 204 and no body", w.Code, w.Body.String())
	}
	first := setupStampOf(t, db.DB(), team.ID)
	if !first.Valid {
		t.Fatal("setup_completed_at is NULL after the owner passed the step")
	}
	if w := postCompleteSetup(completeSetupRouter(db, owner), team.ID); w.Code != http.StatusNoContent {
		t.Fatalf("the owner's second call: status = %d, want 204 (%s)", w.Code, w.Body.String())
	}
	if got := setupStampOf(t, db.DB(), team.ID); !got.Valid || !got.Time.Equal(first.Time) {
		t.Errorf("the second call moved the stamp to %v (valid %v), want the first, %v", got.Time, got.Valid, first.Time)
	}
	if got := setupStampOf(t, db.DB(), other.ID); got.Valid {
		t.Errorf("another team's setup_completed_at = %v, want NULL", got.Time)
	}
}

// TestMeHandler_SetupCompletedAtIsNullUntilThePlanStepIsPassed: on a test database, the caller's team on /me carries
// setup_completed_at as null while the step was not passed, and the stored stamp once it was.
//
// MUST FAIL ON: ListUserTeams not reading the column, or MeHandler not passing it on.
func TestMeHandler_SetupCompletedAtIsNullUntilThePlanStepIsPassed(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	team := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, team)
	dbtesting.SeedBuiltinRoles(t, db, team)
	user := dbtesting.SeedOrgMemberAs(t, db, team, uuid.New().String(), "owner")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", user) })
	r.GET("/me", MeHandler(db, features.Off()))
	stampOnMe := func() (raw string, value any) {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/me", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
		}
		var body meBody
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, w.Body.String())
		}
		if len(body.Teams) != 1 {
			t.Fatalf("len(teams) = %d, want 1 (%s)", len(body.Teams), w.Body.String())
		}
		v, ok := body.Teams[0]["setup_completed_at"]
		if !ok {
			t.Fatalf("teams[0] has no setup_completed_at key: %s", w.Body.String())
		}
		return w.Body.String(), v
	}

	if raw, v := stampOnMe(); v != nil {
		t.Fatalf("teams[0].setup_completed_at = %v before the step was passed, want null (%s)", v, raw)
	}

	if found, err := db.CompleteOrganizationSetup(ctx, team); err != nil || !found {
		t.Fatalf("CompleteOrganizationSetup = (%v, %v), want (true, nil)", found, err)
	}
	stored := setupStampOf(t, db.DB(), team)
	raw, v := stampOnMe()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("teams[0].setup_completed_at = %#v after the step was passed, want an RFC 3339 string (%s)", v, raw)
	}
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || !stored.Valid || !at.Equal(stored.Time) {
		t.Errorf("teams[0].setup_completed_at = %q (parse error %v), want the stored stamp %v", s, err, stored.Time)
	}
}
