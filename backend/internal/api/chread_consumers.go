package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-298 Track G — the public API, MCP, exports and growth reports on the read router ────
//
// Plan: an internal note §3 Track G (inventory rows
// C1–C6). No new SQL: every routed call here is a leaf a Track A surface already answers from the
// F4 shared build (chread_stats.go, chread_series.go, chread_lists.go), so this file only decides
// WHICH surface flag governs a call. Each consumer gets its own flag — CH_READ_PUBLIC_API,
// CH_READ_MCP, CH_READ_EXPORT, CH_READ_REPORTS — so one consumer can be rolled back alone.
//
// The consumer is marked once, at its entry point (WithCHConsumer: the public API handlers, the
// MCP tool wrapper, the member export handlers, buildReportPayload), and the shared helpers below
// those entry points (PublicImportedStats, PublicDailySeries, RunBreakdown, …) tag each eligible
// leaf call with that consumer's surface. A call from a context with no consumer mark is never
// routed — the Postgres leaf runs exactly as before — so a helper shared with a Track A route or a
// test never changes behaviour by accident.
//
// Everything the public contract pins sits ABOVE the leaf and is untouched: the public stats
// mapper (MapPublicStats), the MCP output mappers and their frozen schemas, export
// formatting, imported-history provenance (computed from the Postgres-loaded ImportScope; every
// eligibility gate here rejects a range that overlaps imported history, exactly as Track A's do).

// Track G's surface names (CH_READ_<SURFACE>), registered in cmd/server/main.go's
// knownCHReadSurfaces.
const (
	CHPublicAPISurface = "public_api"
	CHMCPSurface       = "mcp"
	CHExportSurface    = "export"
	CHReportsSurface   = "reports"
)

type chConsumerKey struct{}

// WithCHConsumer marks ctx as answering for one Track G consumer. Every eligible leaf call made
// with the returned context (through the helpers in this file) is routed under that consumer's
// own surface flag.
func WithCHConsumer(ctx context.Context, surface string) context.Context {
	return context.WithValue(ctx, chConsumerKey{}, surface)
}

// chConsumer returns the consumer surface ctx was marked with, if any.
func chConsumer(ctx context.Context) (string, bool) {
	s, ok := ctx.Value(chConsumerKey{}).(string)
	return s, ok && s != ""
}

// chConsumerDB returns the concrete client behind a consumer's store interface. The range gate
// (chDashboardRangeEligible) and the lists gate need a *database.Client; every production caller
// passes one, and a test's hand-written store (golden tests, mocks) is simply never routed.
func chConsumerDB(db any) (*database.Client, bool) {
	c, ok := db.(*database.Client)
	return c, ok && c != nil
}

// chUnmarkedConsumerRead names, on pulse_analytics_read_ineligible_total, a read through one of
// this file's helpers from a context carrying no consumer mark (WithCHConsumer) — never routed, so
// Postgres-only (PUL-16 Phase 2 measures it like any other ineligible shape).
const chUnmarkedConsumerRead = "unmarked_consumer"

// chIneligibleConsumer marks ctx as a Postgres-only read for the consumer's surface, or for
// chUnmarkedConsumerRead when ctx carries no consumer mark.
func chIneligibleConsumer(ctx context.Context, surface string, isConsumer bool) context.Context {
	if !isConsumer {
		surface = chUnmarkedConsumerRead
	}
	return analytics.WithIneligible(ctx, surface)
}

// pgOnlyRead runs pgLeaf for a read no ClickHouse arm answers, counting it when ctx carries an
// analytics.WithIneligible mark (PUL-16 Phase 2).
func pgOnlyRead[T any](ctx context.Context, pgLeaf func(context.Context) (T, error)) (T, error) {
	if surface, ok := analytics.IneligibleFrom(ctx); ok {
		return database.RouteIneligible(ctx, surface, pgLeaf)
	}
	return pgLeaf(ctx)
}

// tagConsumer tags ctx with surface and the request's range end (analytics.WithRangeEnd), the same
// pair every Track A *SurfaceCtx helper sets.
func tagConsumer(ctx context.Context, surface string, end time.Time) context.Context {
	return analytics.WithRangeEnd(analytics.WithSurface(ctx, surface), end)
}

// chConsumerStatsCtx is chStatsSurfaceCtx under the consumer's surface: the headline aggregate
// (Get(Filtered)StatsForDateRange) when chStatsEligible holds.
func chConsumerStatsCtx(ctx context.Context, siteID string, start, end time.Time, filters []database.DimensionFilter, scope *database.ImportScope, loc *time.Location) (context.Context, bool) {
	surface, ok := chConsumer(ctx)
	if !ok {
		return chIneligibleConsumer(ctx, surface, false), false
	}
	eligible, d := chStatsGate(ctx, surface, dashboardEngineConfig(), siteID, start, end, database.PageFilters{Dimensions: filters}, scope, loc)
	if !eligible {
		return chIneligibleConsumer(ctx, surface, true), false
	}
	return d.attach(tagConsumer(ctx, surface, end)), true
}

// chConsumerSeriesCtx is chSeriesSurfaceCtx under the consumer's surface — hour/day through the
// raw build, or week/month through per-day state alone (chSeriesEligible's own dispatch; chread.
// Eligible rejects every other interval on the raw side).
func chConsumerSeriesCtx(ctx context.Context, db any, site *database.Site, start, end time.Time, interval string, pf database.PageFilters, scope *database.ImportScope) (context.Context, bool) {
	surface, ok := chConsumer(ctx)
	if !ok {
		return chIneligibleConsumer(ctx, surface, false), false
	}
	cdb, ok := chConsumerDB(db)
	if !ok {
		return chIneligibleConsumer(ctx, surface, true), false
	}
	eligible, d := chSeriesGate(ctx, surface, dashboardEngineConfig(), cdb, site, site.ID, start, end, interval, pf, scope)
	if !eligible {
		return chIneligibleConsumer(ctx, surface, true), false
	}
	return d.attach(tagConsumer(ctx, surface, end)), true
}

// chConsumerListCtx is chListSurfaceCtx under the consumer's surface (limit ≤
// chdash.SharedBuildListLimit, chListsEligible's own rule).
func chConsumerListCtx(ctx context.Context, db any, site *database.Site, start, end time.Time, pf database.PageFilters, limit int) (context.Context, bool) {
	surface, ok := chConsumer(ctx)
	if !ok {
		return chIneligibleConsumer(ctx, surface, false), false
	}
	cdb, ok := chConsumerDB(db)
	if !ok {
		return chIneligibleConsumer(ctx, surface, true), false
	}
	eligible, d := chListsGate(ctx, surface, dashboardEngineConfig(), cdb, site, site.ID, start, end, pf, limit)
	if !eligible {
		return chIneligibleConsumer(ctx, surface, true), false
	}
	return d.attach(tagConsumer(ctx, surface, end)), true
}

// chChannelsLimit is the list size a channels read asks the shared build for. GetChannelStats
// takes no limit — the channel taxonomy is a fixed handful of classes — so the arm reads the whole
// card at the shared build's own size, which always holds every class.
const chChannelsLimit = chdash.SharedBuildListLimit

// routedList runs one list leaf through the router under the consumer's surface when eligible,
// else the leaf alone. extract picks the matching card out of the shared build.
func routedList[T any](ctx context.Context, db any, site *database.Site, start, end time.Time, filters []database.DimensionFilter, limit int,
	pgLeaf func(context.Context) ([]T, error), extract func(*database.TodayDashboard) []T) ([]T, error) {
	return routedListPage(ctx, db, site, start, end, database.PageFilters{Dimensions: filters}, limit, pgLeaf, extract)
}

// routedListPage is routedList for a consumer whose filters may carry event conditions (the member
// export; design an internal note §7). The
// conditions reach the shared build's filtered pass through the gate and the arm, and a read
// ClickHouse cannot take is refused (errEventFilterOnPostgres), never answered by the Postgres leaf
// with them left out (§6.3).
func routedListPage[T any](ctx context.Context, db any, site *database.Site, start, end time.Time, pf database.PageFilters, limit int,
	pgLeaf func(context.Context) ([]T, error), extract func(*database.TodayDashboard) []T) ([]T, error) {
	routed, ok := chConsumerListCtx(ctx, db, site, start, end, pf, limit)
	if !ok {
		if pf.HasEvents() {
			return nil, errEventFilterOnPostgres
		}
		return pgOnlyRead(routed, pgLeaf)
	}
	// isLive=false: none of this file's consumers (public API, MCP, export, growth reports) ever
	// serve a ?minutes= rolling window — chListArm's own doc comment on why this must track the
	// real request does not apply here, because there is no such request to track.
	return routeReadForPage(routed, pf, pgLeaf, chListArm(chReadRouter(), site, site.ID, start, end, pf, limit, false, extract))
}

// routedStats runs the headline aggregate through the router under the consumer's surface when
// eligible, else the leaf alone.
func routedStats(ctx context.Context, site *database.Site, start, end time.Time, filters []database.DimensionFilter, scope *database.ImportScope,
	pgLeaf func(context.Context) (*database.Stats, error)) (*database.Stats, error) {
	routed, ok := chConsumerStatsCtx(ctx, site.ID, start, end, filters, scope, database.SiteLocation(site))
	if !ok {
		return pgOnlyRead(routed, pgLeaf)
	}
	return database.RouteRead(routed, pgLeaf, chStatsArm(chReadRouter(), site, site.ID, start, end, database.PageFilters{Dimensions: filters}))
}

// routedSeries runs a series read through the router under the consumer's surface when eligible,
// else the leaf alone.
func routedSeries(ctx context.Context, db any, site *database.Site, start, end time.Time, interval string, filters []database.DimensionFilter, scope *database.ImportScope,
	pgLeaf func(context.Context) ([]*database.DailyStat, error)) ([]*database.DailyStat, error) {
	return routedSeriesPage(ctx, db, site, start, end, interval, database.PageFilters{Dimensions: filters}, scope, pgLeaf)
}

// routedSeriesPage is routedSeries for a consumer whose filters may carry event conditions
// (routedListPage's rule): an hour or day series takes them on the raw build, and a series
// ClickHouse cannot take with them (a week or month series reads per-day state, which holds no
// visitor to test) is refused, never answered with them left out.
func routedSeriesPage(ctx context.Context, db any, site *database.Site, start, end time.Time, interval string, pf database.PageFilters, scope *database.ImportScope,
	pgLeaf func(context.Context) ([]*database.DailyStat, error)) ([]*database.DailyStat, error) {
	routed, ok := chConsumerSeriesCtx(ctx, db, site, start, end, interval, pf, scope)
	if !ok {
		if pf.HasEvents() {
			return nil, errEventFilterOnPostgres
		}
		return pgOnlyRead(routed, pgLeaf)
	}
	return routeReadForPage(routed, pf, pgLeaf, chSeriesArm(chReadRouter(), site, site.ID, start, end, interval, pf))
}

// routedTopPagesWithVisitors runs the API-key pages export's leaf (GetTopPagesWithVisitors)
// through the router under the consumer's surface when eligible, else the leaf alone (PULSE-236
// C3). Its arm is the Pages table's (chPagesTableArm, B1), not the shared build's pages card: the
// export takes up to LimitMaxPages (1,000) rows, past the shared build's 250, and the Pages table
// builds exactly the requested limit. Both columns the export reads are the Pages table's own:
// pageviews, and visitors counted distinct per path with the same key the leaf uses,
// coalesce(min(visitor_id), session_id). The leaf groups that key per (path, session) and the Pages
// table per (path, visit) — the same value whenever a session's pageviews carry one visitor_id,
// which every row since the 26-08-2026 visitor-identity rollout does. A range reaching back past
// it is over DASHBOARD_CH_MAX_RANGE, and is routed only in the dashboard's two shapes there
// (chPagesTableRangeEligible: per-day state unfiltered, the guarded raw build filtered); the
// Postgres leaf that would otherwise answer it is retired. chPagesTableEligible also rejects any
// range overlapping imported history, so the projected rows' Sources stay "measured" by
// construction. Ties on (pageviews, visitors) are ordered by path, as on every ClickHouse list.
func routedTopPagesWithVisitors(ctx context.Context, db any, site *database.Site, start, end time.Time, filters []database.DimensionFilter, limit int,
	pgLeaf func(context.Context) ([]*database.TopPageWithVisitors, error)) ([]*database.TopPageWithVisitors, error) {
	surface, ok := chConsumer(ctx)
	if !ok {
		return pgOnlyRead(chIneligibleConsumer(ctx, surface, false), pgLeaf)
	}
	cdb, ok := chConsumerDB(db)
	// * The API-key pages export's leaf merges the import's page rows; the Pages table it reads
	// * from has no imported side, so a range whose page rows merge stays on Postgres, counted
	// * "unsupported" (PUL-17, chread_imported.go).
	if !ok || !chPagesTableEligible(ctx, dashboardEngineConfig(), cdb, site, site.ID, start, end, filters,
		importGate{surface: surface, reads: []string{"page"}}) {
		return pgOnlyRead(chIneligibleConsumer(ctx, surface, true), pgLeaf)
	}
	arm := chPagesTableArm(chReadRouter(), site, site.ID, start, end, filters, limit)
	return database.RouteRead(tagConsumer(ctx, surface, end), pgLeaf, func(ctx context.Context) ([]*database.TopPageWithVisitors, error) {
		rows, err := arm(ctx)
		if err != nil {
			return nil, err
		}
		return topPagesWithVisitorsFromPagesTable(rows), nil
	})
}

// topPagesWithVisitorsFromPagesTable keeps the two columns GetTopPagesWithVisitors returns, in the
// Pages table's order. Never nil, like the leaf's own empty result.
func topPagesWithVisitorsFromPagesTable(rows []*database.PageTableRow) []*database.TopPageWithVisitors {
	out := make([]*database.TopPageWithVisitors, 0, len(rows))
	for _, r := range rows {
		out = append(out, &database.TopPageWithVisitors{Path: r.Path, Pageviews: int(r.Pageviews), Visitors: int(r.Visitors)})
	}
	return out
}
