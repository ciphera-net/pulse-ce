package features

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The betas view (betas_view.go) against the real SDK: the state of a flag is the SDK's own answer for two probe teams
// and the real teams, read through the AdminView, whose second client counts no use in Unleash (admin_view.go).

func strat(name string, percent float64, stickiness string, fields ...string) StrategyRule {
	if fields == nil {
		fields = []string{}
	}
	return StrategyRule{Name: name, Fields: fields, Percent: percent, Stickiness: stickiness}
}

func flagRule(name string, enabled bool, deps []DependencyRule, s ...StrategyRule) *FlagRule {
	if deps == nil {
		deps = []DependencyRule{}
	}
	if s == nil {
		s = []StrategyRule{}
	}
	return &FlagRule{Name: name, Enabled: enabled, Strategies: s, DependsOn: deps}
}

// TestPerTeam_IsConservative: a team count means something only where the SDK's answer for a team is fixed: the same at
// every evaluation, and the same with or without a user (/me has one, the view does not). Anything the check does not
// know is not fixed.
//
// MUST FAIL ON: a share below 100 % read as fixed; a draw by the user, the session or a field Pulse does not send read
// as fixed; a strategy that reads the user, the session, the request or the host read as fixed; a constraint or a
// segment on a field Pulse does not send read as fixed; a missing segment read as fixed; a parent flag of that kind, or
// one asked for its variants, ignored; a switched-off flag or a 0 % share read as not fixed.
func TestPerTeam_IsConservative(t *testing.T) {
	userParent := flagRule("user-parent", true, nil, strat("flexibleRollout", 100, "userId"))
	fixedParent := flagRule("fixed-parent", true, nil, strat("default", 100, ""))
	grandParent := flagRule("grand", true, []DependencyRule{{Flag: "user-parent"}}, strat("flexibleRollout", 100, "userId"))
	all := map[string]*FlagRule{"user-parent": userParent, "fixed-parent": fixedParent, "grand": grandParent}
	missingSegment := strat("default", 100, "")
	missingSegment.MissingSegment = true
	for _, c := range []struct {
		name string
		rule *FlagRule
		want bool
	}{
		{"default for everyone", flagRule("x", true, nil, strat("default", 100, "")), true},
		{"on with no strategy", flagRule("x", true, nil), true},
		{"switched off, whatever its strategies", flagRule("x", false, nil, strat("gradualRolloutRandom", 50, "")), true},
		{"the team, by orgId", flagRule("x", true, nil, strat("default", 100, "", OrgIDField)), true},
		{"the opt-in, by betaFeatures", flagRule("x", true, nil, strat("flexibleRollout", 100, "default", BetaFeaturesField)), true},
		{"the process and the clock", flagRule("x", true, nil, strat("default", 100, "", "appName", "environment", "currentTime")), true},
		{"a full rollout drawn at random", flagRule("x", true, nil, strat("flexibleRollout", 100, "random")), true},
		{"a full rollout drawn by the team", flagRule("x", true, nil, strat("flexibleRollout", 100, OrgIDField)), true},
		{"a share of 0 turns nobody on", flagRule("x", true, nil, strat("flexibleRollout", 0, "userId", "userId")), true},
		{"a parent that is fixed", flagRule("x", true, []DependencyRule{{Flag: "fixed-parent"}}, strat("default", 100, "")), true},
		{"a parent Unleash does not have", flagRule("x", true, []DependencyRule{{Flag: "no-such-parent"}}, strat("default", 100, "")), true},
		{"a parent with parents of its own fails for everyone", flagRule("x", true, []DependencyRule{{Flag: "grand"}}, strat("default", 100, "")), true},

		{"a share below 100 %", flagRule("x", true, nil, strat("flexibleRollout", 50, "default")), false},
		{"a constrained share below 100 %", flagRule("x", true, nil, strat("flexibleRollout", 50, "default", BetaFeaturesField)), false},
		{"a full rollout drawn by the session", flagRule("x", true, nil, strat("flexibleRollout", 100, "sessionId")), false},
		{"a full rollout drawn by the user", flagRule("x", true, nil, strat("flexibleRollout", 100, "userId")), false},
		{"a full rollout drawn by a field Pulse does not send", flagRule("x", true, nil, strat("flexibleRollout", 100, "tenantTier")), false},
		{"a full rollout with no stickiness", flagRule("x", true, nil, strat("flexibleRollout", 100, "")), false},
		{"a list of user ids", flagRule("x", true, nil, strat("userWithId", 100, "")), false},
		{"a gradual rollout by session, even at 100 %", flagRule("x", true, nil, strat("gradualRolloutSessionId", 100, "")), false},
		{"a gradual rollout by user", flagRule("x", true, nil, strat("gradualRolloutUserId", 100, "")), false},
		{"a gradual random rollout", flagRule("x", true, nil, strat("gradualRolloutRandom", 100, "")), false},
		{"the request's address", flagRule("x", true, nil, strat("remoteAddress", 100, "")), false},
		{"the host", flagRule("x", true, nil, strat("applicationHostname", 100, "")), false},
		{"a strategy this check does not know", flagRule("x", true, nil, strat("pulseCustom", 100, "")), false},
		{"a constraint on the user", flagRule("x", true, nil, strat("default", 100, "", OrgIDField, "userId")), false},
		{"a constraint on the session", flagRule("x", true, nil, strat("default", 100, "", "sessionId")), false},
		{"a missing segment", flagRule("x", true, nil, missingSegment), false},
		{"a parent drawn by the user", flagRule("x", true, []DependencyRule{{Flag: "user-parent"}}, strat("default", 100, "")), false},
		{"a parent asked for its variants", flagRule("x", true, []DependencyRule{{Flag: "fixed-parent", Variants: true}}, strat("default", 100, "")), false},
	} {
		if got := perTeam(c.rule, all); got != c.want {
			t.Errorf("%s: perTeam = %t; want %t", c.name, got, c.want)
		}
	}
}

// betaRules is an Unleash serving one flag per way a beta can be set, each the reviewer's case or a contrast, plus flags
// a list would not name. The segment holds the opt-in (betaFeatures IN [true]). inverted-unlisted and
// optin-child-of-off read the beta-features field but the SDK does not open them to the opted-in teams alone (the
// first is on for everyone else, the second's parent is off), so they are not unlisted: the rules' wording would say
// otherwise.
const betaRules = `{"version":2,"features":[
 {"name":"stick-session","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","parameters":{"rollout":"100","stickiness":"sessionId","groupId":"stick-session"}}]},
 {"name":"stick-user","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","parameters":{"rollout":"100","stickiness":"userId","groupId":"stick-user"}}]},
 {"name":"grad-session","type":"release","enabled":true,"strategies":[{"name":"gradualRolloutSessionId","parameters":{"percentage":"100","groupId":"grad-session"}}]},
 {"name":"parent-off","type":"release","enabled":false,"strategies":[{"name":"default"}]},
 {"name":"parent-on","type":"release","enabled":true,"strategies":[{"name":"default"}]},
 {"name":"child-of-off","type":"release","enabled":true,"strategies":[{"name":"default"}],"dependencies":[{"feature":"parent-off"}]},
 {"name":"child-of-on","type":"release","enabled":true,"strategies":[{"name":"default"}],"dependencies":[{"feature":"parent-on"}]},
 {"name":"child-of-user","type":"release","enabled":true,"strategies":[{"name":"default"}],"dependencies":[{"feature":"user-only"}]},
 {"name":"optin-half","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}],"parameters":{"rollout":"50","stickiness":"default","groupId":"optin-half"}}]},
 {"name":"segment-optin","type":"release","enabled":true,"strategies":[{"name":"default","segments":[1]}]},
 {"name":"inverted-optin","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"],"inverted":true}]}]},
 {"name":"ciphera-only","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"orgId","operator":"IN","values":["org-ciphera"]}]}]},
 {"name":"everyone-flag","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","parameters":{"rollout":"100","stickiness":"default","groupId":"everyone-flag"}}]},
 {"name":"off-flag","type":"release","enabled":false,"strategies":[{"name":"default","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}]}]},
 {"name":"fresh-segment-beta","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","segments":[1],"parameters":{"rollout":"100","stickiness":"default","groupId":"fresh-segment-beta"}}]},
 {"name":"half-optin-unlisted","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}],"parameters":{"rollout":"30","stickiness":"default","groupId":"half-optin-unlisted"}}]},
 {"name":"user-only","type":"release","enabled":true,"strategies":[{"name":"flexibleRollout","parameters":{"rollout":"100","stickiness":"userId","groupId":"user-only"}}]},
 {"name":"customer-email-disabled","type":"kill-switch","enabled":false,"strategies":[{"name":"default","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}]}]},
 {"name":"missing-segment","type":"release","enabled":true,"strategies":[{"name":"default","segments":[99]}]},
 {"name":"inverted-unlisted","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"],"inverted":true}]}]},
 {"name":"optin-child-of-off","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}]}],"dependencies":[{"feature":"parent-off"}]}
],
"segments":[{"id":1,"constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}]}]}`

// The list the view is read for in these tests (never the embedded file), and six teams: org-ciphera (named by a rule),
// three that switched beta features on, two that did not.
var testList = []Beta{
	{Flag: "stick-session", Name: "Session"}, {Flag: "stick-user", Name: "User"}, {Flag: "grad-session", Name: "Gradual"},
	{Flag: "child-of-off", Name: "Child of off"}, {Flag: "child-of-on", Name: "Child of on"},
	{Flag: "child-of-user", Name: "Child of user"}, {Flag: "optin-half", Name: "Half"},
	{Flag: "segment-optin", Name: "Segment"}, {Flag: "inverted-optin", Name: "Inverted"},
	{Flag: "ciphera-only", Name: "Ciphera"}, {Flag: "everyone-flag", Name: "Everyone"}, {Flag: "off-flag", Name: "Off"},
	{Flag: "missing-flag", Name: "Missing"},
}

func testTeams() *Teams {
	return &Teams{List: []Team{{ID: "org-ciphera"}, {ID: "org-opted-1", BetaFeatures: true}, {ID: "org-opted-2", BetaFeatures: true},
		{ID: "org-opted-3", BetaFeatures: true}, {ID: "org-plain-1"}, {ID: "org-plain-2"}}}
}

var testNow = time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)

func startView(t *testing.T, url string) AdminView {
	t.Helper()
	v, err := NewAdminView(Config{URL: url, Token: testToken, InstanceID: "test"})
	if err != nil {
		t.Fatalf("NewAdminView: %v", err)
	}
	t.Cleanup(func() { _ = v.Close() })
	if _, ok := v.(*unleashView); !ok {
		t.Fatalf("NewAdminView returned %T, want *unleashView", v)
	}
	return v
}

func waitViewReady(t *testing.T, v AdminView) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !v.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("the admin view never loaded its rules")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func intOf(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func floatOf(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// TestAdminViewRules_ReduceWhatTheSDKHolds: Rules() is the view client's copy of the rules, flag by flag, sorted, with
// each strategy's constraint fields (its segments' read from the same fetch), share, stickiness and parents; and
// nothing before the rules load.
//
// MUST FAIL ON: a segment's fields not read (an opt-in written as a segment invisible); a missing segment not marked; a
// share or a stickiness lost; a parent flag dropped; the rules handed out before they loaded.
func TestAdminViewRules_ReduceWhatTheSDKHolds(t *testing.T) {
	gate, release := holdUntil(t)
	srv, _ := newFakeUnleash(t, betaRules, gate)
	v := startView(t, srv.URL+"/api")
	if got := v.Rules(); got == nil || len(got) != 0 {
		t.Fatalf("Rules() before the rules loaded = %#v; want an empty list", got)
	}
	release()
	waitViewReady(t, v)

	got := map[string]FlagRule{}
	var names []string
	for _, r := range v.Rules() {
		got[r.Name] = r
		names = append(names, r.Name)
	}
	if !sort.StringsAreSorted(names) || len(names) != 21 {
		t.Fatalf("flags %v; want all 21, sorted", names)
	}
	missing := strat("default", 100, "")
	missing.MissingSegment = true
	for name, want := range map[string]FlagRule{
		"segment-optin":       *flagRule("segment-optin", true, nil, strat("default", 100, "", BetaFeaturesField)),
		"fresh-segment-beta":  *flagRule("fresh-segment-beta", true, nil, strat("flexibleRollout", 100, "default", BetaFeaturesField)),
		"optin-half":          *flagRule("optin-half", true, nil, strat("flexibleRollout", 50, "default", BetaFeaturesField)),
		"stick-session":       *flagRule("stick-session", true, nil, strat("flexibleRollout", 100, "sessionId")),
		"grad-session":        *flagRule("grad-session", true, nil, strat("gradualRolloutSessionId", 100, "")),
		"child-of-off":        *flagRule("child-of-off", true, []DependencyRule{{Flag: "parent-off"}}, strat("default", 100, "")),
		"missing-segment":     *flagRule("missing-segment", true, nil, missing),
		"off-flag":            *flagRule("off-flag", false, nil, strat("default", 100, "", BetaFeaturesField)),
		"half-optin-unlisted": *flagRule("half-optin-unlisted", true, nil, strat("flexibleRollout", 30, "default", BetaFeaturesField)),
	} {
		if !reflect.DeepEqual(got[name], want) {
			t.Errorf("%s = %+v\nwant %+v", name, got[name], want)
		}
	}
}

type wantBeta struct {
	state   BetaState
	teamsOn any
	share   any
	optIn   bool
}

// TestReadSwitches_TheStateIsTheSDKsAnswer: every listed beta reads the state the SDK gives it, through the view, for
// the reviewer's cases and their contrasts; the unlisted flags are the ones the SDK opens to the opted-in probe and not
// the plain one, plus the partial flags whose rules read the beta-features field.
//
// MUST FAIL ON: a flag whose parent is off read as everyone; a full rollout drawn by the session or the user, or a
// gradual rollout by session, read as everyone or off instead of partial; a count of teams for a share below 100 %; an
// opt-in written as a segment read without its opt-in, or missing from the unlisted flags; an inverted opt-in read as a
// beta or listed as unlisted; an opt-in under a parent that is off listed as unlisted; a beta for one named team read
// as off; a kill switch, a team-only flag or a user-drawn flag listed as unlisted; the list's order not kept.
func TestReadSwitches_TheStateIsTheSDKsAnswer(t *testing.T) {
	srv, _ := newFakeUnleash(t, betaRules, nil)
	v := startView(t, srv.URL+"/api")
	waitViewReady(t, v)

	got := ReadSwitches(v, testList, testTeams(), testNow)
	if !got.RulesLoaded {
		t.Fatal("rules_loaded is false once the view loaded")
	}
	want := map[string]wantBeta{
		"stick-session":  {BetaPartial, nil, nil, false},
		"stick-user":     {BetaPartial, nil, nil, false},
		"grad-session":   {BetaPartial, nil, nil, false},
		"child-of-off":   {BetaOff, 0, nil, false},
		"child-of-on":    {BetaEveryone, 6, nil, false},
		"child-of-user":  {BetaPartial, nil, nil, false},
		"optin-half":     {BetaPartial, nil, 50.0, false},
		"segment-optin":  {BetaOnly, 3, nil, true},
		"inverted-optin": {BetaEveryone, 3, nil, false},
		"ciphera-only":   {BetaOnly, 1, nil, false},
		"everyone-flag":  {BetaEveryone, 6, nil, false},
		"off-flag":       {BetaOff, 0, nil, false},
		"missing-flag":   {BetaMissing, 0, nil, false},
	}
	if len(got.Betas) != len(testList) {
		t.Fatalf("%d betas; want the list's %d", len(got.Betas), len(testList))
	}
	for i, b := range got.Betas {
		if b.Flag != testList[i].Flag || b.Name != testList[i].Name {
			t.Errorf("row %d is %s %q; want %s %q in the list's order", i, b.Flag, b.Name, testList[i].Flag, testList[i].Name)
		}
		w := want[b.Flag]
		if b.State != w.state || intOf(b.TeamsOn) != w.teamsOn || floatOf(b.RolloutPercent) != w.share || b.OptIn != w.optIn {
			t.Errorf("%s = state %q, teams_on %v, share %v, opt_in %t; want %q, %v, %v, %t",
				b.Flag, b.State, intOf(b.TeamsOn), floatOf(b.RolloutPercent), b.OptIn, w.state, w.teamsOn, w.share, w.optIn)
		}
	}
	type row struct {
		Flag    string
		State   BetaState
		TeamsOn any
		Share   any
	}
	var unlisted []row
	for _, u := range got.Unlisted {
		unlisted = append(unlisted, row{u.Flag, u.State, intOf(u.TeamsOn), floatOf(u.RolloutPercent)})
	}
	wantUnlisted := []row{{"fresh-segment-beta", BetaOnly, 3, nil}, {"half-optin-unlisted", BetaPartial, nil, 30.0}}
	if !reflect.DeepEqual(unlisted, wantUnlisted) {
		t.Errorf("unlisted = %+v\nwant %+v", unlisted, wantUnlisted)
	}
	c := got.Counts
	if c.Betas != len(testList) || intOf(c.Teams) != 6 || intOf(c.TeamsWithBetaFeatures) != 3 || intOf(c.Unlisted) != 2 {
		t.Errorf("counts %+v; want %d betas, 6 teams, 3 with beta features, 2 unlisted", c, len(testList))
	}
	for _, s := range got.Switches {
		if s.State != SwitchReleased {
			t.Errorf("%s reads %q; every kill switch in these rules is released", s.Flag, s.State)
		}
	}
}

// TestReadSwitches_WithoutTheTeams: when Postgres did not answer, a flag on for the plain probe is still everyone and
// one on for the opted-in probe still a beta, but a flag that neither probe has can be off or on for named teams only,
// which only the teams could tell: it is unknown, never off. A switched-off flag is off without asking anyone.
//
// MUST FAIL ON: a beta for one named team read as off without the teams; a count given without the teams.
func TestReadSwitches_WithoutTheTeams(t *testing.T) {
	srv, _ := newFakeUnleash(t, betaRules, nil)
	v := startView(t, srv.URL+"/api")
	waitViewReady(t, v)

	got := ReadSwitches(v, testList, nil, testNow)
	want := map[string]BetaState{
		"ciphera-only": BetaUnknown, "child-of-off": BetaUnknown, "segment-optin": BetaOnly, "everyone-flag": BetaEveryone,
		"off-flag": BetaOff, "missing-flag": BetaMissing, "optin-half": BetaPartial,
	}
	for _, b := range got.Betas {
		if s, ok := want[b.Flag]; ok && b.State != s {
			t.Errorf("%s reads %q without the teams; want %q", b.Flag, b.State, s)
		}
		if b.TeamsOn != nil {
			t.Errorf("%s counts %d teams that could not be read", b.Flag, *b.TeamsOn)
		}
	}
	if got.Counts.Teams != nil || got.Counts.TeamsWithBetaFeatures != nil {
		t.Errorf("counts %+v; want the team counts null", got.Counts)
	}
}

// posted is one POST the fake Unleash received.
type posted struct {
	Path       string
	InstanceID string
	Toggles    []string
}

// recordingUnleash is fakeUnleash serving rules and keeping every POST it receives (registrations and usage reports).
func recordingUnleash(t *testing.T, serve string) (*httptest.Server, func() []posted) {
	t.Helper()
	var mu sync.Mutex
	var posts []posted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/client/features"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(serve))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/client/"):
			body, _ := io.ReadAll(r.Body)
			var p struct {
				InstanceID string `json:"instanceId"`
				Bucket     struct {
					Toggles map[string]json.RawMessage `json:"toggles"`
				} `json:"bucket"`
			}
			_ = json.Unmarshal(body, &p)
			rec := posted{Path: r.URL.Path, InstanceID: p.InstanceID}
			for name := range p.Bucket.Toggles {
				rec.Toggles = append(rec.Toggles, name)
			}
			sort.Strings(rec.Toggles)
			mu.Lock()
			posts = append(posts, rec)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []posted {
		mu.Lock()
		defer mu.Unlock()
		return append([]posted(nil), posts...)
	}
}

// TestAdminView_CountsNoUseInUnleash: everything the operator's page reads goes through a client that reports nothing
// to Unleash, so no flag looks used because a page is open (lastSeenAt is what is read before a flag no code reads any
// more is archived). The counting client is the control: it registers, and the one evaluation made through it is the
// only one Unleash hears about, flushed when it closes.
//
// MUST FAIL ON: the view's client created with metrics on (it registers as "<pod>-admin-view" and reports every flag
// the page read); any evaluation of the page made through the counting client (its report then names the page's flags).
func TestAdminView_CountsNoUseInUnleash(t *testing.T) {
	srv, posts := recordingUnleash(t, betaRules)
	counting, err := New(Config{URL: srv.URL + "/api", Token: testToken, InstanceID: "pod-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	view, err := NewAdminView(Config{URL: srv.URL + "/api", Token: testToken, InstanceID: "pod-1"})
	if err != nil {
		t.Fatalf("NewAdminView: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !counting.WaitReady(ctx) {
		t.Fatal("the counting client never loaded its rules")
	}
	waitViewReady(t, view)

	for i := 0; i < 3; i++ {
		ReadSwitches(view, testList, testTeams(), testNow)
	}
	// * The control: one evaluation through the counting client, which Unleash must hear about.
	counting.Enabled("parent-on", Subject{OrganizationID: "org-control"})
	_ = view.Close()
	_ = counting.Close()

	registered := false
	var reported []string
	for _, p := range posts() {
		if p.InstanceID == "pod-1"+AdminViewInstanceSuffix {
			t.Errorf("the admin view's client sent %s: it must never register or report use", p.Path)
		}
		if p.InstanceID == "pod-1" && strings.HasSuffix(p.Path, "/register") {
			registered = true
		}
		if p.InstanceID == "pod-1" && strings.HasSuffix(p.Path, "/metrics") {
			reported = append(reported, p.Toggles...)
		}
	}
	if !registered {
		t.Error("the counting client never registered: the fake server does not see what clients send, so this test proves nothing")
	}
	if !reflect.DeepEqual(reported, []string{"parent-on"}) {
		t.Errorf("Unleash heard of use of %v; want only the control's parent-on (the page's reads count as no use)", reported)
	}
}

// With no Unleash (local development) the view is ready, every flag is missing, and each kill switch answers its own
// fail mode, as the code does then.
func TestOffView_IsTheCodeWithoutUnleash(t *testing.T) {
	v, err := NewAdminView(Config{})
	if err != nil {
		t.Fatalf("NewAdminView(empty): %v", err)
	}
	if _, ok := v.(offView); !ok {
		t.Fatalf("NewAdminView(empty) returned %T, want offView", v)
	}
	got := ReadSwitches(v, testList, testTeams(), testNow)
	for _, b := range got.Betas {
		if b.State != BetaMissing || intOf(b.TeamsOn) != 0 {
			t.Errorf("%s = %q with %v teams; want missing with 0", b.Flag, b.State, intOf(b.TeamsOn))
		}
	}
	for _, s := range got.Switches {
		want := SwitchReleased
		if s.FailsClosed {
			want = SwitchEngaged
		}
		if s.State != want {
			t.Errorf("%s reads %q; want its fail mode %q", s.Flag, s.State, want)
		}
	}
	if _, err := NewAdminView(Config{URL: "http://unleash.internal.invalid:4242/api"}); err == nil {
		t.Error("NewAdminView with a URL and no token succeeded")
	}
}
