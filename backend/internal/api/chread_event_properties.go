package api

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-236 Track C — event properties through the ClickHouse read router ───────────────────
//
// Plan: an internal note §3 Track C (issue #970). This
// file is the layer chread_dispatch.go's own header comment says a real surface's ClickHouse arm
// must be built in — internal/api, the same place buildDashboardViaClickHouse already lives —
// because it is the one layer that can import both internal/analytics/chread (and, through it,
// chdash) and internal/database without cycling.

// CHEventPropertiesSurface is the CH_READ_<SURFACE> name this track registers
// (CH_READ_EVENT_PROPERTIES), passed to analytics.WithSurface by both handlers below and to
// cmd/server/main.go's knownCHReadSurfaces at boot.
const CHEventPropertiesSurface = "event_properties"

var (
	chReadRouterMu     sync.RWMutex
	chReadRouterClient *chread.Client
)

// SetCHReadRouterClient installs the *chread.Client this package's own surface arms (this file,
// and any later Track's own) read the pinned ClickHouse connection from via its CHClient()
// method. cmd/server/main.go calls this once at boot with the SAME *chread.Client it hands to
// database.SetCHReadModeResolver — one router config, read from two places: the mode/
// availability DECISION in internal/database (through the small CHReadModeResolver interface),
// and the actual *chdash.Client to query HERE, where a real arm is built. A nil/never-installed
// client (every test that does not call this) makes chReadRouter() return nil and every arm
// builder below refuse to run anything — the same "unconfigured is the safe, fully-off state"
// chread.Client.NewClient's own doc comment already guarantees one layer down.
func SetCHReadRouterClient(c *chread.Client) {
	chReadRouterMu.Lock()
	chReadRouterClient = c
	chReadRouterMu.Unlock()
}

func chReadRouter() *chread.Client {
	chReadRouterMu.RLock()
	defer chReadRouterMu.RUnlock()
	return chReadRouterClient
}

// errCHReadRouterUnavailable is returned by an arm closure that somehow got invoked with no
// pinned ClickHouse client installed. This should be UNREACHABLE in practice: routeRead's own
// ModeFor never dispatches to the ClickHouse arm when chread.Client.ModeFor's own nil-Client
// check reports CHReadOff (chread.go's own doc comment) — a request only ever reaches this
// branch if the ctx was tagged with the surface (which the handlers below only do when
// chReadRouter() is non-nil in the first place, by construction of chEventPropertyKeysArm/
// chEventPropertyValuesArm). Kept as a defensive, never-silent failure rather than a nil-pointer
// panic, per this codebase's "no silent failures" principle.
var errCHReadRouterUnavailable = errors.New("chread: event_properties arm invoked with no ClickHouse client installed")

// chEventPropertiesEligible applies chread.Eligible's baseline import-span rule (plan §2 F1's
// NON-NEGOTIABLE: "imported_* will be mirrored later ... until then ranges overlapping an
// import span stay Postgres") to this surface, even though NEITHER GetEventPropertyKeys NOR
// GetEventPropertyValues' own Postgres leaves merge imported_* data at all (database/stats.go's
// own query text: a bare `FROM events`, no imported_* join) — unlike A4/A5 this surface has
// nothing of its own that an import span would change the ANSWER for, but the plan's rule is
// stated for every surface uniformly, and chread.Eligible is exactly the shared baseline check
// Track F1 built so a later track does not have to re-derive it (chread.go's own doc comment on
// EligibilityInput). Treats a failed LoadImportScope as ineligible — rather than erroring the
// request's engine CHOICE on it — and lets the Postgres leaf's own identical LoadImportScope
// call (if any) surface that failure the normal way.
//
// 🔁 PUL-17 (imported history on ClickHouse, the design's Phase 0): an import span no longer makes
// this surface ineligible. Its leaves merge nothing (the paragraph above), so ClickHouse and
// Postgres answer the same numbers whatever the import holds; refusing kept a site that imported
// on Postgres for nothing. The scope is still loaded, so a failed load still leaves the request on
// the Postgres leaf, as before.
//
// filters are the page's filters this read applies to its event rows (15-11-2026). A filter list
// ClickHouse cannot render makes the request ineligible, as it does for every other filtered
// surface: the arm must never be built over a filter it would have to leave out.
func chEventPropertiesEligible(ctx context.Context, db ImportScopeLoader, site *database.Site, start, end time.Time, pf database.PageFilters) bool {
	if _, err := db.LoadImportScope(ctx, site); err != nil {
		return false
	}
	if !pf.Empty() {
		if _, ok := compilePageFilter(pf); !ok {
			return false
		}
	}
	return chread.Eligible(chread.EligibilityInput{})
}

// errCHEventPropertiesFilterNotCompiled is returned by an arm that was built over filters
// ClickHouse could not render. chEventPropertiesEligible refuses such a request before an arm is
// ever dispatched, so this should be unreachable; it exists so that the one way to get here
// fails loudly instead of answering with the filter silently left out, which is the fault this
// surface had until 15-11-2026 (the reads took no filter at all).
var errCHEventPropertiesFilterNotCompiled = errors.New("chread: event_properties arm built over a filter that did not compile")

// chEventPropertyFilter compiles the page's filters into the row predicate both property
// statements splice into their WHERE (chfilter.Compile's `where` and its args, the same pair the
// export's chEventPropertyStatsArm hands to EventPropertyStatsCH). No filters is ("", nil, true).
func chEventPropertyFilter(pf database.PageFilters) (where string, args []any, ok bool) {
	if pf.Empty() {
		return "", nil, true
	}
	compiled, ok := compileDashboardFilter(pf.Dimensions, pf.Any)
	if !ok {
		return "", nil, false
	}
	return compiled.Where, compiled.Args, true
}

// chEventPropertiesArmTimeout bounds one event_properties ClickHouse attempt, reusing the SAME
// configured value the dashboard engine's own CHTimeout uses (dashboardEngineConfig().CHTimeout)
// rather than inventing a second DASHBOARD_CH_TIMEOUT-shaped env var for a surface whose query
// shape (one columnar SELECT, no TEMPORARY TABLE setup) is far cheaper than the dashboard's own
// four-stage statement — the same "reuse chdash.Client... rather than re-implementing" instruction
// this track's own NON-NEGOTIABLE states, applied to its configured timeout too, not only the
// connection. watermarkBudget is taken OUT of this timeout, never counted against it, the same
// contract DashboardEngineConfig.WatermarkBudget's own doc comment states.
func chEventPropertiesArmTimeout() (timeout, watermarkBudget time.Duration) {
	cfg := dashboardEngineConfig()
	timeout, watermarkBudget = cfg.CHTimeout, cfg.WatermarkBudget
	if timeout <= 0 {
		timeout = 5 * time.Second // config.Load's own DASHBOARD_CH_TIMEOUT default, mirrored here for a test that never calls SetDashboardEngineConfig.
	}
	return timeout, watermarkBudget
}

// chEventPropertyKeysArm builds surface event_properties' ClickHouse arm for
// GetEventPropertyKeysRouted: a plain func(ctx)([]*database.EventPropertyKey,error) bound to one
// request's own siteID/eventName/range, reusing the SAME pinned *chdash.Client the dashboard
// engine shares (chread.Client.CHClient's own doc comment — never a second connection pool, R1).
// router may be nil (no ClickHouse engine configured at all, e.g. DASHBOARD_ENGINE=postgres) —
// the closure is always safe to build and hand to GetEventPropertyKeysRouted; routeRead simply
// never calls it when the installed resolver's ModeFor reports CHReadOff, which a nil Client
// always does.
//
// filters: the page's filters with any event_name filter already stripped by the handler (the
// path names the event). They are compiled once, here, when the arm is built.
func chEventPropertyKeysArm(router *chread.Client, siteID, eventName string, start, end time.Time, pf database.PageFilters) func(context.Context) ([]*database.EventPropertyKey, error) {
	filterWhere, filterArgs, compiled := chEventPropertyFilter(pf)
	return func(ctx context.Context) ([]*database.EventPropertyKey, error) {
		if !compiled {
			return nil, errCHEventPropertiesFilterNotCompiled
		}
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		timeout, watermarkBudget := chEventPropertiesArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return cc.GetEventPropertyKeysCH(chCtx, siteID, eventName, start, end, filterWhere, filterArgs, pf.Events, database.ReadSnapshotAt(chCtx), watermarkBudget)
	}
}

// chEventPropertyValuesArm is chEventPropertyKeysArm's twin for GetEventPropertyValuesRouted.
func chEventPropertyValuesArm(router *chread.Client, siteID, eventName, propKey string, start, end time.Time, limit int, pf database.PageFilters) func(context.Context) ([]*database.EventPropertyValue, error) {
	filterWhere, filterArgs, compiled := chEventPropertyFilter(pf)
	return func(ctx context.Context) ([]*database.EventPropertyValue, error) {
		if !compiled {
			return nil, errCHEventPropertiesFilterNotCompiled
		}
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		timeout, watermarkBudget := chEventPropertiesArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return cc.GetEventPropertyValuesCH(chCtx, siteID, eventName, propKey, start, end, filterWhere, filterArgs, pf.Events, database.ReadSnapshotAt(chCtx), watermarkBudget, limit)
	}
}
