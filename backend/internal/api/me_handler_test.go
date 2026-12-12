package api

// PULSE-89 (§7 Phase 2 item 7). DB-backed; self-skips without
// TEST_DATABASE_URL (dbtesting.OpenDB). Selected in CI by the
// TestMeHandler prefix in .woodpecker/test.yml.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

type meBody struct {
	UserID        string           `json:"user_id"`
	Teams         []map[string]any `json:"teams"`
	DefaultTeamID *string          `json:"default_team_id"`
	Betas         []map[string]any `json:"betas"`
}

// checkMeBetas asserts /me's betas are Pulse's list exactly: every beta, in the list's order, each with exactly a flag
// and a name. The same list for every caller, whatever their teams have on.
func checkMeBetas(t *testing.T, raw []byte, betas []map[string]any) {
	t.Helper()
	if !strings.Contains(string(raw), `"betas":[`) {
		t.Errorf("body = %s, want a betas array", raw)
	}
	list := features.Betas()
	if len(betas) != len(list) {
		t.Fatalf("len(betas) = %d, want the list's %d", len(betas), len(list))
	}
	for i, b := range list {
		if len(betas[i]) != 2 || betas[i]["flag"] != b.Flag || betas[i]["name"] != b.Name {
			t.Errorf("betas[%d] = %v, want exactly {flag: %q, name: %q}", i, betas[i], b.Flag, b.Name)
		}
	}
}

// TestMeBetas_IsPulsesListInOrder: what /me sends as betas is Pulse's list (features.Betas), every entry in order, and
// an array even if the list were empty.
//
// MUST FAIL ON: an entry dropped or reordered; a name sent as a flag; a nil list, which encodes as null.
func TestMeBetas_IsPulsesListInOrder(t *testing.T) {
	got := meBetas()
	list := features.Betas()
	if got == nil || len(got) != len(list) {
		t.Fatalf("meBetas() = %#v; want the list's %d entries", got, len(list))
	}
	for i, b := range list {
		if got[i].Flag != b.Flag || got[i].Name != b.Name {
			t.Errorf("meBetas()[%d] = %+v; want %+v", i, got[i], b)
		}
	}
	body, err := json.Marshal(meResponse{Teams: []meTeamResponse{}, Betas: got})
	if err != nil {
		t.Fatal(err)
	}
	var decoded meBody
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	checkMeBetas(t, body, decoded.Betas)
}

// TestMeBetas_AnEmptyListIsAnArray: a week with no beta sends `"betas":[]`, never null or an absent key, which the
// dashboard would read as an older Pulse (the features half is TestBetas_AnEmptyListIsAcceptedEndToEnd).
//
// MUST FAIL ON: a nil list for an empty one.
func TestMeBetas_AnEmptyListIsAnArray(t *testing.T) {
	for name, list := range map[string][]features.Beta{"empty": {}, "nil": nil} {
		body, err := json.Marshal(meResponse{Teams: []meTeamResponse{}, Betas: meBetasFrom(list)})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `"betas":[]`) {
			t.Errorf("%s list: body = %s; want \"betas\":[]", name, body)
		}
	}
}

func TestMeHandler_ShapeAndHeaderIgnored(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	cleanupTombstoneOrg(t, db, org)
	dbtesting.SeedBuiltinRoles(t, db, org)
	user := dbtesting.SeedOrgMemberAs(t, db, org, uuid.New().String(), "owner")
	if err := db.CompleteOrganizationOnboarding(ctx, org); err != nil {
		t.Fatalf("complete onboarding: %v", err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", user) })
	// OPS-27: beta-x is on for this team only; teams[].features must say so.
	flags := featurestest.New()
	flags.SetFor("beta-x", org)
	flags.SetFor("beta-elsewhere", uuid.New().String())
	r.GET("/me", MeHandler(db, flags))

	// X-Pulse-Team names a team the caller is not even in — MeHandler must
	// ignore it entirely and still answer the caller's own teams.
	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	req.Header.Set("X-Pulse-Team", uuid.New().String())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}

	var body meBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, w.Body.String())
	}
	if body.UserID != user {
		t.Errorf("user_id = %q, want %q", body.UserID, user)
	}
	if len(body.Teams) != 1 {
		t.Fatalf("len(teams) = %d, want 1", len(body.Teams))
	}
	team := body.Teams[0]
	if team["id"] != org {
		t.Errorf("teams[0].id = %v, want %q", team["id"], org)
	}
	if team["role"] != "owner" {
		t.Errorf("teams[0].role = %v, want %q", team["role"], "owner")
	}
	if team["name"] != "Test Org" {
		t.Errorf("teams[0].name = %v, want %q (the Phase 1 copy, present because SeedOrg wrote it)", team["name"], "Test Org")
	}
	if body.DefaultTeamID == nil || *body.DefaultTeamID != org {
		t.Errorf("default_team_id = %v, want %q", body.DefaultTeamID, org)
	}
	if got, ok := team["features"].([]any); !ok || len(got) != 1 || got[0] != "beta-x" {
		t.Errorf("teams[0].features = %#v, want [\"beta-x\"] (evaluated for this team, not another)", team["features"])
	}
	// Pulse's list of betas, whatever this team has on.
	checkMeBetas(t, w.Body.Bytes(), body.Betas)
}

func TestMeHandler_NoTeamsIsAnEmptyArray(t *testing.T) {
	db := dbtesting.OpenDB(t)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", uuid.New().String()) })
	r.GET("/me", MeHandler(db, features.Off()))

	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	// Assert the RAW body contains "teams":[] rather than "teams":null — the
	// whole point of the non-nil-slice discipline in ListUserTeams/MeHandler.
	if want := `"teams":[]`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("body = %s, want it to contain %q", w.Body.String(), want)
	}

	var body meBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.DefaultTeamID != nil {
		t.Errorf("default_team_id = %v, want nil", body.DefaultTeamID)
	}
	// A person in no team gets the same list of betas: it is Pulse's, not a team's.
	checkMeBetas(t, w.Body.Bytes(), body.Betas)
}
