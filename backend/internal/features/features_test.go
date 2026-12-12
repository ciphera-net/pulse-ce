package features

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "default:production.test-token"

// rules is what a real Unleash serves on /api/client/features, trimmed to what the SDK reads:
// one flag per kind of targeting a beta uses.
const rules = `{"version":2,"features":[
 {"name":"beta-org","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"orgId","operator":"IN","values":["org-1"]}]}]},
 {"name":"beta-user","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"userId","operator":"IN","values":["user-9"]}]}]},
 {"name":"beta-optin","type":"release","enabled":true,"strategies":[{"name":"default","constraints":[{"contextName":"betaFeatures","operator":"IN","values":["true"]}]}]},
 {"name":"everyone","type":"release","enabled":true,"strategies":[{"name":"default"}]},
 {"name":"switched-off","type":"release","enabled":false,"strategies":[{"name":"default"}]}
]}`

// killRules is the rules of an Unleash with two kill switches in it: one engaged, one not. The
// names are the real ones, so the gauge test reads real series.
const killRules = `{"version":2,"features":[
 {"name":"mcp-disabled","type":"kill-switch","enabled":true,"strategies":[{"name":"default"}]},
 {"name":"customer-email-disabled","type":"kill-switch","enabled":false,"strategies":[{"name":"default"}]},
 {"name":"everyone","type":"release","enabled":true,"strategies":[{"name":"default"}]}
]}`

// fakeUnleash serves the client API and refuses any request without the token, as the real
// server does.
func fakeUnleash(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	return newFakeUnleash(t, rules, nil)
}

// newFakeUnleash is fakeUnleash serving the given rules. A non-nil hold keeps the first rules
// request waiting until it is closed: a server that has not answered yet.
func newFakeUnleash(t *testing.T, serve string, hold <-chan struct{}) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var unauthorised atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != testToken {
			unauthorised.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/client/features"):
			if hold != nil {
				select {
				case <-hold:
				case <-r.Context().Done():
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(serve))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/client/"):
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &unauthorised
}

// holdUntil returns a channel the test closes to let the held server answer, and a release that is
// safe to call twice. It is also run at cleanup, before the server closes: a request still waiting
// would otherwise keep Close waiting.
func holdUntil(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return gate, release
}

func start(t *testing.T, url string) Flags {
	t.Helper()
	f, err := New(Config{URL: url, Token: testToken, InstanceID: "test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, ok := f.(*unleashFlags); !ok {
		t.Fatalf("New returned %T, want *unleashFlags", f)
	}
	return f
}

// startReady waits through Flags.WaitReady, not the SDK's own Ready() channel: that channel hands its
// single value to whoever receives first, and a test that took it would leave the listener, and with
// it Flags.Ready, waiting for a signal that never comes.
func startReady(t *testing.T, url string) Flags {
	t.Helper()
	f := start(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !f.WaitReady(ctx) {
		t.Fatal("the client never loaded its rules")
	}
	return f
}

func TestEnabledForTargetsOrganisationAndUser(t *testing.T) {
	srv, unauthorised := fakeUnleash(t)
	f := startReady(t, srv.URL+"/api")

	for _, tc := range []struct {
		name string
		s    Subject
		want []string
	}{
		{"the enrolled organisation", Subject{UserID: "user-1", OrganizationID: "org-1"}, []string{"beta-org", "everyone"}},
		{"the enrolled person, another organisation", Subject{UserID: "user-9", OrganizationID: "org-2"}, []string{"beta-user", "everyone"}},
		{"nobody enrolled", Subject{UserID: "user-1", OrganizationID: "org-2"}, []string{"everyone"}},
		// A constraint on an empty field never matches: no organisation means no organisation beta.
		{"no organisation at all", Subject{UserID: "user-1"}, []string{"everyone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.EnabledFor(tc.s); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("EnabledFor(%+v) = %v, want %v", tc.s, got, tc.want)
			}
		})
	}

	if !f.Enabled("beta-org", Subject{OrganizationID: "org-1"}) {
		t.Error("beta-org is off for org-1, want on")
	}
	if f.Enabled("beta-org", Subject{OrganizationID: "org-2"}) {
		t.Error("beta-org is on for org-2, want off")
	}
	if f.Enabled("switched-off", Subject{OrganizationID: "org-1"}) {
		t.Error("a flag disabled in the environment is on")
	}
	if f.Enabled("no-such-flag", Subject{OrganizationID: "org-1"}) {
		t.Error("an unknown flag is on, want the off fallback")
	}
	if n := unauthorised.Load(); n != 0 {
		t.Errorf("%d requests reached the fake server without the token", n)
	}
}

// The opt-in (Settings → Team → Beta): a beta whose strategy constrains betaFeatures reaches a team
// exactly while that team is in OptIns, and nobody else. Switching it off closes the beta again.
func TestBetaFeaturesOpensABetaToOptedInTeamsOnly(t *testing.T) {
	srv, _ := fakeUnleash(t)
	o := &OptIns{}
	f, err := New(Config{URL: srv.URL + "/api", Token: testToken, InstanceID: "test", OptIns: o})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !f.WaitReady(ctx) {
		t.Fatal("the client never loaded its rules")
	}

	team := Subject{UserID: "user-1", OrganizationID: "org-3"}
	if f.Enabled("beta-optin", team) {
		t.Fatal("beta-optin is on for a team that has not opted in")
	}
	o.Set("org-3", true)
	if !f.Enabled("beta-optin", team) {
		t.Error("beta-optin is off for a team that opted in")
	}
	if got, want := f.EnabledFor(team), []string{"beta-optin", "everyone"}; !reflect.DeepEqual(got, want) {
		t.Errorf("EnabledFor(opted-in team) = %v, want %v", got, want)
	}
	if f.Enabled("beta-optin", Subject{UserID: "user-1", OrganizationID: "org-4"}) {
		t.Error("beta-optin is on for another team")
	}
	if f.Enabled("beta-optin", Subject{UserID: "user-1"}) {
		t.Error("beta-optin is on with no team at all")
	}
	// The other betas are untouched by the opt-in: org-3 is still not org-1.
	if f.Enabled("beta-org", team) {
		t.Error("opting in opened an organisation-targeted beta")
	}
	o.Set("org-3", false)
	if f.Enabled("beta-optin", team) {
		t.Error("beta-optin stayed on after the team switched beta features off")
	}
}

// 🔴 The property the whole design rests on: an unreachable Unleash closes every beta and
// breaks nothing. New must not fail or block, and every answer must be off.
func TestUnreachableServerMeansEverythingOff(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL + "/api"
	srv.Close() // nothing listens there now

	start := time.Now()
	f, err := New(Config{URL: url, Token: testToken, InstanceID: "test"})
	if err != nil {
		t.Fatalf("New with an unreachable server: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("New blocked for %s; it must never wait for the server", d)
	}
	if f.Enabled("everyone", Subject{UserID: "user-1", OrganizationID: "org-1"}) {
		t.Error("a flag is on with no rules loaded")
	}
	if got := f.EnabledFor(Subject{UserID: "user-1", OrganizationID: "org-1"}); got == nil || len(got) != 0 {
		t.Errorf("EnabledFor = %#v, want an empty non-nil slice", got)
	}
	// * And the rules never load, so a kill switch never leaves its fail mode.
	if f.Ready() {
		t.Error("Ready with no server to load rules from")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if f.WaitReady(ctx) {
		t.Error("WaitReady reported ready with no server to load rules from")
	}
	if !f.Disabled("mcp-disabled", FailClosed) {
		t.Error("a fail-closed kill switch is not engaged while the rules have never loaded")
	}
	if f.Disabled("mcp-disabled", FailOpen) {
		t.Error("a fail-open kill switch is engaged while the rules have never loaded")
	}
}

func TestNewWithoutURLIsOff(t *testing.T) {
	f, err := New(Config{})
	if err != nil {
		t.Fatalf("New(empty): %v", err)
	}
	if _, ok := f.(off); !ok {
		t.Fatalf("New(empty) returned %T, want off", f)
	}
	if got := f.EnabledFor(Subject{OrganizationID: "org-1"}); got == nil || len(got) != 0 {
		t.Errorf("Off().EnabledFor = %#v, want an empty non-nil slice", got)
	}
}

func TestNewRefusesHalfAPair(t *testing.T) {
	if _, err := New(Config{URL: "http://unleash.internal.invalid:4242/api"}); err == nil {
		t.Fatal("New with a URL and no token succeeded")
	}
}

// Off has no rules to wait for: it is ready from the start, and each kill switch answers its own
// fail mode. A development process without Unleash therefore serves every surface (fail open) and
// sends nothing (fail closed): with the jobs' environment switches gone, Unleash is the only place
// a sending job can be switched on.
func TestOffIsReadyAndAnswersEachFailMode(t *testing.T) {
	f := Off()
	if !f.Ready() {
		t.Error("Off is not ready")
	}
	// * A context that has already ended: ready wins, as it does for any Flags that has loaded.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !f.WaitReady(ctx) {
		t.Error("Off.WaitReady is false")
	}
	for _, k := range KillSwitches() {
		if got := f.Disabled(k.Flag, k.FailClosed); got != k.FailClosed {
			t.Errorf("Off: %s engaged=%v, want its fail mode %v", k.Flag, got, k.FailClosed)
		}
		if f.Disabled(k.Flag, FailOpen) {
			t.Errorf("Off engaged %s when asked fail-open", k.Flag)
		}
	}
}

// 🔴 The primitive the kill switches rest on. Before the first rules load every flag reads off, so an
// engaged kill switch would read "not engaged" for the first seconds of every pod start; Disabled
// answers the mode the caller chose instead, and only once the rules are in does the flag speak.
func TestDisabledAnswersTheFailModeUntilTheRulesLoad(t *testing.T) {
	gate, release := holdUntil(t)
	srv, _ := newFakeUnleash(t, killRules, gate)
	f := start(t, srv.URL+"/api")

	if f.Ready() {
		t.Fatal("Ready before the server answered")
	}
	short, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelShort()
	if f.WaitReady(short) {
		t.Fatal("WaitReady returned true before the server answered")
	}
	// * Not loaded: the mode, whatever the flag will turn out to be.
	for _, flag := range []string{"mcp-disabled", "customer-email-disabled", "not-a-flag"} {
		if !f.Disabled(flag, FailClosed) {
			t.Errorf("%s fails closed and the rules have not loaded, but it is not engaged", flag)
		}
		if f.Disabled(flag, FailOpen) {
			t.Errorf("%s fails open and the rules have not loaded, but it is engaged", flag)
		}
	}

	release()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !f.WaitReady(ctx) {
		t.Fatal("the client never loaded its rules")
	}
	if !f.Ready() {
		t.Fatal("WaitReady is true and Ready is not")
	}
	// * Loaded: the flag decides, and the fail mode no longer matters.
	for _, failClosed := range []bool{FailOpen, FailClosed} {
		if !f.Disabled("mcp-disabled", failClosed) {
			t.Errorf("mcp-disabled is on in Unleash and not engaged (failClosed=%v)", failClosed)
		}
		if f.Disabled("customer-email-disabled", failClosed) {
			t.Errorf("customer-email-disabled is off in Unleash and engaged (failClosed=%v)", failClosed)
		}
		// * A flag Unleash does not have is not engaged: a fail-closed switch that was never created
		// * must not stop its job for good.
		if f.Disabled("not-a-flag", failClosed) {
			t.Errorf("an unknown flag is engaged (failClosed=%v)", failClosed)
		}
	}
}

// A kill switch is a flag for the whole process, never a team: an organisation constraint on it
// does not match, and Disabled asks for no subject.
func TestDisabledEvaluatesForNoSubject(t *testing.T) {
	srv, _ := fakeUnleash(t)
	f := startReady(t, srv.URL+"/api")
	if f.Disabled("beta-org", FailClosed) {
		t.Error("an organisation-targeted flag is engaged for no organisation")
	}
	if !f.Disabled("everyone", FailOpen) {
		t.Error("a flag on for everybody is not engaged")
	}
}

// Kill switches are operational state: an engaged one is on in Unleash, and must not be handed to
// browsers as a feature through GET /api/v1/me.
func TestEnabledForLeavesKillSwitchesOut(t *testing.T) {
	srv, _ := newFakeUnleash(t, killRules, nil)
	f := startReady(t, srv.URL+"/api")
	if !f.Enabled("mcp-disabled", Subject{}) {
		t.Fatal("the engaged kill switch is not on in Unleash: the fixture is wrong")
	}
	if got, want := f.EnabledFor(Subject{UserID: "user-1", OrganizationID: "org-1"}), []string{"everyone"}; !reflect.DeepEqual(got, want) {
		t.Errorf("EnabledFor = %v, want %v", got, want)
	}
}
