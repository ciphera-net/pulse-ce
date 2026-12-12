// Package chread is the ClickHouse read router's config and decision surface (PULSE-236 Track
// F1, plan doc an internal note §2 F1): it owns the
// per-surface CH_READ_<SURFACE> flags, the pinned *chdash.Client every surface's own ClickHouse
// arm will share, and the small set of eligibility rules Track F1 says are "shared with the
// dashboard engine's rules where they apply" (internal/api/dashboard_engine.go's own
// chDashboardEligible).
//
// This package owns NO SQL of its own, same as chdash: a real surface's ClickHouse arm (its
// statement, its row mapping) lives wherever that surface's Postgres leaf already lives and is
// called from whichever layer already imports chdash — internal/api today, exactly where
// buildDashboardViaClickHouse lives for the dashboard build. chread exists so that code has ONE
// place to ask "what does this surface's flag say right now" and "is the engine reachable"
// instead of each future surface reading os.Getenv and *chdash.Client.Available() for itself.
//
// 🔴 Layering, read before adding an import here: chdash already imports internal/database (its
// own header comment: "the statement text lives in database.TodaySinglePassClickHouseSetupSQL
// ... the row mapping is database.ScanTodaySinglePassRows"). Since this package embeds a
// *chdash.Client, it depends on internal/database TRANSITIVELY — which means internal/database
// must never import this package (or chdash, or chfilter) directly, or the build cycles.
// internal/database's own leaf-side dispatch helper (routeRead, chread_dispatch.go) reaches this
// package's decisions through a small interface it declares itself
// (database.CHReadModeResolver) and that cmd/server/main.go wires a *Client into at boot
// (database.SetCHReadModeResolver) — the same inversion the retired internal/database/rollup_window.go's
// DefaultTodaySource used to let a lower package be driven by a choice made above it.
package chread

import (
	"fmt"
	"os"
	"strings"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/config"
)

// EnvPrefix is the CH_READ_<SURFACE> naming convention every surface's flag follows.
// SurfaceEnvVar derives the exact env var name from a surface string; keeping the derivation in
// one function means cmd/server/main.go, a future surface's own wiring, and this package's own
// tests all agree on the same spelling (upper-cased, as every other *_ENABLED/*_MODE flag in
// internal/config is).
const EnvPrefix = "CH_READ_"

// SurfaceEnvVar returns the CH_READ_<SURFACE> env var name for surface (e.g. "a4_stats" ->
// "CH_READ_A4_STATS").
func SurfaceEnvVar(surface string) string {
	return EnvPrefix + strings.ToUpper(surface)
}

// ResolveSurfaceMode reads CH_READ_<SURFACE> from the environment and strict-parses it via
// config.ParseCHReadMode — the one function every surface's own boot-time wiring (and this
// package's tests) should call, so "surface was never migrated" (env var unset, config.CHReadOff)
// and "surface's flag is a typo" (a wrapped, named error) are the only two outcomes; there is no
// third path that silently treats a bad value as off. cmd/server/main.go calls this once per
// surface NAME it already knows about (today: none — Track F1 migrates no real surface, see this
// package's test for the only caller, a fabricated example) and folds the results into the
// Surfaces map passed to NewClient.
func ResolveSurfaceMode(surface string) (config.CHReadMode, error) {
	envVar := SurfaceEnvVar(surface)
	mode, err := config.ParseCHReadMode(os.Getenv(envVar))
	if err != nil {
		return "", fmt.Errorf("FATAL: %s %w", envVar, err)
	}
	return mode, nil
}

// Config is what NewClient needs: the pinned ClickHouse connection every surface's arm will
// share, the global kill switch (config.CHReadsEnabled's negation — see KillSwitch's own field
// doc), and the resolved per-surface modes (ResolveSurfaceMode's own output, one entry per
// surface cmd/server's boot wiring already knows about).
type Config struct {
	// Client is the pinned *chdash.Client every eligible surface's ClickHouse arm reuses —
	// never a second pool: R1 (plan §5) is explicit that this estate runs ONE ClickHouse
	// replica, so a second connection pool to it buys nothing and only doubles the pod's own
	// idle-connection footprint. nil means the router has nothing to call at all: ModeFor and
	// Available() both then report "off"/false regardless of Surfaces, mirroring
	// chDashboardEligible's own "cfg.Client == nil" check.
	Client *chdash.Client
	// KillSwitch is true when CH_READS=off (config.Config.CHReadsEnabled == false): every
	// surface resolves to CHReadOff regardless of its own CH_READ_<SURFACE> value, without
	// needing to touch the Surfaces map at all. This is the inverse of CHReadsEnabled
	// deliberately — "KillSwitch true means killed" reads the right way at every call site
	// below, where every other check in this file is also phrased as "true means off/blocked".
	KillSwitch bool
	// Surfaces maps a surface name to its resolved CH_READ_<SURFACE> mode (ResolveSurfaceMode's
	// output). A surface absent from this map — every surface today, since Track F1 migrates
	// none — resolves to CHReadOff, identically to one present with the value "off": there is
	// no behavioural difference between "never heard of this surface" and "heard of it, flag
	// says off", by design (NON-NEGOTIABLE: every new flag defaults to off).
	Surfaces map[string]config.CHReadMode
	// ShadowSample (PULSE-236 Track F2) is config.Config.CHReadShadowSample, carried through so
	// routeRead's shadow branch (internal/database/chread_dispatch.go) can read it via the
	// CHReadModeResolver seam without this package exposing anything surface-specific. A
	// zero-value Config (every test that builds one without setting this) reports 0.0 — "never
	// compare" — the SAME safe-by-zero-value philosophy Client/KillSwitch/Surfaces already
	// follow above: an unconfigured router samples nothing, rather than a test accidentally
	// getting full comparison coverage it never asked for.
	ShadowSample float64
}

// Client is the installed, immutable router config (NewClient's own argument, never mutated
// after construction — a test or a future reconfiguration builds a NEW *Client rather than
// mutating one in place, so there is no mutex here unlike dashboardEngineCfg's RWMutex in
// internal/api/dashboard_engine.go: THAT config is replaced wholesale at runtime by
// SetDashboardEngineConfig from a live reload path this codebase does not have for chread yet;
// cmd/server/main.go constructs this once at boot and hands the same *Client to
// database.SetCHReadModeResolver for the life of the process).
type Client struct {
	cfg Config
}

// NewClient installs cfg as an immutable router. A zero-value Config (every field unset) is
// deliberately a SAFE, fully-off router — Client: nil, KillSwitch: false, Surfaces: nil — not a
// panic or an error: ModeFor returns CHReadOff for every surface (Surfaces is nil) and
// Available() returns false (Client is nil), so a test or a caller that never configures
// anything behaves exactly like CH_READS=off with no surfaces migrated.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg}
}

// ModeFor resolves surface's current dispatch mode: CHReadOff whenever the router has nothing
// to dispatch TO (nil receiver, nil Client, or KillSwitch) or has never heard of this surface;
// otherwise the Surfaces map's own entry. Deliberately does NOT consult Available() here — mode
// is "what is this surface configured to do", a pure function of config; reachability is a
// separate, time-varying signal routeRead (internal/database/chread_dispatch.go) checks on its
// own via Available(), the same separation chDashboardEligible draws between cfg.Mode and
// cfg.Client.Available().
func (c *Client) ModeFor(surface string) config.CHReadMode {
	if c == nil || c.cfg.Client == nil || c.cfg.KillSwitch || c.cfg.Surfaces == nil {
		return config.CHReadOff
	}
	if mode, ok := c.cfg.Surfaces[surface]; ok {
		return mode
	}
	return config.CHReadOff
}

// Available reports whether the pinned ClickHouse connection is currently believed reachable —
// a straight pass-through to chdash.Client.Available() (its own doc comment: false until the
// first successful probe or query, flipped by the background prober and by a real query's own
// outcome). A nil receiver or a nil Client reports false, never a nil-pointer panic: the router
// must be able to ask "is it available" even when it was never configured, exactly as ModeFor
// already does for "what should I do".
func (c *Client) Available() bool {
	if c == nil || c.cfg.Client == nil {
		return false
	}
	return c.cfg.Client.Available()
}

// ShadowSample returns the installed router's ShadowSample fraction (PULSE-236 Track F2) — 0.0
// for a nil receiver or an unconfigured Config, the same "safe by zero value" default
// ModeFor/Available() already give a router nobody has configured anything on.
func (c *Client) ShadowSample() float64 {
	if c == nil {
		return 0
	}
	return c.cfg.ShadowSample
}

// CHClient returns the pinned *chdash.Client this router was built with (nil if none), for
// whichever layer constructs a real surface's ClickHouse arm (internal/api today — see this
// package's own header comment) to reuse rather than opening a second connection to the same
// single replica (R1, plan §5). internal/database never calls this — it cannot: importing this
// package from there is exactly the cycle this package's header comment explains.
func (c *Client) CHClient() *chdash.Client {
	if c == nil {
		return nil
	}
	return c.cfg.Client
}

// EligibilityInput is the baseline shape Track F1 says is "shared with the dashboard engine's
// rules where they apply" (plan §2 F1): the two checks chDashboardEligible
// (internal/api/dashboard_engine.go) already makes that are generic across ANY surface reading
// pulse.events, not specific to the dashboard build's own statement. Both fields are phrased so
// their Go zero value IS the eligible default (HasImportSpan false, Interval "") — a future
// surface with nothing to say about either one leaves it unset rather than being forced to
// answer a question that does not apply to it, and a caller that forgets to set a field never
// accidentally becomes MORE restrictive than intended.
type EligibilityInput struct {
	// HasImportSpan, when true, makes a surface ineligible. 🔁 Since F5 (PUL-17, imported history
	// on ClickHouse) no caller sets it: imported history is decided by internal/api's
	// decideImportedRead (chread_imported.go), which merges a ready ClickHouse copy of the import
	// or keeps the request on Postgres, counted — one decision for every surface. Kept so a
	// surface outside that path can still refuse; its zero value is the eligible default.
	HasImportSpan bool
	// Interval, when a surface has one (a day/hour series grain — the dashboard build's own
	// "hour"|"day"), must be a grain its ClickHouse arm actually knows how to answer. The empty
	// string means "this surface has no interval concept" and skips the check entirely — unlike
	// the dashboard build, not every future surface (a point lookup, an aggregate-only read) has
	// a grain to validate.
	Interval string
}

// chEligibleIntervals is chDashboardEligible's own interval check (hour, day, and since PUL-16
// Phase 2 minute — the statement's minute arm), restated as a set so a surface with the SAME
// grains does not need to repeat them.
var chEligibleIntervals = map[string]bool{"hour": true, "day": true, "minute": true}

// Eligible applies EligibilityInput's baseline rules. It does NOT check mode, Available(), or
// the row-count guard — those are routeRead's and chdash.Client's own jobs respectively (the
// row guard lives inside chdash.Client.checkRowGuard, run from whichever chdash.Client method
// the surface's own ClickHouse arm calls; there is nothing generic for this package to add on
// top of it, per the NON-NEGOTIABLE: "reuse chdash.Client ... rather than re-implementing
// them"). A surface whose own shape has more to check than this (filters, a range ceiling) runs
// its own extra checks beside this one, the same way chDashboardEligible layers its filter
// compile check on top of the two this function covers.
func Eligible(in EligibilityInput) bool {
	if in.HasImportSpan {
		return false
	}
	if in.Interval != "" && !chEligibleIntervals[in.Interval] {
		return false
	}
	return true
}
