package api

// R68 (04-12-2026): POST /api/v1/organizations gives a new team its creator's beta switch, read
// from the team named by X-Pulse-Team through the creator's own membership, in the creation's own
// transaction, while the setup flow's beta is on for that team. DB-backed; self-skips without
// TEST_DATABASE_URL. Selected in CI by ci/selectors/test/integration/internal/api/new-team-beta.txt.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

func newTeamRouter(db *database.Client, optIns *features.OptIns, flags features.Flags, userID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/organizations")
	g.Use(func(c *gin.Context) {
		c.Set("userID", userID)
		c.Next()
	})
	g.POST("", CreateOrganizationHandler(db, orgRoutesCfg(), nil, optIns, flags, nil))
	return r
}

// createTeamFrom posts a new team, naming header as X-Pulse-Team when it is not "", and answers the
// team as created (registered for cleanup).
func createTeamFrom(t *testing.T, db *database.Client, r *gin.Engine, header string) database.Organization {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": "New team", "slug": "new-team-" + uuid.New().String()[:8]})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set("X-Pulse-Team", header)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	var org database.Organization
	if err := json.Unmarshal(w.Body.Bytes(), &org); err != nil || org.ID == "" {
		t.Fatalf("decode the created team: %v (%s)", err, w.Body.String())
	}
	cleanupOrgRoute(t, db, org.ID)
	return org
}

// seedTeam makes a team owned by owner with its beta switch as given.
func seedTeam(t *testing.T, db *database.Client, owner string, beta bool) string {
	t.Helper()
	ctx := context.Background()
	org, err := db.CreateOrganizationWithOwner(ctx, "Creator's team", "creators-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed team: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)
	if beta {
		if _, err := db.SetBetaFeatures(ctx, org.ID, true); err != nil {
			t.Fatalf("seed beta switch: %v", err)
		}
	}
	return org.ID
}

// storedBeta is the team's switch as Postgres has it.
func storedBeta(t *testing.T, db *database.Client, orgID string) bool {
	t.Helper()
	var on bool
	if err := db.DB().QueryRow(`SELECT beta_features_enabled FROM organizations WHERE id = $1`, orgID).Scan(&on); err != nil {
		t.Fatalf("read the stored switch of %s: %v", orgID, err)
	}
	return on
}

// auditActions lists orgID's audit rows: action and payload, oldest first.
func auditActions(t *testing.T, db *database.Client, orgID string) []string {
	t.Helper()
	rows, err := db.DB().Query(`SELECT action, payload::text FROM org_audit_log WHERE org_id = $1 ORDER BY occurred_at, action`, orgID)
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var action, payload string
		if err := rows.Scan(&action, &payload); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		out = append(out, action+" "+payload)
	}
	return out
}

// betaRowOf is the org_beta_features_changed payload of orgID's audit rows, or nil when it has none.
func betaRowOf(t *testing.T, db *database.Client, orgID string) map[string]interface{} {
	t.Helper()
	var raw []byte
	err := db.DB().QueryRow(`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'org_beta_features_changed'`, orgID).Scan(&raw)
	if err != nil {
		return nil
	}
	var p map[string]interface{}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return p
}

func TestCreateOrganizationHandler_NewTeamTakesItsCreatorsBetaSwitch(t *testing.T) {
	db := dbtesting.OpenDB(t)
	for _, form := range []string{"canonical", "upper case"} {
		t.Run(form, func(t *testing.T) {
			creator := uuid.New().String()
			from := seedTeam(t, db, creator, true)
			optIns := &features.OptIns{}
			optIns.Set(from, true)
			flags := featurestest.New()
			flags.SetOptIn(setupFlowBeta, optIns) // the setup flow as a beta: on for teams that switched beta on
			header := from
			if form == "upper case" {
				header = strings.ToUpper(from)
			}

			org := createTeamFrom(t, db, newTeamRouter(db, optIns, flags, creator), header)
			if !org.BetaFeaturesEnabled {
				t.Error("the answer says beta features are off, want on (the creator's team has them on)")
			}
			if !storedBeta(t, db, org.ID) {
				t.Error("the stored switch is off, want on")
			}
			if !optIns.Has(org.ID) {
				t.Error("the new team is not in this replica's opt-in set: the next /me here would hide its betas")
			}
			if !flags.Enabled(setupFlowBeta, features.Subject{UserID: creator, OrganizationID: org.ID}) {
				t.Error("the setup flow is off for the new team, want on: its next screens would be the old ones")
			}
			row := betaRowOf(t, db, org.ID)
			if row == nil || row["from"] != false || row["to"] != true || row["via"] != "team_created" || len(row) != 3 {
				t.Errorf("org_beta_features_changed payload = %v, want exactly from false, to true, via team_created", row)
			}
			if got := auditActions(t, db, org.ID); len(got) != 2 {
				t.Errorf("audit rows = %v, want org_created and org_beta_features_changed", got)
			}
			if storedBeta(t, db, from) != true {
				t.Error("the creator's team changed")
			}
		})
	}
}

func TestCreateOrganizationHandler_NewTeamStartsOffUnlessTheCreatorIsInAnOnTeam(t *testing.T) {
	db := dbtesting.OpenDB(t)
	cases := []struct {
		name string
		// setup answers the header to send and a note; it may seed teams.
		setup func(t *testing.T, creator string, optIns *features.OptIns) string
	}{
		{"no header", func(t *testing.T, creator string, optIns *features.OptIns) string {
			optIns.Set(seedTeam(t, db, creator, true), true)
			return ""
		}},
		{"a header that is not a uuid", func(t *testing.T, creator string, optIns *features.OptIns) string {
			optIns.Set(seedTeam(t, db, creator, true), true)
			return "not-a-team"
		}},
		{"a team that does not exist", func(t *testing.T, creator string, optIns *features.OptIns) string {
			ghost := uuid.New().String()
			optIns.Set(ghost, true)
			return ghost
		}},
		{"an on team the creator is not in", func(t *testing.T, creator string, optIns *features.OptIns) string {
			other := seedTeam(t, db, uuid.New().String(), true)
			optIns.Set(other, true)
			return other
		}},
		{"the creator's team has beta features off", func(t *testing.T, creator string, optIns *features.OptIns) string {
			return seedTeam(t, db, creator, false)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			creator := uuid.New().String()
			optIns := &features.OptIns{}
			flags := featurestest.New()
			flags.Set(setupFlowBeta, true) // the gate is open: only membership and the switch decide
			header := tc.setup(t, creator, optIns)

			org := createTeamFrom(t, db, newTeamRouter(db, optIns, flags, creator), header)
			if org.BetaFeaturesEnabled || storedBeta(t, db, org.ID) {
				t.Error("the new team starts with beta features on, want off")
			}
			if optIns.Has(org.ID) {
				t.Error("the new team joined the opt-in set")
			}
			if row := betaRowOf(t, db, org.ID); row != nil {
				t.Errorf("an org_beta_features_changed row was written: %v", row)
			}
		})
	}
}

// While the setup flow is a beta, R68 rides with it: a creator whose team has beta features on but not
// the setup flow (its rules not loaded yet, or the beta closed to that team) makes a team as before.
func TestCreateOrganizationHandler_NewTeamStartsOffWhileTheSetupFlowIsOffForTheCreatorsTeam(t *testing.T) {
	db := dbtesting.OpenDB(t)
	for _, state := range []string{"beta closed to the team", "rules not loaded"} {
		t.Run(state, func(t *testing.T) {
			creator := uuid.New().String()
			from := seedTeam(t, db, creator, true)
			optIns := &features.OptIns{}
			optIns.Set(from, true)
			flags := featurestest.New()
			if state == "rules not loaded" {
				flags.Set(setupFlowBeta, true)
				flags.SetReady(false)
			}

			org := createTeamFrom(t, db, newTeamRouter(db, optIns, flags, creator), from)
			if org.BetaFeaturesEnabled || storedBeta(t, db, org.ID) {
				t.Error("the new team starts with beta features on while the setup flow is off for the creator's team")
			}
			if row := betaRowOf(t, db, org.ID); row != nil {
				t.Errorf("an org_beta_features_changed row was written: %v", row)
			}
		})
	}
}

// The copy is part of the creation's transaction: a create that fails leaves no team, no member, no
// role and no switch behind.
func TestCreateOrganizationWithOwnerFrom_ATakenAddressLeavesNothing(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	creator := uuid.New().String()
	from := seedTeam(t, db, creator, true)
	taken := "taken-" + uuid.New().String()[:8]
	first, err := db.CreateOrganizationWithOwnerFrom(ctx, "First", taken, creator, from)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	cleanupOrgRoute(t, db, first.ID)
	if !first.BetaFeaturesEnabled {
		t.Fatal("the first team did not take the switch")
	}
	var teamsBefore int
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_members WHERE user_id = $1`, creator).Scan(&teamsBefore); err != nil {
		t.Fatalf("count memberships: %v", err)
	}

	_, err = db.CreateOrganizationWithOwnerFrom(ctx, "Second", taken, creator, from)
	if err != database.ErrSlugTaken {
		t.Fatalf("second create with a taken address: err = %v, want ErrSlugTaken", err)
	}
	var named, teamsAfter int
	if err := db.DB().QueryRow(`SELECT count(*) FROM organizations WHERE name = 'Second' AND slug = $1`, taken).Scan(&named); err != nil {
		t.Fatalf("count teams: %v", err)
	}
	if err := db.DB().QueryRow(`SELECT count(*) FROM organization_members WHERE user_id = $1`, creator).Scan(&teamsAfter); err != nil {
		t.Fatalf("count memberships: %v", err)
	}
	if named != 0 || teamsAfter != teamsBefore {
		t.Errorf("a failed create left %d team(s) named Second and %d -> %d memberships, want none and no change", named, teamsBefore, teamsAfter)
	}
}
