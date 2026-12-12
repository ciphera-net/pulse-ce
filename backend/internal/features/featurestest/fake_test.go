package featurestest

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/features"
)

// The Fake answers as the Unleash-backed Flags does, so a test that flips it tests what production
// does. The same table runs against both in internal/features' own tests.

func TestFakeDisabledFollowsTheFailModeUntilReady(t *testing.T) {
	f := New()
	f.Set(features.MCPDisabled, true)
	f.SetReady(false)
	if f.Ready() {
		t.Fatal("Ready after SetReady(false)")
	}
	// * Not loaded: every flag reads off, a switch answers its fail mode, an engaged one included.
	if f.Enabled(features.MCPDisabled, features.Subject{}) {
		t.Error("a flag is on before the rules load")
	}
	if !f.Disabled(features.CustomerEmailDisabled, features.FailClosed) {
		t.Error("a fail-closed switch is not engaged before the rules load")
	}
	if f.Disabled(features.MCPDisabled, features.FailOpen) {
		t.Error("a fail-open switch is engaged before the rules load, though it is set")
	}
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if f.WaitReady(short) {
		t.Error("WaitReady is true before the rules load")
	}

	// * A waiter is released the moment the rules load.
	got := make(chan bool, 1)
	go func() { got <- f.WaitReady(context.Background()) }()
	time.Sleep(10 * time.Millisecond)
	f.SetReady(true)
	select {
	case ok := <-got:
		if !ok {
			t.Error("WaitReady is false after the rules loaded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitReady did not return when the rules loaded")
	}

	// * Loaded: the flag speaks, whatever the fail mode.
	for _, failClosed := range []bool{features.FailOpen, features.FailClosed} {
		if !f.Disabled(features.MCPDisabled, failClosed) {
			t.Errorf("a set kill switch is not engaged (failClosed=%v)", failClosed)
		}
		if f.Disabled(features.CustomerEmailDisabled, failClosed) {
			t.Errorf("an unset kill switch is engaged (failClosed=%v)", failClosed)
		}
	}
}

func TestFakeTargetsOrganisationsAndLeavesKillSwitchesOutOfTheList(t *testing.T) {
	f := New()
	f.SetFor(features.GA4Import, "org-1")
	f.Set(features.MCPDisabled, true)
	f.Set("everyone", true)

	if !f.Enabled(features.GA4Import, features.Subject{UserID: "u", OrganizationID: "org-1"}) {
		t.Error("the enrolled organisation does not have the beta")
	}
	if f.Enabled(features.GA4Import, features.Subject{UserID: "u", OrganizationID: "org-2"}) {
		t.Error("another organisation has the beta")
	}
	if f.Enabled(features.GA4Import, features.Subject{UserID: "u"}) {
		t.Error("no organisation has the beta")
	}
	// * A kill switch is for no subject: an organisation list on it never engages it.
	f.SetFor(features.DataImportDisabled, "org-1")
	if f.Disabled(features.DataImportDisabled, features.FailOpen) {
		t.Error("an organisation-scoped kill switch is engaged for nobody")
	}
	if got, want := f.EnabledFor(features.Subject{OrganizationID: "org-1"}), []string{"everyone", features.GA4Import}; !reflect.DeepEqual(got, want) {
		t.Errorf("EnabledFor = %v, want %v", got, want)
	}
	if got := f.EnabledFor(features.Subject{}); !reflect.DeepEqual(got, []string{"everyone"}) {
		t.Errorf("EnabledFor(nobody) = %v", got)
	}

	// * Seen records the subject of each Enabled call, which is what a route test asserts on.
	f2 := New()
	s := features.Subject{UserID: "user-1", OrganizationID: "org-1"}
	f2.Enabled("x", s)
	if seen := f2.Seen(); len(seen) != 1 || seen[0] != s {
		t.Errorf("Seen = %+v, want [%+v]", seen, s)
	}
}

// The opt-in strategy (betaFeatures IN [true]) reads the set when the flag is evaluated, as the
// Unleash-backed Flags does: a team that switches beta features on has the beta from its next
// evaluation, and nobody else does.
func TestFakeOptInReadsTheSetWhenEvaluated(t *testing.T) {
	f := New()
	o := &features.OptIns{}
	f.SetOptIn(features.GA4Import, o)
	team := features.Subject{UserID: "u", OrganizationID: "org-1"}
	if f.Enabled(features.GA4Import, team) {
		t.Error("the beta is on before the team opted in")
	}
	o.Set("org-1", true)
	if !f.Enabled(features.GA4Import, team) {
		t.Error("the beta is off after the team opted in")
	}
	if got := f.EnabledFor(team); !reflect.DeepEqual(got, []string{features.GA4Import}) {
		t.Errorf("EnabledFor(opted-in team) = %v", got)
	}
	if f.Enabled(features.GA4Import, features.Subject{UserID: "u", OrganizationID: "org-2"}) {
		t.Error("the beta reached a team that did not opt in")
	}
	if f.Enabled(features.GA4Import, features.Subject{UserID: "u"}) {
		t.Error("the beta reached somebody with no team")
	}
	f.SetOptIn(features.GA4Import, nil)
	if f.Enabled(features.GA4Import, team) {
		t.Error("the beta is still on after its opt-in strategy was taken away")
	}
}

// Rules answers from the tables as the Unleash-backed AdminView answers from Unleash: nothing before the rules load,
// then a strategy per table that names the flag (or the rule SetRule gave it), sorted by name, so the operator's view
// of the betas reads the Fake as it reads production.
func TestFakeRulesFollowTheTables(t *testing.T) {
	o := &features.OptIns{}
	f := New()
	f.Set("for-everyone", true)
	f.Set("switched-off", false)
	f.SetFor("one-team", "org-1")
	f.SetFor("both", "org-1")
	f.SetOptIn("both", o)
	rolling := features.FlagRule{Name: "rolling", Enabled: true, DependsOn: []features.DependencyRule{},
		Strategies: []features.StrategyRule{{Name: "flexibleRollout", Fields: []string{}, Percent: 40, Stickiness: "default"}}}
	f.SetRule(rolling)

	f.SetReady(false)
	if got := f.Rules(); got == nil || len(got) != 0 {
		t.Fatalf("Rules before the rules loaded = %#v; want an empty list", got)
	}
	f.SetReady(true)

	none := []features.DependencyRule{}
	unconstrained := features.StrategyRule{Name: "default", Fields: []string{}, Percent: 100}
	onOrg := features.StrategyRule{Name: "default", Fields: []string{features.OrgIDField}, Percent: 100}
	onOptIn := features.StrategyRule{Name: "default", Fields: []string{features.BetaFeaturesField}, Percent: 100}
	want := []features.FlagRule{
		{Name: "both", Enabled: true, Strategies: []features.StrategyRule{onOrg, onOptIn}, DependsOn: none},
		{Name: "for-everyone", Enabled: true, Strategies: []features.StrategyRule{unconstrained}, DependsOn: none},
		{Name: "one-team", Enabled: true, Strategies: []features.StrategyRule{onOrg}, DependsOn: none},
		rolling,
		{Name: "switched-off", Enabled: false, Strategies: []features.StrategyRule{}, DependsOn: none},
	}
	if got := f.Rules(); !reflect.DeepEqual(got, want) {
		t.Errorf("Rules = %+v\nwant  %+v", got, want)
	}
	f.SetOptIn("both", nil)
	if got := f.Rules()[0]; !reflect.DeepEqual(got.Strategies, []features.StrategyRule{onOrg}) {
		t.Errorf("both after its opt-in strategy was taken away = %+v", got)
	}
}

// Evaluate is the view's path: it takes each team's beta-features switch from the caller (never the opt-in set the
// tables were given), answers off before the rules load, and is recorded apart from the counting path, so a test can
// prove the operator's view never counted.
func TestFakeEvaluateIsTheViewsPath(t *testing.T) {
	f := New()
	f.SetFor("team", "org-1")
	f.SetOptIn("optin", &features.OptIns{}) // an empty set: the switch the caller passes decides
	f.Set("all", true)
	for _, c := range []struct {
		flag, org string
		beta      bool
		want      bool
	}{
		{"team", "org-1", false, true}, {"team", "org-2", true, false}, {"team", "", false, false},
		{"optin", "org-2", true, true}, {"optin", "org-2", false, false}, {"optin", "", true, false},
		{"all", "", false, true}, {"nothing", "org-1", true, false},
	} {
		if got := f.Evaluate(c.flag, c.org, c.beta); got != c.want {
			t.Errorf("Evaluate(%s, %q, %t) = %t; want %t", c.flag, c.org, c.beta, got, c.want)
		}
	}
	if len(f.Seen()) != 0 {
		t.Errorf("the view's path was recorded as counting: %+v", f.Seen())
	}
	if got := f.Evaluated(); len(got) != 8 || got[0] != (Evaluation{Flag: "team", OrgID: "org-1"}) {
		t.Errorf("Evaluated = %+v; want the 8 calls in order", got)
	}
	f.SetReady(false)
	if f.Evaluate("all", "", false) {
		t.Error("a flag is on through the view before the rules load")
	}
}
