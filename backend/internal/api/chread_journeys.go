package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sitereset"
)

// ─── PUL-17 — the Journeys tab on the ClickHouse read router ─────────────────────────────────────
//
// GET /sites/:id/journeys/flow (the Sankey, bounded to the top 50 pages per column,
// database/journeys_flow.go) and /journeys/entry-points read the ClickHouse Journeys store
// (internal/analytics/chjourneys), the only store of Journeys since the Postgres session_flows /
// path_transitions were retired (11-10-2026; the Journeys doc's §13). Both route under
// CH_READ_JOURNEYS_READ, which cmd/server holds on whenever the journeys writer is installed:
// "on" serves ClickHouse or fails with a classified error (PUL-16: no Postgres fallback). The
// Postgres leaf is database.ErrJourneysNotOnPostgres — a 500, never rows and never an empty answer
// that would read as "no journeys" — reached only where the surface is not on (a deployment that
// stores Journeys nowhere) or a request is ineligible.
//
// Every request shape is eligible: the three filter dimensions api.ParseJourneyFilters admits
// (country / device / referrer) are columns of journey_flows, so there is no range, filter or
// interval rule. The one gate is the dashboard engine's own: with no engine configured (or a site
// outside DASHBOARD_ENGINE's allowlist) the read is counted ineligible and answered with the
// classified error, as there is no other engine to serve it.
//
// The arms take a live-concurrency slot like every request-path ClickHouse read: the largest
// site's 30-day Sankey reads millions of rows (an internal note
// has the measurement), the same weight as a dashboard build.

// CHJourneysReadSurface is the CH_READ_<SURFACE> name the Journeys routes register.
const CHJourneysReadSurface = database.CHJourneysReadSurface

func chJourneysReadEligible(cfg DashboardEngineConfig, siteID string) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible. An eligible
	// * request is routed to ClickHouse and, if it is down, fails with
	// * database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	return siteEngineEligible(cfg, siteID)
}

// chJourneysReadSurfaceCtx tags ctx with the journeys_read surface when eligible, or marks it
// ineligible (counted, then answered by the Postgres leaf: database.ErrJourneysNotOnPostgres).
func chJourneysReadSurfaceCtx(ctx context.Context, siteID string) context.Context {
	if chJourneysReadEligible(dashboardEngineConfig(), siteID) {
		return analytics.WithSurface(ctx, CHJourneysReadSurface)
	}
	return analytics.WithIneligible(ctx, CHJourneysReadSurface)
}

// chJourneysArm wraps one Journeys ClickHouse read with the arm plumbing every request-path arm
// shares: the pinned client from the read router, the dashboard engine's per-attempt timeout and
// a live-concurrency slot. No watermark budget: the Journeys tables are not fed by CDC.
func chJourneysArm[T any](read func(ctx context.Context, cc journeysCHReader) (T, error)) func(context.Context) (T, error) {
	return func(ctx context.Context) (T, error) {
		var zero T
		router := chReadRouter()
		if router == nil || router.CHClient() == nil {
			return zero, errCHReadRouterUnavailable
		}
		timeout, _ := chListArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		release, err := acquireDashboardCHLiveSlot(chCtx)
		if err != nil {
			return zero, err
		}
		defer release()
		return read(chCtx, router.CHClient())
	}
}

// journeysCHReader is the slice of *chdash.Client the Journeys arms call.
type journeysCHReader interface {
	JourneyEntryPointsCH(ctx context.Context, siteID string, startDate, endDate time.Time, pf database.PageFilters) ([]*database.EntryPoint, error)
	JourneyFlowCH(ctx context.Context, siteID string, startDate, endDate time.Time, depth int, entryPath string, pf database.PageFilters) (database.JourneyFlow, error)
}

// routedJourneysReader is the handlers' journeysReader in production: each read through the read
// router under journeys_read, ClickHouse its only arm.
type routedJourneysReader struct{}

func (routedJourneysReader) EntryPoints(ctx context.Context, siteID string, startDate, endDate time.Time, pf database.PageFilters) ([]*database.EntryPoint, error) {
	return database.RouteRead(chJourneysReadSurfaceCtx(ctx, siteID),
		database.JourneysNotOnPostgres[[]*database.EntryPoint],
		chJourneysArm(func(ctx context.Context, cc journeysCHReader) ([]*database.EntryPoint, error) {
			return cc.JourneyEntryPointsCH(ctx, siteID, startDate, endDate, pf)
		}))
}

func (routedJourneysReader) Flow(ctx context.Context, siteID string, startDate, endDate time.Time, depth int, entryPath string, pf database.PageFilters) (database.JourneyFlow, error) {
	return database.RouteRead(chJourneysReadSurfaceCtx(ctx, siteID),
		database.JourneysNotOnPostgres[database.JourneyFlow],
		chJourneysArm(func(ctx context.Context, cc journeysCHReader) (database.JourneyFlow, error) {
			return cc.JourneyFlowCH(ctx, siteID, startDate, endDate, depth, entryPath, pf)
		}))
}

// resetJourneysLockWait bounds how long a reset waits for a day write of the same site to finish
// (a var for the busy-path test). The largest site's largest day holds the lock for seconds; the
// server's WriteTimeout is 30 s and ResetSiteData's own budget 12 s, so 15 s leaves the reset room
// to finish and answers ErrJourneysSiteBusy (503, retry) rather than a dropped connection.
var resetJourneysLockWait = 15 * time.Second

// resetSiteDataLocked runs a site data reset — the ClickHouse Journeys tombstones, then
// sitereset.ResetSiteData (whose transaction clears journey_day_state on either path) — under the
// site's Journeys lock when the reset includes the Journeys module (database/journeys_lock.go:
// without it, a rebuild's day write could land between or after the two and bring back what the
// reset reported deleted). chErr is the ClickHouse half's error (nothing was deleted anywhere), err
// any other error.
func resetSiteDataLocked(ctx context.Context, db *database.Client, siteID string, modules []database.ResetModule) (cancelled *database.CancelledDataImport, chErr, err error) {
	reset := func(ctx context.Context) error {
		if e := resetJourneysCH(ctx, siteID, modules); e != nil {
			chErr = e
			return e
		}
		// One path per mode (internal/sitereset): database.ResetSiteData while Postgres holds the
		// events, the recorded ClickHouse reset once ClickHouse does.
		c, e := sitereset.ResetSiteData(ctx, db, siteID, modules)
		cancelled = c
		return e
	}
	for _, m := range modules {
		if m == database.ResetModuleJourneys {
			err = db.WithJourneysSiteLock(ctx, siteID, resetJourneysLockWait, reset)
			return cancelled, chErr, err
		}
	}
	err = reset(ctx)
	return cancelled, chErr, err
}

// resetJourneysCH tombstones every Journeys day of the site on ClickHouse — the Journeys store —
// when the reset includes the Journeys module and the journeys writer is installed (with none,
// Journeys are stored nowhere and there is nothing to tombstone). It runs BEFORE
// database.ResetSiteData (the handler's order): a ClickHouse failure then fails the reset with
// nothing deleted anywhere, and the person retries. The reverse failure (tombstones written, the
// Postgres transaction refused) leaves the tab empty and journey_day_state intact until the retry:
// the forward aggregator does not rewrite a completed day, so the tab stays empty — the side of
// the error the person asked for. Physical deletion follows at the retention purger's next garbage
// collection (chjourneys.Store.GCSuperseded).
func resetJourneysCH(ctx context.Context, siteID string, modules []database.ResetModule) error {
	w := chjourneys.CurrentWriter()
	if w == nil {
		return nil
	}
	for _, m := range modules {
		if m == database.ResetModuleJourneys {
			if err := w.ResetSite(ctx, siteID); err != nil {
				metrics.JourneysCHWriteFailures.Inc()
				return err
			}
			return nil
		}
	}
	return nil
}
