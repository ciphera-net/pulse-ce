package features_test

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// The operator's view of the kill switches and the betas (Warden's Switches and betas page). An external test package,
// so the Fake that answers as the Unleash-backed Flags and AdminView do can drive it. The betas are read for a list of
// this file's own, never the embedded one, so the list's normal life (a beta joins, a released one leaves, a week with
// none) cannot break these tests.

var viewNow = time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)

// viewList is the list the view is read for here.
var viewList = []features.Beta{
	{Flag: "team-beta", Name: "Team beta"}, {Flag: "optin-beta", Name: "Opt-in beta"}, {Flag: "released", Name: "Released"},
	{Flag: "switched-off", Name: "Switched off"}, {Flag: "absent", Name: "Absent"}, {Flag: "rolling", Name: "Rolling"},
}

// viewTeams is three teams: org-ciphera (the team a beta names), org-opted (switched beta features on), org-plain.
func viewTeams() *features.Teams {
	return &features.Teams{List: []features.Team{{ID: "org-ciphera"}, {ID: "org-opted", BetaFeatures: true}, {ID: "org-plain"}}}
}

// checkRegistryCarried asserts the view lists every switch once, in the registry's order, with its own fail mode and
// sentence, and that the counts add up to the rows.
func checkRegistryCarried(t *testing.T, v features.SwitchesView) {
	t.Helper()
	reg := features.KillSwitches()
	if len(v.Switches) != len(reg) || v.Counts.Switches != len(reg) {
		t.Fatalf("%d rows, count %d; want every one of the %d switches", len(v.Switches), v.Counts.Switches, len(reg))
	}
	for i, k := range reg {
		s := v.Switches[i]
		if s.Flag != k.Flag || s.FailsClosed != k.FailClosed || s.Stops != k.Stops {
			t.Errorf("row %d = %+v; want %s in the registry's order with its fail mode and sentence", i, s, k.Flag)
		}
	}
	if v.Counts.Engaged+v.Counts.Released+v.Counts.Unknown != v.Counts.Switches {
		t.Errorf("counts %+v do not add up", v.Counts)
	}
}

// TestReadSwitches_BeforeTheRulesLoadEverySwitchIsUnknown: a process that has not loaded the rules cannot read a
// switch, whatever Unleash holds and whatever the code does meanwhile.
//
// MUST FAIL ON: a switch shown as released before the rules have loaded (a fail-open switch's Disabled answers false
// then); a fail-closed switch shown as engaged by its fail mode; a switch set in Unleash leaking through before the
// load; the fail mode or the sentence not carried; a switch left out or out of order.
func TestReadSwitches_BeforeTheRulesLoadEverySwitchIsUnknown(t *testing.T) {
	f := featurestest.New()
	f.Set(features.MCPDisabled, true)
	f.SetReady(false)

	v := features.ReadSwitches(f, viewList, viewTeams(), viewNow)
	if v.RulesLoaded {
		t.Error("rules_loaded is true before the rules loaded")
	}
	checkRegistryCarried(t, v)
	for _, s := range v.Switches {
		if s.State != features.SwitchUnknown {
			t.Errorf("%s reads %q before the rules loaded; want unknown", s.Flag, s.State)
		}
	}
	if v.Counts.Unknown != len(v.Switches) || v.Counts.Engaged != 0 || v.Counts.Released != 0 {
		t.Errorf("counts %+v; want every switch unknown", v.Counts)
	}
	if !v.Now.Equal(viewNow) || v.Now.Location() != time.UTC {
		t.Errorf("now %v; want the read's instant in UTC", v.Now)
	}

	// * Nothing to read at all (no view): unknown too, never released.
	v = features.ReadSwitches(nil, viewList, viewTeams(), viewNow)
	if v.RulesLoaded || v.Counts.Unknown != len(v.Switches) {
		t.Errorf("with no view: rules_loaded %t, counts %+v; want every switch unknown", v.RulesLoaded, v.Counts)
	}
}

// TestReadSwitches_OnceLoadedEachSwitchReadsItsFlag: after the load a switch is engaged exactly when Unleash has its
// flag on, whatever its fail mode, as the code it guards reads it.
//
// MUST FAIL ON: engaged and released swapped; a fail-closed switch still shown as engaged after the load when its
// flag is off; a switch scoped to one team read as engaged (a kill switch is global, evaluated for nobody); the
// counts disagreeing with the rows.
func TestReadSwitches_OnceLoadedEachSwitchReadsItsFlag(t *testing.T) {
	f := featurestest.New()
	f.Set(features.MCPDisabled, true)           // fails open
	f.Set(features.CustomerEmailDisabled, true) // fails closed
	f.SetFor(features.WeeklySummaryDisabled, "org-1")

	v := features.ReadSwitches(f, viewList, viewTeams(), viewNow)
	if !v.RulesLoaded {
		t.Fatal("rules_loaded is false once the rules loaded")
	}
	checkRegistryCarried(t, v)
	engaged := map[string]bool{features.MCPDisabled: true, features.CustomerEmailDisabled: true}
	for _, s := range v.Switches {
		want := features.SwitchReleased
		if engaged[s.Flag] {
			want = features.SwitchEngaged
		}
		if s.State != want {
			t.Errorf("%s reads %q; want %q", s.Flag, s.State, want)
		}
	}
	if v.Counts.Engaged != 2 || v.Counts.Released != len(v.Switches)-2 || v.Counts.Unknown != 0 {
		t.Errorf("counts %+v; want 2 engaged and the rest released", v.Counts)
	}
}

// With no Unleash (local development) the view is always ready and each switch answers its fail mode, which is what the
// code then does: the view says so rather than "unknown", because there are no rules to wait for.
func TestReadSwitches_WithoutUnleashShowsWhatTheCodeDoes(t *testing.T) {
	v := features.ReadSwitches(features.OffView(), viewList, viewTeams(), viewNow)
	if !v.RulesLoaded {
		t.Fatal("OffView is always ready")
	}
	for _, s := range v.Switches {
		want := features.SwitchReleased
		if s.FailsClosed {
			want = features.SwitchEngaged
		}
		if s.State != want {
			t.Errorf("%s reads %q under OffView; want %q (its fail mode)", s.Flag, s.State, want)
		}
	}
	for _, b := range v.Betas {
		if b.State != features.BetaMissing || intOr(b.TeamsOn) != 0 {
			t.Errorf("%s under OffView = %q with %v teams; want missing with 0", b.Flag, b.State, intOr(b.TeamsOn))
		}
	}
	if len(v.Unlisted) != 0 || intOr(v.Counts.Unlisted) != 0 {
		t.Errorf("unlisted under OffView = %+v (count %v); want none", v.Unlisted, intOr(v.Counts.Unlisted))
	}
}

// ── the betas ─────────────────────────────────────────────────────────────────

func betaRow(t *testing.T, v features.SwitchesView, flag string) features.BetaView {
	t.Helper()
	for _, b := range v.Betas {
		if b.Flag == flag {
			return b
		}
	}
	t.Fatalf("%s is not among the betas %+v", flag, v.Betas)
	return features.BetaView{}
}

func intOr(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func floatOr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// checkListCarried asserts the view lists every beta of list once, in its order, with its name.
func checkListCarried(t *testing.T, v features.SwitchesView, list []features.Beta) {
	t.Helper()
	if len(v.Betas) != len(list) || v.Counts.Betas != len(list) {
		t.Fatalf("%d beta rows, count %d; want every one of the %d betas", len(v.Betas), v.Counts.Betas, len(list))
	}
	for i, b := range list {
		if v.Betas[i].Flag != b.Flag || v.Betas[i].Name != b.Name {
			t.Errorf("beta row %d = %s %q; want %s %q in the list's order", i, v.Betas[i].Flag, v.Betas[i].Name, b.Flag, b.Name)
		}
	}
}

// viewFake is the Fake every beta test reads: each listed beta in a different state, flags the list does not name, a
// kill switch and a team-only flag that are not betas, and the rule of a share below 100 %.
func viewFake() *featurestest.Fake {
	o := &features.OptIns{}
	o.Set("org-opted", true)
	f := featurestest.New()
	f.SetFor("team-beta", "org-ciphera")
	f.SetFor("optin-beta", "org-ciphera")
	f.SetOptIn("optin-beta", o)
	f.Set("released", true)
	f.Set("switched-off", false)
	f.SetRule(features.FlagRule{Name: "rolling", Enabled: true, DependsOn: []features.DependencyRule{},
		Strategies: []features.StrategyRule{{Name: "flexibleRollout", Fields: []string{}, Percent: 40, Stickiness: "default"}}})
	// * Flags the list does not name, given out of order: two that Unleash opens to the opted-in teams (one by its
	// * tables, one partial whose rule reads the beta-features field), and three that are not betas.
	f.SetOptIn("zeta-beta", o)
	f.SetRule(features.FlagRule{Name: "alpha-half", Enabled: true, DependsOn: []features.DependencyRule{},
		Strategies: []features.StrategyRule{{Name: "flexibleRollout", Fields: []string{features.BetaFeaturesField}, Percent: 25, Stickiness: "default"}}})
	f.SetOptIn(features.CustomerEmailDisabled, o)
	f.SetFor("team-only", "org-ciphera")
	f.SetRule(features.FlagRule{Name: "user-drawn", Enabled: true, DependsOn: []features.DependencyRule{},
		Strategies: []features.StrategyRule{{Name: "flexibleRollout", Fields: []string{}, Percent: 100, Stickiness: "userId"}}})
	return f
}

// TestReadSwitches_BeforeTheRulesLoadEveryBetaIsUnknown: before the view's rules load no beta can be read, so every
// beta is unknown with no team count, and no flag can be listed as unlisted. The teams still count, from Postgres.
//
// MUST FAIL ON: a beta read as off or missing before the load (a guess); a team count before the load; an unlisted flag
// listed, or a count of 0 unlisted given, before the rules say anything; the list's order or names not carried.
func TestReadSwitches_BeforeTheRulesLoadEveryBetaIsUnknown(t *testing.T) {
	f := viewFake()
	f.SetReady(false)
	for name, view := range map[string]features.AdminView{"rules not loaded": f, "no view": nil} {
		v := features.ReadSwitches(view, viewList, viewTeams(), viewNow)
		checkListCarried(t, v, viewList)
		for _, b := range v.Betas {
			if b.State != features.BetaUnknown || b.TeamsOn != nil || b.RolloutPercent != nil || b.OptIn {
				t.Errorf("%s: %+v; want unknown with nothing counted", name, b)
			}
		}
		if v.Unlisted == nil || len(v.Unlisted) != 0 || v.Counts.Unlisted != nil {
			t.Errorf("%s: unlisted %+v, count %v; want none listed and the count not known", name, v.Unlisted, intOr(v.Counts.Unlisted))
		}
		if intOr(v.Counts.Teams) != 3 || intOr(v.Counts.TeamsWithBetaFeatures) != 1 {
			t.Errorf("%s: teams %v, with beta features %v; want 3 and 1 (read from Postgres, not Unleash)",
				name, intOr(v.Counts.Teams), intOr(v.Counts.TeamsWithBetaFeatures))
		}
	}
}

// TestReadSwitches_EachBetaIsTheViewsAnswer: once loaded, each listed beta carries the state the view's evaluation gives
// it and the teams that have it on, each team evaluated with its own beta-features switch; the flags Unleash opens to
// the opted-in teams that the list does not name are listed by name. Nothing goes through the counting path.
//
// MUST FAIL ON: a beta for one named team read as off; the opted-in team not counted; a released beta read as a beta; a
// beta Unleash lacks read as off rather than missing; a share below 100 % counted by team; a kill switch, a team-only
// flag or a user-drawn flag listed as unlisted; the unlisted not sorted or their count wrong; any evaluation made
// through the counting path (Enabled), which Unleash would hear of.
func TestReadSwitches_EachBetaIsTheViewsAnswer(t *testing.T) {
	f := viewFake()
	v := features.ReadSwitches(f, viewList, viewTeams(), viewNow)
	if !v.RulesLoaded {
		t.Fatal("rules_loaded is false once the rules loaded")
	}
	checkListCarried(t, v, viewList)
	for _, c := range []struct {
		flag    string
		state   features.BetaState
		teamsOn any
		share   any
		optIn   bool
	}{
		{"team-beta", features.BetaOnly, 1, nil, false},
		{"optin-beta", features.BetaOnly, 2, nil, true},
		{"released", features.BetaEveryone, 3, nil, false},
		{"switched-off", features.BetaOff, 0, nil, false},
		{"absent", features.BetaMissing, 0, nil, false},
		{"rolling", features.BetaPartial, nil, 40.0, false},
	} {
		b := betaRow(t, v, c.flag)
		if b.State != c.state || intOr(b.TeamsOn) != c.teamsOn || floatOr(b.RolloutPercent) != c.share || b.OptIn != c.optIn {
			t.Errorf("%s = state %q, teams_on %v, share %v, opt_in %t; want %q, %v, %v, %t",
				c.flag, b.State, intOr(b.TeamsOn), floatOr(b.RolloutPercent), b.OptIn, c.state, c.teamsOn, c.share, c.optIn)
		}
	}

	var unlisted []string
	for _, u := range v.Unlisted {
		unlisted = append(unlisted, u.Flag+"="+string(u.State))
	}
	if strings.Join(unlisted, ",") != "alpha-half=partial,zeta-beta=beta" || intOr(v.Counts.Unlisted) != 2 {
		t.Errorf("unlisted = %v (count %v); want alpha-half (partial) and zeta-beta (beta), by name", unlisted, intOr(v.Counts.Unlisted))
	}
	if u := v.Unlisted[1]; intOr(u.TeamsOn) != 1 {
		t.Errorf("zeta-beta counts %v teams; want the one opted-in team", intOr(u.TeamsOn))
	}
	if u := v.Unlisted[0]; u.TeamsOn != nil || floatOr(u.RolloutPercent) != 25.0 {
		t.Errorf("alpha-half = %+v; want no team count and its 25 %% share", u)
	}
	if intOr(v.Counts.Teams) != 3 || intOr(v.Counts.TeamsWithBetaFeatures) != 1 {
		t.Errorf("counts %+v; want 3 teams, 1 with beta features", v.Counts)
	}
	checkRegistryCarried(t, v)
	if seen := f.Seen(); len(seen) != 0 {
		t.Errorf("%d evaluations went through the counting path (Enabled): %+v", len(seen), seen)
	}
	if len(f.Evaluated()) == 0 {
		t.Error("nothing went through the view's path")
	}
}

// TestReadSwitches_ProbesAreFreshTeamsNobodyNames: each read asks for two teams that do not exist, drawn afresh, one
// with beta features off and one with them on, and never a real team's id as a probe.
//
// MUST FAIL ON: a fixed probe id (a rule could name it); a real team used as a probe; one probe for both switches.
func TestReadSwitches_ProbesAreFreshTeamsNobodyNames(t *testing.T) {
	probesOf := func(f *featurestest.Fake) (plain, opted map[string]bool) {
		plain, opted = map[string]bool{}, map[string]bool{}
		real := map[string]bool{"org-ciphera": true, "org-opted": true, "org-plain": true, "": true}
		for _, e := range f.Evaluated() {
			if real[e.OrgID] {
				continue
			}
			if e.BetaFeatures {
				opted[e.OrgID] = true
			} else {
				plain[e.OrgID] = true
			}
		}
		return plain, opted
	}
	f := viewFake()
	features.ReadSwitches(f, viewList, viewTeams(), viewNow)
	plain1, opted1 := probesOf(f)
	if len(plain1) != 1 || len(opted1) != 1 {
		t.Fatalf("probes in one read: plain %v, opted %v; want one of each", plain1, opted1)
	}
	for id := range plain1 {
		if opted1[id] {
			t.Error("the same probe stood for both switches")
		}
	}
	g := viewFake()
	features.ReadSwitches(g, viewList, viewTeams(), viewNow)
	plain2, opted2 := probesOf(g)
	for id := range plain2 {
		if plain1[id] {
			t.Error("the plain probe was not drawn afresh")
		}
	}
	for id := range opted2 {
		if opted1[id] {
			t.Error("the opted-in probe was not drawn afresh")
		}
	}
}

// TestReadSwitches_TeamsThatCouldNotBeRead: when Postgres did not answer, the probes still decide what they can (on for
// the plain probe: everyone; for the opted-in probe: a beta), every team count is null rather than 0, and a flag on for
// named teams only, which neither probe has, is unknown rather than off. A switched-off flag is still off.
//
// MUST FAIL ON: a 0 standing for "not counted"; a beta for named teams read as off; the states or the unlisted flags
// dropped with the counts.
func TestReadSwitches_TeamsThatCouldNotBeRead(t *testing.T) {
	v := features.ReadSwitches(viewFake(), viewList, nil, viewNow)
	checkListCarried(t, v, viewList)
	for _, b := range v.Betas {
		if b.TeamsOn != nil {
			t.Errorf("%s counts %d teams with no teams read", b.Flag, *b.TeamsOn)
		}
	}
	for flag, want := range map[string]features.BetaState{
		"team-beta": features.BetaUnknown, "optin-beta": features.BetaOnly, "released": features.BetaEveryone,
		"switched-off": features.BetaOff, "absent": features.BetaMissing, "rolling": features.BetaPartial,
	} {
		if b := betaRow(t, v, flag); b.State != want {
			t.Errorf("%s reads %q without the teams; want %q", flag, b.State, want)
		}
	}
	if len(v.Unlisted) != 2 || v.Unlisted[1].TeamsOn != nil {
		t.Errorf("unlisted = %+v; want both, with no count", v.Unlisted)
	}
	if v.Counts.Teams != nil || v.Counts.TeamsWithBetaFeatures != nil || intOr(v.Counts.Unlisted) != 2 {
		t.Errorf("counts %+v; want the team counts null and 2 unlisted", v.Counts)
	}
}

// An empty list is a list: the view answers `"betas":[]` with a count of 0, and still reads the switches and looks for
// unlisted flags.
func TestReadSwitches_AnEmptyListReadsAsNoBetas(t *testing.T) {
	v := features.ReadSwitches(viewFake(), []features.Beta{}, viewTeams(), viewNow)
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"betas":[]`) || v.Counts.Betas != 0 {
		t.Errorf("answer %s; want \"betas\":[] with a count of 0", body)
	}
	checkRegistryCarried(t, v)
	var flags []string
	for _, u := range v.Unlisted {
		flags = append(flags, u.Flag)
	}
	sort.Strings(flags)
	// * With nothing listed, every flag Unleash opens to the opted-in teams is unlisted; rolling, a share of everyone
	// * that never reads the beta-features field, is not.
	if strings.Join(flags, ",") != "alpha-half,optin-beta,zeta-beta" {
		t.Errorf("unlisted %v; want every flag the opted-in probe has and the plain one does not, and the partial ones reading the beta-features field", flags)
	}
}

// TestReadSwitches_TheAnswersKeys pins the wire: exactly the keys Warden reads, so nothing else rides along unnoticed.
func TestReadSwitches_TheAnswersKeys(t *testing.T) {
	body, err := json.Marshal(features.ReadSwitches(viewFake(), viewList, viewTeams(), viewNow))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]json.RawMessage) string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	if k := keys(top); k != "betas,counts,now,rules_loaded,switches,unlisted" {
		t.Errorf("top-level keys %s", k)
	}
	for key, want := range map[string]string{
		"switches": "fails_closed,flag,state,stops",
		"betas":    "flag,name,opt_in,rollout_percent,state,teams_on",
		"unlisted": "flag,rollout_percent,state,teams_on",
	} {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(top[key], &rows); err != nil || len(rows) == 0 {
			t.Fatalf("%s: %v, %d rows", key, err, len(rows))
		}
		if k := keys(rows[0]); k != want {
			t.Errorf("a row of %s has keys %s; want %s", key, k, want)
		}
	}
	var counts map[string]json.RawMessage
	if err := json.Unmarshal(top["counts"], &counts); err != nil {
		t.Fatal(err)
	}
	if k := keys(counts); k != "betas,engaged,released,switches,teams,teams_with_beta_features,unknown,unlisted" {
		t.Errorf("counts keys %s", k)
	}
}
