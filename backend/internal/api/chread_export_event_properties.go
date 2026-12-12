package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-344 — the export's event_properties table through the ClickHouse read router ────────
//
// Plan: handover 35 §1.2 / pulse-backend#1077. database.Client.GetEventPropertyStats
// (stats_event_properties.go) is the export's own leaf — every custom event's property keys and
// values at once, over the whole requested range, under the export's dashboard filters
// unstripped (an event_name filter narrows it, same as every other export table reads
// in.EventFilters/in.PageviewFilters). Its ClickHouse arm (chdash.Client.EventPropertyStatsCH —
// internal/analytics/chdash/event_properties.go's own header comment has the two-scan reasoning,
// the `simpleJSONExtractRaw` constant-key measurement that forced it) is NEW: nothing on the
// dashboard reads this shape today, so unlike chread_event_properties.go's
// GetEventPropertyKeysCH/ValuesCH (the dashboard's own Outbound card, one event name and one key
// at a time) this leaf has no Track A/C sibling to share a flag with — it is wired straight onto
// the export's OWN surface (CHExportSurface, chread_consumers.go), the same shape
// routedTopPagesWithVisitors uses there for a leaf with no SharedBuild card of its own.

// chEventPropertyStatsEligible applies chEventPropertiesEligible's own baseline (no imported
// history in range — event_properties never merges imported data on either engine, which is why
// that is the one import-related check that matters here, same as its Track C sibling) PLUS the
// engine/site/filter checks every other export-routed leaf applies (chListsEligible's identical
// shape). It deliberately does NOT reuse chDashboardRangeEligible: event_properties has no range
// cap of its own on the Postgres side (stats_event_properties.go's SlowQueryTimeout is its only
// budget, and it never dispatches to an HLL rollup the way GetStatsForDateRange can), matching
// the two sibling Track C statements' own precedent — neither of them applies the dashboard's
// range/raw-only gate either, because neither reads the dashboard's own shared-build statement.
func chEventPropertyStatsEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, scope *database.ImportScope) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	if !siteEngineEligible(cfg, siteID) {
		return false
	}
	if len(pf.Dimensions) > 0 {
		if _, ok := compileDashboardFilter(pf.Dimensions, pf.Any); !ok {
			return false
		}
	}
	// The caller's already-loaded scope when it has one (buildSiteExport loads it once for every
	// table), else this read's own. PUL-17: an import span no longer refuses (the leaf merges no
	// imported rows: chEventPropertiesEligible's doc comment); a failed scope load still does.
	if scope == nil {
		if _, err := db.LoadImportScope(ctx, site); err != nil {
			return false
		}
	}
	return chread.Eligible(chread.EligibilityInput{})
}

// chEventPropertyStatsArmTimeout reuses the dashboard engine's own configured CH timeout/
// watermark budget, same as every other router surface in this package
// (chEventPropertiesArmTimeout's own doc comment) — EventPropertyStatsCH's two scans (discover
// keys, then extract) both run inside the ONE timeout this returns, since both are bounded by
// the SAME checkRowGuard call at that method's own start.
func chEventPropertyStatsArmTimeout() (timeout, watermarkBudget time.Duration) {
	return chEventPropertiesArmTimeout()
}

// chEventPropertyStatsArm builds surface "export"'s ClickHouse arm for GetEventPropertyStats:
// compile the dashboard filter once (chListFilterOrNil's own shape, generalised to the export's
// unstripped EventFilters) and call the pinned client's EventPropertyStatsCH, which rewrites the
// compiled "?" fragment onto its own Named parameters itself (bindFilterPlaceholders, the same
// seam FunnelDayStatsCH already uses for its own filterWhere/filterArgs pair).
func chEventPropertyStatsArm(router *chread.Client, siteID string, start, end time.Time, pf database.PageFilters, limit int) func(context.Context) ([]*database.EventPropertyStat, error) {
	var filterWhere string
	var filterArgs []any
	if len(pf.Dimensions) > 0 {
		if compiled, ok := compileDashboardFilter(pf.Dimensions, pf.Any); ok {
			filterWhere, filterArgs = compiled.Where, compiled.Args
		}
	}
	return func(ctx context.Context) ([]*database.EventPropertyStat, error) {
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		timeout, watermarkBudget := chEventPropertyStatsArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return cc.EventPropertyStatsCH(chCtx, siteID, start, end, limit, filterWhere, filterArgs, pf.Events, database.ReadSnapshotAt(chCtx), watermarkBudget)
	}
}

// routedEventPropertyStats runs GetEventPropertyStats through the router under the consumer's
// surface when eligible, else the leaf alone — routedTopPagesWithVisitors' own shape
// (chread_consumers.go), reused here rather than folded into chConsumerListCtx/routedList: this
// leaf shares no SharedBuild card with anything (this file's own header comment), so there is no
// `extract` of a *database.TodayDashboard to plug into routedList's generic form.
func routedEventPropertyStats(ctx context.Context, db any, site *database.Site, start, end time.Time, pf database.PageFilters, limit int, scope *database.ImportScope,
	pgLeaf func(context.Context) ([]*database.EventPropertyStat, error)) ([]*database.EventPropertyStat, error) {
	surface, ok := chConsumer(ctx)
	if !ok {
		if pf.HasEvents() {
			return nil, errEventFilterOnPostgres
		}
		return pgOnlyRead(chIneligibleConsumer(ctx, surface, false), pgLeaf)
	}
	cdb, ok := chConsumerDB(db)
	if !ok || !chEventPropertyStatsEligible(ctx, dashboardEngineConfig(), cdb, site, site.ID, start, end, pf, scope) {
		// Event conditions have no Postgres form: refused, never answered with them left out.
		if pf.HasEvents() {
			return nil, errEventFilterOnPostgres
		}
		return pgOnlyRead(chIneligibleConsumer(ctx, surface, true), pgLeaf)
	}
	arm := chEventPropertyStatsArm(chReadRouter(), site.ID, start, end, pf, limit)
	return routeReadForPage(tagConsumer(ctx, surface, end), pf, pgLeaf, arm)
}
