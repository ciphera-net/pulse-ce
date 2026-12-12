// Package features answers "is this feature on for this person in this team?" from the
// estate's Unleash server (OPS-27; plan an internal note).
//
// 🔑 OFF IS ALWAYS THE SAFE ANSWER FOR A BETA. Every check falls back to false: an unknown flag, a
// server that has not answered yet, a server that is down. A beta therefore closes, never opens,
// when anything fails.
//
// 🔑 A KILL SWITCH IS THE OTHER SHAPE: a flag whose ON state disables something ("x-disabled"), so
// ON is the deviation and the normal state is off. But "off" is also what every flag reads in the
// first seconds of a pod's life, before the rules have loaded, and an engaged kill switch must not
// leak for those seconds. So a kill switch is asked with Disabled, which says what the caller does
// while it does not know yet: fail OPEN (the feature runs: right for a surface that serves
// customers) or fail CLOSED (the feature does not act until the rules load: right for anything that
// sends). Ready and WaitReady say whether the rules have loaded. The switches are named in
// killswitch.go.
//
// Flags are evaluated in-process against a copy of the rules the SDK refreshes every 15 s, so a
// check is a map lookup with no network call, and an Unleash restart costs nothing while the
// copy is warm. Nothing is evaluated in a browser: the dashboard receives the enabled list from
// GET /api/v1/me, and beta routes are closed on the server with api.RequireFeature.
package features

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	unleash "github.com/Unleash/unleash-go-sdk/v6"
	"github.com/Unleash/unleash-go-sdk/v6/api"
	ucontext "github.com/Unleash/unleash-go-sdk/v6/context"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// OrgIDField is the custom context field every organisation constraint uses. It must exist in
// Unleash under exactly this name (Configure → Context fields), or a constraint on it cannot be
// written there.
const OrgIDField = "orgId"

// Subject is who a flag is evaluated for. Either field may be empty: a constraint on an empty
// field does not match, so the flag stays off for that subject.
type Subject struct {
	UserID         string
	OrganizationID string
}

// Flags answers flag questions. Implementations are safe for concurrent use.
type Flags interface {
	// Enabled reports whether flag is on for s; false for an unknown flag, and for every flag until
	// the rules have loaded.
	Enabled(flag string, s Subject) bool
	// EnabledFor returns the sorted names of every feature that is on for s, never nil. Kill
	// switches are operational state, not features, and are never listed.
	EnabledFor(s Subject) []string
	// Ready reports whether the rules have loaded at least once. It never goes back to false.
	Ready() bool
	// WaitReady blocks until Ready or until ctx ends, and reports whether the rules have loaded. A
	// caller that must not act on a guess waits with a deadline of its own and falls back to
	// Disabled's fail mode when the answer is false.
	WaitReady(ctx context.Context) bool
	// Disabled reports whether the kill switch flag is engaged (see the package comment). Until the
	// rules have loaded the answer is failClosed: true for a switch that fails closed, false for one
	// that fails open. From then on it is the flag's own state. A kill switch is global, never per
	// team, so it is evaluated for no subject.
	Disabled(flag string, failClosed bool) bool
	Close() error
}

// Config is what New needs. URL and Token are both empty only in local development and tests:
// config.Load refuses production and staging without them.
type Config struct {
	URL        string // e.g. http://unleash.internal.invalid:4242/api
	Token      string // a backend token, "<project>:<environment>.<secret>"
	InstanceID string // the pod name, so Unleash's Applications view tells replicas apart
	// OptIns, when set, adds BetaFeaturesField to the evaluation of every team in it (optins.go).
	// nil: no team has opted in (tools, tests).
	OptIns *OptIns
}

// appName is how Unleash lists this service under Applications. One name for production and
// staging: the token's environment is what tells them apart.
const appName = "pulse-backend"

// New returns the Unleash-backed Flags, or Off() when cfg.URL is empty. It never waits for the
// server: until the first fetch lands, every flag is off and Ready is false.
func New(cfg Config) (Flags, error) {
	if cfg.URL == "" {
		slog.Warn("features: UNLEASH_URL is not set, every feature flag is OFF and no kill switch can engage (local development only)")
		metrics.FeatureFlagsConfigured.Set(0)
		f := Off()
		bind(f)
		return f, nil
	}
	if cfg.Token == "" {
		return nil, errors.New("features: UNLEASH_URL is set but UNLEASH_API_TOKEN is not")
	}
	ready := newReadiness()
	c, err := unleash.NewClient(
		unleash.WithAppName(appName),
		unleash.WithInstanceId(cfg.InstanceID),
		unleash.WithUrl(cfg.URL),
		unleash.WithCustomHeaders(http.Header{"Authorization": {cfg.Token}}),
		unleash.WithRefreshInterval(15*time.Second),
		unleash.WithMetricsInterval(60*time.Second),
		unleash.WithHttpClient(&http.Client{Timeout: 10 * time.Second}),
		// No backup file. The SDK's default writes the rules to the temp dir and reloads them at
		// boot; a pod's temp dir dies with the pod, so the only case it would help is a container
		// restart inside a living pod during an Unleash outage. Not worth a write path.
		unleash.WithStorage(memoryOnly{}),
		unleash.WithListener(listener{ready: ready}),
	)
	if err != nil {
		return nil, fmt.Errorf("features: start unleash client: %w", err)
	}
	metrics.FeatureFlagsConfigured.Set(1)
	f := &unleashFlags{client: c, ready: ready, optIns: cfg.OptIns}
	bind(f)
	return f, nil
}

// Off returns the Flags of a process with no Unleash (development, tests, tools; production and
// staging refuse to boot without UNLEASH_URL): no beta is open, and every kill switch answers its own
// fail mode. A fail-open switch is clear, so every serving surface runs; a fail-closed one is
// engaged, so nothing sends. Without Unleash there is no other place to switch a sending job on, and
// a laptop that sends a customer's email by default is the failure the fail-closed mode exists for.
// It is always ready, because there are no rules to wait for.
func Off() Flags { return off{} }

type off struct{}

func (off) Enabled(string, Subject) bool            { return false }
func (off) EnabledFor(Subject) []string             { return []string{} }
func (off) Ready() bool                             { return true }
func (off) WaitReady(context.Context) bool          { return true }
func (off) Disabled(_ string, failClosed bool) bool { return failClosed }
func (off) Close() error                            { return nil }

type unleashFlags struct {
	client *unleash.Client
	ready  *readiness
	optIns *OptIns

	closeOnce sync.Once
	closeErr  error
}

var fallbackOff = false

func (u *unleashFlags) Enabled(flag string, s Subject) bool {
	return u.client.IsEnabled(flag, unleash.FeatureOptions{Ctx: subjectContext(s, u.optIns), Fallback: &fallbackOff})
}

func (u *unleashFlags) EnabledFor(s Subject) []string {
	out := []string{}
	for _, f := range u.client.ListFeatures() {
		if IsKillSwitch(f.Name) {
			continue
		}
		if u.Enabled(f.Name, s) {
			out = append(out, f.Name)
		}
	}
	sort.Strings(out)
	return out
}

func (u *unleashFlags) Ready() bool { return u.ready.isSet() }

func (u *unleashFlags) WaitReady(ctx context.Context) bool { return u.ready.wait(ctx) }

func (u *unleashFlags) Disabled(flag string, failClosed bool) bool {
	if !u.Ready() {
		return failClosed
	}
	return u.Enabled(flag, Subject{})
}

// Close stops the client and releases the kill-switch gauge from it. The SDK's own Close panics
// when called twice, so this one runs it once and hands every caller the same answer.
func (u *unleashFlags) Close() error {
	u.closeOnce.Do(func() {
		unbind(u)
		u.closeErr = u.client.Close()
	})
	return u.closeErr
}

// subjectContext is s as Unleash sees it: userId, the team as orgId, and betaFeatures=true when the
// team switched beta features on, so a beta's opt-in strategy (betaFeatures IN [true]) matches it.
func subjectContext(s Subject, optIns *OptIns) ucontext.Context {
	return teamContext(s.UserID, s.OrganizationID, optIns.Has(s.OrganizationID))
}

// teamContext builds the context of one evaluation. GET /api/v1/me (through subjectContext) and the operator's view
// (admin_view.go) both build it here, so the team the view evaluates is the team /me evaluates. No team, no properties:
// a constraint on an empty field does not match.
func teamContext(userID, orgID string, betaFeatures bool) ucontext.Context {
	ctx := ucontext.Context{UserId: userID}
	if orgID != "" {
		ctx.Properties = map[string]string{OrgIDField: orgID}
		if betaFeatures {
			ctx.Properties[BetaFeaturesField] = "true"
		}
	}
	return ctx
}

// readiness is "the rules have loaded at least once", set from the SDK's OnReady and never
// cleared. It is the SDK's own signal and not a poll of ours; but not the SDK's Ready() channel,
// which hands its single value to whoever receives first and so can starve the listener.
type readiness struct {
	loaded atomic.Bool
	once   sync.Once
	done   chan struct{}
}

func newReadiness() *readiness { return &readiness{done: make(chan struct{})} }

func (r *readiness) set() {
	r.loaded.Store(true)
	r.once.Do(func() { close(r.done) })
}

func (r *readiness) isSet() bool { return r.loaded.Load() }

// wait blocks until the rules have loaded or ctx ends. Loaded wins a tie: a caller whose deadline
// passed in the same instant is still told the truth.
func (r *readiness) wait(ctx context.Context) bool {
	if r.isSet() {
		return true
	}
	select {
	case <-r.done:
		return true
	case <-ctx.Done():
		return r.isSet()
	}
}

// memoryOnly is a Storage that keeps nothing (see New).
type memoryOnly struct{}

var errNoBackup = errors.New("no backup kept")

func (memoryOnly) Init(string, string)                 {}
func (memoryOnly) Load() (*api.FeatureResponse, error) { return nil, errNoBackup }
func (memoryOnly) Persist(*api.FeatureResponse) error  { return nil }

// listener turns the SDK's events into logs and metrics. The SDK reports a failed poll as an
// error every 15 s while Unleash is unreachable; the counter is what an alert reads, so the log
// line stays at Warn.
type listener struct{ ready *readiness }

func (listener) OnError(err error) {
	metrics.FeatureFlagsErrorsTotal.WithLabelValues("error").Inc()
	slog.Warn("features: unleash error", "error", err)
}

func (listener) OnWarning(err error) {
	if errors.Is(err, errNoBackup) {
		return
	}
	metrics.FeatureFlagsErrorsTotal.WithLabelValues("warning").Inc()
	slog.Warn("features: unleash warning", "error", err)
}

func (l listener) OnReady() {
	l.ready.set()
	metrics.FeatureFlagsReady.Set(1)
	slog.Info("features: unleash rules loaded")
}

func (listener) OnUpdate()                       {}
func (listener) OnCount(string, bool)            {}
func (listener) OnSent(unleash.MetricsData)      {}
func (listener) OnRegistered(unleash.ClientData) {}
