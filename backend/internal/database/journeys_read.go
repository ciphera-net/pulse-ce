package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"

	"github.com/ciphera/pulse-backend/internal/analytics"
)

// ─── The Journeys tab's reads: ClickHouse only (PUL-17) ─────────────────────────────────────────
//
// The Sankey (/journeys/flow, chdash.JourneyFlowCH), the entry points (chdash.JourneyEntryPointsCH)
// and the data window's Journeys floor read the ClickHouse Journeys store
// (internal/analytics/chjourneys' tables, written by the producer) under CHJourneysReadSurface
// (CH_READ_JOURNEYS_READ). The Postgres tables they read until 11-10-2026, session_flows and
// path_transitions, are retired, so there is no Postgres implementation of any of them: the read
// router's Postgres leaf answers ErrJourneysNotOnPostgres — never rows, never an empty answer, which
// would read as "no journeys". cmd/server refuses the surface anything but on while the journeys
// writer is installed (chjourneys.RequireReadsMatchWriter). The request reads are routed in
// internal/api (chread_journeys.go), which builds their ClickHouse arms with the live-concurrency
// gate; the data-window floor is computed in this package (GetSiteDataWindows), so its arm is
// installed here at boot like the other seams.
//
// CHJourneysSurface ("journeys") is a different surface: it governs where the PRODUCER reads raw
// events from, not where the tab reads its rows.

// CHJourneysReadSurface is the CH_READ_<SURFACE> name the Journeys reads register —
// CH_READ_JOURNEYS_READ.
const CHJourneysReadSurface = "journeys_read"

// ErrJourneysNotOnPostgres is a Journeys read the router sent to its Postgres leaf: the
// journeys_read surface is not on, no router is installed, or (for a request read) no ClickHouse
// dashboard engine is configured. Journeys are stored on ClickHouse only, so there is no Postgres
// answer to give.
var ErrJourneysNotOnPostgres = errors.New("journeys are a ClickHouse table only: CH_READ_JOURNEYS_READ must be on with the ClickHouse engine configured")

// JourneysNotOnPostgres is the Postgres leaf of every Journeys read: ErrJourneysNotOnPostgres.
func JourneysNotOnPostgres[T any](context.Context) (T, error) {
	var zero T
	return zero, ErrJourneysNotOnPostgres
}

// JourneyFirstDayCHArm answers the Journeys data-window floor on ClickHouse: the site's first day
// with a session ("YYYY-MM-DD"), ok=false when it has none.
type JourneyFirstDayCHArm func(ctx context.Context, siteID string) (day string, ok bool, err error)

var (
	journeyFirstDayCHArmMu sync.RWMutex
	journeyFirstDayCHArm   JourneyFirstDayCHArm
)

// SetJourneyFirstDayCHArm installs the ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetJourneyFirstDayCHArm(a JourneyFirstDayCHArm) {
	journeyFirstDayCHArmMu.Lock()
	journeyFirstDayCHArm = a
	journeyFirstDayCHArmMu.Unlock()
}

func currentJourneyFirstDayCHArm() JourneyFirstDayCHArm {
	journeyFirstDayCHArmMu.RLock()
	defer journeyFirstDayCHArmMu.RUnlock()
	return journeyFirstDayCHArm
}

var errJourneyReadCHUnconfigured = errors.New("journeys_read: no ClickHouse arm installed")

// journeysFirstDay is the Journeys data window's floor: the first day the site holds a flow for,
// as "YYYY-MM-DD" (sql.NullString's Valid=false when none). Routed under CHJourneysReadSurface
// whatever surface the request that asked for the windows is reading: the windows are computed
// for every surface at once (and cached together), and this one value belongs to Journeys. A
// surface tag takes precedence over an ineligible mark in routeRead, so a mark the caller's own
// surface left on ctx does not count this read. With the surface not on, the leaf answers
// ErrJourneysNotOnPostgres; GetSiteDataWindows says what that means for the window.
func (c *Client) journeysFirstDay(ctx context.Context, siteID string) (sql.NullString, error) {
	return routeRead(analytics.WithSurface(ctx, CHJourneysReadSurface),
		JourneysNotOnPostgres[sql.NullString],
		func(ctx context.Context) (sql.NullString, error) {
			arm := currentJourneyFirstDayCHArm()
			if arm == nil {
				return sql.NullString{}, errJourneyReadCHUnconfigured
			}
			day, ok, err := arm(ctx, siteID)
			if err != nil {
				return sql.NullString{}, err
			}
			return sql.NullString{String: day, Valid: ok}, nil
		})
}
