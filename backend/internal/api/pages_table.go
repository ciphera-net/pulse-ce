package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * GetPagesTableHandler serves the Pages surface: one enriched row per path.
// *
// * Member-strict (verifySiteOwnership), like every other dimension breakdown.
// * It is deliberately NOT on PublicShareRoutes — the anonymous share surface
// * already exposes top/entry/exit pages inside /dashboard at a fixed 10 rows,
// * and widening that is a privacy decision taken on purpose in routes.go, not a
// * side effect of adding a handler here.
// *
// * ⚠️ The default limit is 10 to match every sibling, but a Pages TAB is the one
// * caller that legitimately wants the long tail: production's busiest site has
// * 520 distinct paths and only 49.3% of its pageviews in the top 10. The cap is
// * LimitMaxPages (1000), the same ceiling GetTopPages already allows — not
// * LimitMaxStats (100), which is what entry/exit pages use and would silently
// * truncate the tail this surface exists to show.
func GetPagesTableHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		includeHours, ok := parsePagesTableInclude(c)
		if !ok {
			return
		}

		startDate, endDate, ok := memberRange(c, db, site, database.SurfacePages, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		filters, ok := ParseFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}
		filters = database.StripEventNameFilter(filters)

		// PULSE-236 B1: the read router (chread_pages_table.go) — ClickHouse when CH_READ_PAGES_TABLE
		// is on and this request is eligible, the unchanged Postgres leaf otherwise and on any error.
		ctx := chPagesTableSurfaceCtx(c.Request.Context(), db, site, siteID, startDate, endDate, filters)
		pages, err := database.RouteRead(ctx,
			func(ctx context.Context) ([]*database.PageTableRow, error) {
				return db.GetPagesTable(ctx, siteID, startDate, endDate, limit, filters)
			},
			chPagesTableArm(chReadRouter(), site, siteID, startDate, endDate, filters, limit))
		if err != nil {
			// The analytics reads' own answer: a range this read cannot build is a 422 that says so,
			// ClickHouse being down a 503, anything else the 500. A refusal used to be a 500 here,
			// which the Pages page shows as "usually temporary".
			slog.Error("failed to get pages table", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get pages")
			return
		}

		// 🔴 The trend is a SEPARATE read and it is allowed to fail on its own.
		// page_daily is a convenience here, not the metric: if the rollup is
		// unavailable the table still answers the question it was asked, with
		// empty trends and null deltas. Failing the whole request because a
		// sparkline could not be drawn would take the surface down for a
		// decoration. The error is logged, never swallowed silently.
		//
		// PUL-17 Phase 2: tagged with its own surface, so CH_READ_PAGE_TRENDS (on; cmd/server
		// refuses it off while the writer is installed) reads ClickHouse's pulse.page_daily —
		// page_daily's only store — whichever engine served the table above. Every request shape
		// is eligible (database.pageTrendPoints): the rollup carries no imported history and no
		// filter applies to it.
		trendCtx := analytics.WithSurface(c.Request.Context(), database.CHPageTrendsSurface)
		if err := db.AttachPageTrends(trendCtx, siteID, pages, startDate, endDate); err != nil {
			slog.Error("failed to attach page trends", "error", err, "siteID", siteID)
		}

		// The hours (include=hours, a one-day range only) are a third read, allowed to fail on
		// their own like the trend: logged, and the table answers without them. Run under the
		// table's surface, from the raw rows of the same range and filter, whichever arm answered
		// the table above.
		if includeHours && len(pages) > 0 && database.IsOneLocalDay(startDate, endDate, database.SiteLocation(site)) {
			if err := attachPageHours(ctx, site, siteID, startDate, endDate, filters, pages); err != nil {
				slog.Error("failed to attach page hours", "error", err, "siteID", siteID)
			}
		}

		c.JSON(http.StatusOK, gin.H{"pages": pages})
	}
}

// pagesTableIncludeHours is the one name the Pages table's include parameter recognises.
const pagesTableIncludeHours = "hours"

// parsePagesTableInclude reads the Pages table's optional include parameter: a comma-separated
// list of names, of which only "hours" exists. An empty list includes nothing; an unknown name is
// a 400.
func parsePagesTableInclude(c *gin.Context) (hours bool, ok bool) {
	raw := c.Query("include")
	if raw == "" {
		return false, true
	}
	for _, name := range strings.Split(raw, ",") {
		switch strings.TrimSpace(name) {
		case pagesTableIncludeHours:
			hours = true
		default:
			BadRequest(c, "include must be a comma-separated list of: "+pagesTableIncludeHours)
			return false, false
		}
	}
	return hours, true
}

// attachPageHours reads the rows' pageviews by site-local hour (chdash.GetPageHoursCH) and sets
// each row's Hours. ctx is the table's own, already tagged or marked by chPagesTableSurfaceCtx for
// the same range and filters. On error no row carries hours.
func attachPageHours(ctx context.Context, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter, pages []*database.PageTableRow) error {
	paths := make([]string, len(pages))
	for i, p := range pages {
		paths[i] = p.Path
	}
	points, err := database.RouteRead(ctx,
		database.PagesListNotOnPostgres[[]database.PageHourPoint],
		chPagesListArm(chReadRouter(), site, siteID, start, end, filters, false,
			func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, snapshotAt time.Time, budget time.Duration, where string, args []any) ([]database.PageHourPoint, error) {
				return cc.GetPageHoursCH(ctx, in, snapshotAt, budget, where, args, paths)
			}))
	if err != nil {
		return err
	}
	return database.AttachPageHours(pages, points)
}
