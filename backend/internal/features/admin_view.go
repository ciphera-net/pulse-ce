package features

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	unleash "github.com/Unleash/unleash-go-sdk/v6"
	"github.com/Unleash/unleash-go-sdk/v6/api"
)

// AdminView reads the Unleash rules for the operator's view (Warden's Switches and betas page, ReadSwitches) WITHOUT
// COUNTING AS USE. It is a second SDK client of the same server, token and app name, created with metrics off (and so
// never registered as an instance either), while the Flags that requests and jobs ask keep counting.
//
// 🔴 Why a second client: every IsEnabled call of a counting client is reported to Unleash as use of that flag, and
// Unleash keeps the flag's lastSeenAt from those reports. lastSeenAt is what is read before a flag that no code reads
// any more is archived. The betas view evaluates every listed and unlisted flag for every team on every refresh of the
// page, so through the counting client every flag would look freshly used for as long as a tab stays open, the removed
// ones included.
//
// The view's copy of the rules is fetched on its own schedule (every 15 s, like the counting client's), so for a moment
// after a change in Unleash the two copies can differ by one refresh.
type AdminView interface {
	// Ready reports whether the view's copy of the rules has loaded at least once. It never goes back to false.
	Ready() bool
	// Disabled answers a kill switch as Flags.Disabled does: the fail mode until the rules have loaded, then the flag
	// evaluated for no subject.
	Disabled(flag string, failClosed bool) bool
	// Evaluate is the SDK's answer for flag for one team with an explicit beta-features switch, with no user (a team
	// count is per team; perTeam keeps it to the flags whose answer does not depend on a user). orgID "" is no team. Off
	// for an unknown flag, and for every flag until the rules have loaded.
	Evaluate(flag, orgID string, betaFeatures bool) bool
	// Rules is every flag in the view's copy of the rules, sorted by name, with its strategies' constraint fields (their
	// segments' included), shares, stickiness and parent flags (rules.go). Empty, never nil, until the rules have
	// loaded.
	Rules() []FlagRule
	Close() error
}

// AdminViewInstanceSuffix is appended to the pod's name to make the view's instance id, so its requests are told apart
// from the counting client's in Unleash's request logs (it never registers, so it never shows under Applications).
const AdminViewInstanceSuffix = "-admin-view"

// NewAdminView returns the operator view's own reader of the Unleash rules for cfg (cfg.OptIns is not used: the view
// passes each team's beta-features switch itself), or OffView when cfg.URL is empty. Like New, it never waits for the
// server.
func NewAdminView(cfg Config) (AdminView, error) {
	if cfg.URL == "" {
		return OffView(), nil
	}
	if cfg.Token == "" {
		return nil, errors.New("features: UNLEASH_URL is set but UNLEASH_API_TOKEN is not")
	}
	ready := newReadiness()
	store := &rulesStore{}
	c, err := unleash.NewClient(
		unleash.WithAppName(appName),
		unleash.WithInstanceId(cfg.InstanceID+AdminViewInstanceSuffix),
		unleash.WithUrl(cfg.URL),
		unleash.WithCustomHeaders(http.Header{"Authorization": {cfg.Token}}),
		unleash.WithRefreshInterval(15*time.Second),
		// 🔴 No metrics: no usage report, no registration, no flush at Close (see AdminView).
		unleash.WithDisableMetrics(true),
		unleash.WithHttpClient(&http.Client{Timeout: 10 * time.Second}),
		unleash.WithStorage(store),
		unleash.WithListener(viewListener{ready: ready}),
	)
	if err != nil {
		return nil, fmt.Errorf("features: start the admin view's unleash client: %w", err)
	}
	return &unleashView{client: c, ready: ready, store: store}, nil
}

// OffView is the AdminView of a process with no Unleash, the view's counterpart of Off: always ready, no flag, and
// each kill switch answers its own fail mode, as the code does then.
func OffView() AdminView { return offView{} }

type offView struct{}

func (offView) Ready() bool                             { return true }
func (offView) Disabled(_ string, failClosed bool) bool { return failClosed }
func (offView) Evaluate(string, string, bool) bool      { return false }
func (offView) Rules() []FlagRule                       { return []FlagRule{} }
func (offView) Close() error                            { return nil }

type unleashView struct {
	client *unleash.Client
	ready  *readiness
	store  *rulesStore

	closeOnce sync.Once
	closeErr  error
}

func (v *unleashView) Ready() bool { return v.ready.isSet() }

func (v *unleashView) Disabled(flag string, failClosed bool) bool {
	if !v.Ready() {
		return failClosed
	}
	return v.Evaluate(flag, "", false)
}

func (v *unleashView) Evaluate(flag, orgID string, betaFeatures bool) bool {
	return v.client.IsEnabled(flag, unleash.FeatureOptions{Ctx: teamContext("", orgID, betaFeatures), Fallback: &fallbackOff})
}

func (v *unleashView) Rules() []FlagRule {
	if !v.Ready() {
		return []FlagRule{}
	}
	return rulesOf(v.store.latest())
}

// Close stops the client, once (the SDK's own Close panics when called twice).
func (v *unleashView) Close() error {
	v.closeOnce.Do(func() { v.closeErr = v.client.Close() })
	return v.closeErr
}

// rulesStore is the view client's Storage: it keeps nothing on disk (as memoryOnly), and holds the last fetch the SDK
// persisted, features and segments together. That is how the view reads the segments' constraints, which the SDK's
// ListFeatures leaves out.
type rulesStore struct {
	last atomic.Pointer[api.FeatureResponse]
}

func (*rulesStore) Init(string, string)                 {}
func (*rulesStore) Load() (*api.FeatureResponse, error) { return nil, errNoBackup }
func (s *rulesStore) Persist(r *api.FeatureResponse) error {
	s.last.Store(r)
	return nil
}
func (s *rulesStore) latest() *api.FeatureResponse { return s.last.Load() }

// viewListener sets the view's readiness. Its errors are the counting client's errors over again (same server, same
// token), and that client already logs and counts them for the alert, so the view logs one only while it has never
// loaded the rules: then the page says "not known yet" and the log says why.
type viewListener struct{ ready *readiness }

func (l viewListener) OnError(err error) {
	if !l.ready.isSet() {
		slog.Warn("features: the admin view could not load the unleash rules", "error", err)
	}
}

func (l viewListener) OnWarning(err error) {
	if !errors.Is(err, errNoBackup) && !l.ready.isSet() {
		slog.Warn("features: admin view unleash warning", "error", err)
	}
}

func (l viewListener) OnReady() { l.ready.set() }
func (viewListener) OnUpdate()  {}
