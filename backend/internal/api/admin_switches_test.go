//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// The operator's switches route. The states are features.ReadSwitches', tested there against lists of its own; this
// pins the route's answer and its keys, its auth, its read of the teams, that it reads through the AdminView and never
// the counting Flags, and its mount. None of it depends on which betas Pulse's list holds today, or on there being any.

// teamRowsSource stands for Postgres: the teams it lists, or the error it fails with.
type teamRowsSource struct {
	rows []database.TeamBetaRow
	err  error
	read int
}

func (s *teamRowsSource) ListTeamBetaRows(context.Context) ([]database.TeamBetaRow, error) {
	s.read++
	return s.rows, s.err
}

// threeTeams is org-1, org-2 (beta features on) and org-3.
func threeTeams() *teamRowsSource {
	return &teamRowsSource{rows: []database.TeamBetaRow{{ID: "org-1"}, {ID: "org-2", BetaFeatures: true}, {ID: "org-3"}}}
}

// An unlisted flag's name no list will hold.
const unlistedTestFlag = "zz-switches-route-test-beta"

func switchesRouter(view features.AdminView, src SwitchesTeamSource) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret"}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/switches", AdminSwitchesHandler(view, src))
	return r
}

func getSwitches(r *gin.Engine, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/switches", nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

type switchesAnswer struct {
	RulesLoaded bool `json:"rules_loaded"`
	Counts      struct {
		Switches              int  `json:"switches"`
		Engaged               int  `json:"engaged"`
		Released              int  `json:"released"`
		Unknown               int  `json:"unknown"`
		Betas                 int  `json:"betas"`
		Teams                 *int `json:"teams"`
		TeamsWithBetaFeatures *int `json:"teams_with_beta_features"`
		Unlisted              *int `json:"unlisted"`
	} `json:"counts"`
	Switches []struct {
		Flag        string `json:"flag"`
		State       string `json:"state"`
		FailsClosed bool   `json:"fails_closed"`
		Stops       string `json:"stops"`
	} `json:"switches"`
	Betas []struct {
		Flag    string `json:"flag"`
		Name    string `json:"name"`
		State   string `json:"state"`
		TeamsOn *int   `json:"teams_on"`
		OptIn   bool   `json:"opt_in"`
	} `json:"betas"`
	Unlisted []struct {
		Flag    string `json:"flag"`
		State   string `json:"state"`
		TeamsOn *int   `json:"teams_on"`
	} `json:"unlisted"`
}

func decodeSwitches(t *testing.T, w *httptest.ResponseRecorder) switchesAnswer {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got switchesAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// everyBetaReleased is a Fake in which every beta of Pulse's list is on for everyone, and one flag outside the list is
// open to the teams with beta features on.
func everyBetaReleased() *featurestest.Fake {
	f := featurestest.New()
	for _, b := range features.Betas() {
		f.Set(b.Flag, true)
	}
	f.SetOptIn(unlistedTestFlag, &features.OptIns{})
	return f
}

// TestAdminSwitches_AnswersEverySwitchAndBeta: Warden's key reads every switch with its state, its fail mode and its
// sentence, and every beta of Pulse's list in its order, and the answer carries exactly the keys the page reads, so
// nothing else can ride along unnoticed.
func TestAdminSwitches_AnswersEverySwitchAndBeta(t *testing.T) {
	f := everyBetaReleased()
	f.Set(features.CustomerEmailDisabled, true)
	w := getSwitches(switchesRouter(f, threeTeams()), testInternalSecret)
	got := decodeSwitches(t, w)
	n := len(features.KillSwitches())
	if !got.RulesLoaded || got.Counts.Switches != n || len(got.Switches) != n || got.Counts.Engaged != 1 || got.Counts.Released != n-1 {
		t.Fatalf("answer %s", w.Body.String())
	}
	for _, s := range got.Switches {
		want := "released"
		if s.Flag == features.CustomerEmailDisabled {
			want = "engaged"
		}
		if s.State != want || s.Stops == "" {
			t.Errorf("%s: state %q, sentence %q; want %q with its sentence", s.Flag, s.State, s.Stops, want)
		}
	}
	list := features.Betas()
	if len(got.Betas) != len(list) || got.Counts.Betas != len(list) {
		t.Fatalf("%d betas, count %d; want the list's %d", len(got.Betas), got.Counts.Betas, len(list))
	}
	for i, b := range list {
		row := got.Betas[i]
		if row.Flag != b.Flag || row.Name != b.Name || row.State != "everyone" || row.TeamsOn == nil || *row.TeamsOn != 3 {
			t.Errorf("beta %d = %+v; want %s, released to all 3 teams, in the list's order", i, row, b.Flag)
		}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	if k := strings.Join(keysOf(top), ","); k != "betas,counts,now,rules_loaded,switches,unlisted" {
		t.Errorf("top-level keys %s", k)
	}
	for _, c := range []struct{ key, want string }{
		{"switches", "fails_closed,flag,state,stops"},
		{"betas", "flag,name,opt_in,rollout_percent,state,teams_on"},
		{"unlisted", "flag,rollout_percent,state,teams_on"},
	} {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(top[c.key], &rows); err != nil {
			t.Fatalf("%s: %v", c.key, err)
		}
		if len(rows) == 0 {
			continue // an empty list of betas has no row to read keys from; features pins them with a list of its own
		}
		if k := strings.Join(keysOf(rows[0]), ","); k != c.want {
			t.Errorf("a row of %s has keys %s; want %s", c.key, k, c.want)
		}
	}
	var counts map[string]json.RawMessage
	if err := json.Unmarshal(top["counts"], &counts); err != nil {
		t.Fatal(err)
	}
	if k := strings.Join(keysOf(counts), ","); k != "betas,engaged,released,switches,teams,teams_with_beta_features,unknown,unlisted" {
		t.Errorf("counts keys %s", k)
	}
}

// TestAdminSwitches_ReadsThroughTheViewNeverTheCountingFlags: every evaluation the route makes goes through the view's
// path, so the page counts no use in Unleash; the teams come from the database once per request, each with its own
// beta-features switch.
func TestAdminSwitches_ReadsThroughTheViewNeverTheCountingFlags(t *testing.T) {
	f := everyBetaReleased()
	src := threeTeams()
	got := decodeSwitches(t, getSwitches(switchesRouter(f, src), testInternalSecret))
	if src.read != 1 {
		t.Errorf("the teams were read %d times; want once", src.read)
	}
	if seen := f.Seen(); len(seen) != 0 {
		t.Errorf("%d evaluations went through the counting Flags: %+v", len(seen), seen)
	}
	passed := map[string]bool{}
	for _, e := range f.Evaluated() {
		if e.OrgID == "org-2" {
			passed[e.OrgID] = e.BetaFeatures
		}
	}
	if !passed["org-2"] {
		t.Error("org-2 switched beta features on, and the view did not evaluate it so")
	}
	if got.Counts.Teams == nil || *got.Counts.Teams != 3 || got.Counts.TeamsWithBetaFeatures == nil || *got.Counts.TeamsWithBetaFeatures != 1 {
		t.Errorf("counts %+v; want 3 teams, 1 with beta features", got.Counts)
	}
	if len(got.Unlisted) != 1 || got.Unlisted[0].Flag != unlistedTestFlag || got.Unlisted[0].TeamsOn == nil || *got.Unlisted[0].TeamsOn != 1 ||
		got.Counts.Unlisted == nil || *got.Counts.Unlisted != 1 {
		t.Errorf("unlisted %+v (count %v); want the test flag, on for the opted-in team", got.Unlisted, got.Counts.Unlisted)
	}
}

// TestAdminSwitches_TeamsThatCannotBeReadKeepTheSwitches: a database that does not answer costs the team counts and
// nothing else. The page's first question, whether a switch is engaged, needs no database, so it still gets its answer.
func TestAdminSwitches_TeamsThatCannotBeReadKeepTheSwitches(t *testing.T) {
	f := everyBetaReleased()
	f.Set(features.MCPDisabled, true)
	w := getSwitches(switchesRouter(f, &teamRowsSource{err: errors.New("connection refused")}), testInternalSecret)
	got := decodeSwitches(t, w)
	if !got.RulesLoaded || got.Counts.Engaged != 1 || len(got.Switches) != len(features.KillSwitches()) {
		t.Fatalf("the switches did not survive the failed read: %s", w.Body.String())
	}
	if got.Counts.Teams != nil || got.Counts.TeamsWithBetaFeatures != nil {
		t.Errorf("team counts %v, %v; want null when the teams could not be read", got.Counts.Teams, got.Counts.TeamsWithBetaFeatures)
	}
	for _, b := range got.Betas {
		if b.TeamsOn != nil {
			t.Errorf("%s counts %d teams that could not be read", b.Flag, *b.TeamsOn)
		}
		if b.State != "everyone" {
			t.Errorf("%s reads %q; want everyone, which the probe tells without the teams", b.Flag, b.State)
		}
	}
	if strings.Contains(w.Body.String(), "connection refused") {
		t.Error("the database's error reached the answer")
	}
}

// TestAdminSwitches_BeforeTheRulesLoad: a replica whose view has not loaded the rules says so, and reads no switch as
// released and no beta as anything; with no view at all, the same.
func TestAdminSwitches_BeforeTheRulesLoad(t *testing.T) {
	f := everyBetaReleased()
	f.SetReady(false)
	for name, view := range map[string]features.AdminView{"rules not loaded": f, "no view": nil} {
		got := decodeSwitches(t, getSwitches(switchesRouter(view, threeTeams()), testInternalSecret))
		if got.RulesLoaded || got.Counts.Unknown != len(got.Switches) || len(got.Switches) == 0 {
			t.Errorf("%s: %+v; want rules_loaded false and every switch unknown", name, got)
		}
		for _, s := range got.Switches {
			if s.State != "unknown" {
				t.Errorf("%s: %s reads %q", name, s.Flag, s.State)
			}
		}
		for _, b := range got.Betas {
			if b.State != "unknown" || b.TeamsOn != nil {
				t.Errorf("%s: beta %s reads %q with %v teams; want unknown, not counted", name, b.Flag, b.State, b.TeamsOn)
			}
		}
		if got.Unlisted == nil || len(got.Unlisted) != 0 || got.Counts.Unlisted != nil {
			t.Errorf("%s: unlisted %+v (count %v); want an empty list and no count", name, got.Unlisted, got.Counts.Unlisted)
		}
	}
}

// TestAdminSwitches_IsWardensAlone: no key, 401; another caller's key (ciphera-id's), 403; Warden's, 200. A refused
// caller does not reach the database.
func TestAdminSwitches_IsWardensAlone(t *testing.T) {
	src := threeTeams()
	r := switchesRouter(featurestest.New(), src)
	for _, c := range []struct {
		name   string
		secret string
		want   int
	}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
		{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
		if w := getSwitches(r, c.secret); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
	if src.read != 1 {
		t.Errorf("the teams were read %d times for 4 callers; want once, for Warden's", src.read)
	}
}

// TestAdminSwitches_IsMountedOnlyOnTheInternalAdminSurface reads main.go: one mount, on internalAdmin, GET, with the
// process's AdminView (never the counting featureFlags) and its database; the view is the one NewAdminView builds; a
// comment naming the handler does not count as a mount.
func TestAdminSwitches_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	var mounts []string
	for _, line := range strings.Split(code, "\n") {
		if strings.Contains(line, "AdminSwitchesHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("AdminSwitchesHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^internalAdmin\.GET\("/switches", api\.AdminSwitchesHandler\(featuresView, db\)\)$`).MatchString(mounts[0]) {
		t.Errorf("mounted outside internalAdmin, with the wrong verb or path, or without the process's view and database:\n  %s", mounts[0])
	}
	if !regexp.MustCompile(`featuresView, err := features\.NewAdminView\(`).MatchString(code) {
		t.Error("featuresView is not the AdminView features.NewAdminView builds")
	}
}
