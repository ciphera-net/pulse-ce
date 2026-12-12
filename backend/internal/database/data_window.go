package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
)

// ─── The per-site data window (view switcher, PULSE-20, 25-09-2026) ──────────
//
// The view switcher offers the same twelve rows on every page. What differs per
// page is the HISTORY behind it: Search Console reports each day about two days
// late, Journeys are built overnight, Visitors start at the identity epoch, a
// six-month site has purged everything older, and a site created last week has
// nothing before last week. The switcher greys a row with no data, says "since /
// through" on a row that runs past the data, and resolves "All time" — all three
// from ONE server answer, so the menu and the fetch cannot disagree.
//
// 🔴 Two tempting sources are WRONG on this database, measured on production
// 25-09-2026, and neither may be used as a floor:
//   - sites.first_event_at was added on 16-07-2026 without a backfill. It reads
//     2026-07-16 for every site whose events start in March.
//   - daily_stats holds a row per day from 12-03-2026 even for sites that have
//     never sent an event — zero rows the aggregator writes, not data.
// The events floor is the first counted pageview (MIN(timestamp) under the read
// paths' own predicate), clamped to the retention cutoff.

// Surface names a page whose history the data window describes. The values are
// the wire keys of GET /sites/:id/data-window.
type Surface string

const (
	SurfaceDashboard  Surface = "dashboard"
	SurfacePages      Surface = "pages"
	SurfaceFunnels    Surface = "funnels"
	SurfaceJourneys   Surface = "journeys"
	SurfaceVisitors   Surface = "visitors"
	SurfaceSearch     Surface = "search"
	SurfaceSearchBing Surface = "search_bing"
	SurfaceCDN        Surface = "cdn"
	SurfaceUptime     Surface = "uptime"
)

// AllSurfaces is every surface the endpoint reports, in wire order.
var AllSurfaces = []Surface{
	SurfaceDashboard, SurfacePages, SurfaceFunnels, SurfaceJourneys, SurfaceVisitors,
	SurfaceSearch, SurfaceSearchBing, SurfaceCDN, SurfaceUptime,
}

// DayWindow is the first and last day a surface can answer for, inclusive, as
// YYYY-MM-DD in THAT SURFACE'S OWN CALENDAR: site-local for everything read from
// events, journeys and uptime; Bunny's UTC days for the CDN; the provider's own
// verbatim day for Search Console and Bing. Never compare two surfaces' windows
// on the bare string — they are not the same calendar.
type DayWindow struct {
	From    string `json:"from"`
	Through string `json:"through"`
	// FromReason says WHY history starts on From, so the switcher can say it in words
	// without re-deriving the server's arithmetic: FromFirstData (the first day this
	// surface holds anything), FromRetention (older data was purged — "this site keeps
	// N months"), FromVisitorIdentity (the 26-08-2026 identity epoch), or FromImport (the
	// first day of history imported from another analytics tool — dashboard only).
	FromReason string `json:"from_reason"`
}

const (
	FromFirstData       = "first_data"
	FromRetention       = "retention"
	FromVisitorIdentity = "visitor_identity"
	// FromImport: the dashboard's history starts with an import (PULSE-83, design §3.5). The
	// frontend's FromReason union names it explicitly; the wire value is fixed.
	FromImport = "from_import"
)

// SiteDataWindows maps every surface to its window. A NIL window means the
// surface holds no data for this site at all (a new site, an integration never
// connected) — the caller must treat that as "unknown, grey nothing", never as a
// window that ends today.
type SiteDataWindows map[Surface]*DayWindow

const dayLayout = "2006-01-02"

// SiteLocation is the site's zone for day arithmetic, UTC when unset or invalid —
// the same fallback every range parser in this codebase applies.
func SiteLocation(site *Site) *time.Location {
	if site == nil || site.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(site.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// RetentionFloorDay is the first site-local day raw data can still exist on, or ""
// when the site keeps everything. It is the purge's own cutoff
// (internal/retention/purge.go: now.AddDate(0, -months, 0)) expressed as a day.
func RetentionFloorDay(site *Site, now time.Time) string {
	if site == nil || site.DataRetentionMonths <= 0 {
		return ""
	}
	return now.AddDate(0, -site.DataRetentionMonths, 0).In(SiteLocation(site)).Format(dayLayout)
}

// windowOrNil builds a window, or nil when the range is empty (from after through).
func windowOrNil(from, through, reason string) *DayWindow {
	if from == "" || through == "" || from > through {
		return nil
	}
	return &DayWindow{From: from, Through: through, FromReason: reason}
}

// raisedFloor is the later of a data floor and a policy floor, with the reason the
// winner is where it is. A tie is the data's own first day: nothing was cut off.
func raisedFloor(dataFrom, policyFrom, policyReason string) (string, string) {
	if policyFrom != "" && policyFrom > dataFrom {
		return policyFrom, policyReason
	}
	return dataFrom, FromFirstData
}

// firstCountedPageview is the instant of the site's first COUNTED native pageview — not
// excluded, not convicted — invalid when it has none. It is the one definition of where
// Pulse-measured history starts: the dashboard's data window floors on it, an import is planned
// to end before its day (design §3.3, native_start_at), and the imported-history clip is
// clamped to it again at read time (importCoverage). Served by idx_events_visible; measured
// 25-09-2026 on the three busiest sites: 5–7 ms, ~13 buffers.
//
// PUL-17: read through the router as surface "data_window" (CH_READ_DATA_WINDOW); the ClickHouse
// arm is chdash.Client.FirstCountedPageviewCH, installed at boot (SetFirstPageviewCHArm) because
// this package cannot import chdash.
func (c *Client) firstCountedPageview(ctx context.Context, siteID string) (sql.NullTime, error) {
	pgLeaf := func(ctx context.Context) (sql.NullTime, error) {
		var first sql.NullTime
		err := c.getDB().QueryRowContext(ctx,
			`SELECT min(timestamp) FROM events
			  WHERE site_id = $1 AND excluded = false AND cerberus_verdict_id IS NULL`+HeldSessionsExcludedPG("events.")+` AND event_name = 'pageview'`, siteID,
		).Scan(&first)
		return first, err
	}
	return routeRead(analytics.WithSurface(ctx, CHDataWindowSurface), pgLeaf, func(ctx context.Context) (sql.NullTime, error) {
		arm := currentFirstPageviewCHArm()
		if arm == nil {
			return sql.NullTime{}, errFirstPageviewCHUnconfigured
		}
		return arm(ctx, siteID)
	})
}

// CHDataWindowSurface is the read router's surface for the first counted pageview
// (CH_READ_DATA_WINDOW, PUL-17).
const CHDataWindowSurface = "data_window"

// FirstPageviewCHArm is firstCountedPageview's ClickHouse arm (chdash.Client.FirstPageviewCHArm).
type FirstPageviewCHArm func(ctx context.Context, siteID string) (sql.NullTime, error)

var (
	firstPageviewCHArmMu sync.RWMutex
	firstPageviewCHArm   FirstPageviewCHArm
)

// SetFirstPageviewCHArm installs firstCountedPageview's ClickHouse arm (cmd/server, at boot). Nil
// leaves the surface's ClickHouse attempts failing with errFirstPageviewCHUnconfigured.
func SetFirstPageviewCHArm(a FirstPageviewCHArm) {
	firstPageviewCHArmMu.Lock()
	firstPageviewCHArm = a
	firstPageviewCHArmMu.Unlock()
}

func currentFirstPageviewCHArm() FirstPageviewCHArm {
	firstPageviewCHArmMu.RLock()
	defer firstPageviewCHArmMu.RUnlock()
	return firstPageviewCHArm
}

var errFirstPageviewCHUnconfigured = errors.New("data window: no ClickHouse arm installed")

// GetSiteDataWindows reports, for every surface, the days that surface's read path
// can answer for. Each window REUSES the floor its read path already applies, so the
// switcher cannot promise a day the page will then refuse or empty:
//
//   - dashboard / pages / funnels — raw events, clamped to the retention cutoff;
//     through TODAY, because today is served live. The DASHBOARD alone has a second
//     source, imported history (the read seam, imported.go, merges it into the dashboard's
//     reads and never into Pages, Funnels or Visitors): its window starts at the earlier of
//     the first counted pageview and the import's first day, still raised by the retention
//     cutoff — and a site with an import and no pageview yet gets a window from the import
//     alone.
//   - journeys — the ClickHouse Journeys store under CH_READ_JOURNEYS_READ (retention-purged
//     in the store itself; no window where no journeys store is installed); through the
//     site-local YESTERDAY, the last day the nightly aggregator builds
//     (internal/journeys/aggregator.go loops `!d.After(yesterday)`).
//   - visitors — the events floor raised to VisitorRangeFloor, the exact clamp
//     resolveVisitorScope applies.
//   - search — gsc_daily once its backfill watermark is set, else the legacy
//     gsc_data, the same gate GetGSCOverview uses (gscDailySourceReady).
//   - search_bing — bing_daily. cdn — bunny_data (UTC days). uptime —
//     uptime_daily_stats.
func (c *Client) GetSiteDataWindows(ctx context.Context, site *Site, now time.Time) (SiteDataWindows, error) {
	if site == nil {
		return nil, fmt.Errorf("site data windows: nil site")
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	loc := SiteLocation(site)
	today := now.In(loc).Format(dayLayout)
	yesterday := now.In(loc).AddDate(0, 0, -1).Format(dayLayout)
	retention := RetentionFloorDay(site, now)

	out := SiteDataWindows{}
	for _, s := range AllSurfaces {
		out[s] = nil
	}

	// Raw events — the dashboard's cards, the Pages table, funnels, visitors. The
	// predicate is the read paths' own (a counted, non-convicted pageview): the window
	// claims where HUMAN data starts, so a bot's first hit must not move it earlier.
	eventsMin, err := c.firstCountedPageview(ctx, site.ID)
	if err != nil {
		return nil, fmt.Errorf("site data windows: events: %w", err)
	}
	// Imported history — the dashboard's second source. Read only when the loaded row says the
	// site has a visible import (sites.import_through), so every other site pays nothing. An
	// import the history window has entirely passed (its last day before the retention cutoff)
	// shows nothing, so it opens no window either.
	var importFrom string
	if site.ImportThrough != nil {
		cov, err := c.visibleImport(ctx, site.ID)
		if err != nil {
			return nil, fmt.Errorf("site data windows: import: %w", err)
		}
		if cov != nil && (retention == "" || cov.Through >= retention) {
			importFrom = cov.RangeStart
		}
	}

	// The dashboard: the earlier of the two instruments' first days, raised by the retention
	// cutoff. 🔴 Not nested under eventsMin.Valid: an import-only site (no native pageview yet)
	// must still get a window, or the switcher renders its whole imported history as "no data".
	dashFrom, dashWhy := "", FromFirstData
	if eventsMin.Valid {
		dashFrom = eventsMin.Time.In(loc).Format(dayLayout)
	}
	if importFrom != "" && (dashFrom == "" || importFrom < dashFrom) {
		dashFrom, dashWhy = importFrom, FromImport
	}
	if dashFrom != "" {
		from, why := raisedFloor(dashFrom, retention, FromRetention)
		if why == FromFirstData {
			why = dashWhy
		}
		out[SurfaceDashboard] = windowOrNil(from, today, why)
	}

	if eventsMin.Valid {
		eventsFrom, eventsWhy := raisedFloor(eventsMin.Time.In(loc).Format(dayLayout), retention, FromRetention)
		out[SurfacePages] = windowOrNil(eventsFrom, today, eventsWhy)
		out[SurfaceFunnels] = windowOrNil(eventsFrom, today, eventsWhy)
		// VisitorRangeFloor is the identity epoch or the retention cutoff, whichever is
		// later; name which one it is, since the reader's copy differs.
		identityDay := VisitorIdentityEpoch.In(loc).Format(dayLayout)
		visitorFloor := VisitorRangeFloor(site, now).In(loc).Format(dayLayout)
		visitorWhy := FromVisitorIdentity
		if visitorFloor != identityDay {
			visitorWhy = FromRetention
		}
		visitorsFrom, visitorsWhy := raisedFloor(eventsFrom, visitorFloor, visitorWhy)
		if visitorsFrom == eventsFrom {
			visitorsWhy = eventsWhy
		}
		out[SurfaceVisitors] = windowOrNil(visitorsFrom, today, visitorsWhy)
	}

	// Journeys — its own tables, filled overnight, on ClickHouse only (CH_READ_JOURNEYS_READ,
	// journeys_read.go).
	//
	// 🔑 ErrJourneysNotOnPostgres is the one error that is not this request's failure: it means the
	// surface is not on, and cmd/server allows that only where no journeys writer is installed
	// (chjourneys.RequireReadsMatchWriter) — a deployment that stores Journeys nowhere (staging,
	// local development). There the true window is none, and failing here would take every
	// surface's period=all and /data-window down with it. Every other error (ClickHouse down, slow,
	// refusing) still fails the windows, as it always has.
	flowsMin, err := c.journeysFirstDay(ctx, site.ID)
	if errors.Is(err, ErrJourneysNotOnPostgres) {
		flowsMin, err = sql.NullString{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("site data windows: journeys: %w", err)
	}
	if flowsMin.Valid {
		from, why := raisedFloor(flowsMin.String, retention, FromRetention)
		out[SurfaceJourneys] = windowOrNil(from, yesterday, why)
	}

	// Search Console — the same source gate the Search page's own reads apply.
	gscReady, err := c.gscDailySourceReady(ctx, site.ID)
	if err != nil {
		return nil, fmt.Errorf("site data windows: %w", err)
	}
	gscTable := "gsc_data"
	if gscReady {
		gscTable = "gsc_daily"
	}
	if w, err := c.dayColumnWindow(ctx,
		`SELECT to_char(min(date), 'YYYY-MM-DD'), to_char(max(date), 'YYYY-MM-DD') FROM `+gscTable+` WHERE site_id = $1`,
		site.ID); err != nil {
		return nil, fmt.Errorf("site data windows: search: %w", err)
	} else {
		out[SurfaceSearch] = w
	}

	if w, err := c.dayColumnWindow(ctx,
		`SELECT to_char(min(date), 'YYYY-MM-DD'), to_char(max(date), 'YYYY-MM-DD') FROM bing_daily WHERE site_id = $1`,
		site.ID); err != nil {
		return nil, fmt.Errorf("site data windows: bing: %w", err)
	} else {
		out[SurfaceSearchBing] = w
	}

	if w, err := c.dayColumnWindow(ctx,
		`SELECT to_char(min(date), 'YYYY-MM-DD'), to_char(max(date), 'YYYY-MM-DD') FROM bunny_data WHERE site_id = $1`,
		site.ID); err != nil {
		return nil, fmt.Errorf("site data windows: cdn: %w", err)
	} else {
		out[SurfaceCDN] = w
	}

	if w, err := c.dayColumnWindow(ctx,
		`SELECT to_char(min(s.date), 'YYYY-MM-DD'), to_char(max(s.date), 'YYYY-MM-DD')
		   FROM uptime_daily_stats s JOIN uptime_monitors m ON m.id = s.monitor_id
		  WHERE m.site_id = $1`,
		site.ID); err != nil {
		return nil, fmt.Errorf("site data windows: uptime: %w", err)
	} else {
		out[SurfaceUptime] = w
	}

	return out, nil
}

// dayColumnWindow runs a (min, max) query over a DATE column and returns the window,
// or nil when the table holds no row for the site.
func (c *Client) dayColumnWindow(ctx context.Context, query, siteID string) (*DayWindow, error) {
	var from, through sql.NullString
	if err := c.getDB().QueryRowContext(ctx, query, siteID).Scan(&from, &through); err != nil {
		return nil, err
	}
	if !from.Valid || !through.Valid {
		return nil, nil
	}
	return windowOrNil(from.String, through.String, FromFirstData), nil
}
