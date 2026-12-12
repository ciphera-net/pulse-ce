package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * GetScreenResolutionsHandler gets screen resolution statistics for a site
func GetScreenResolutionsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxStats)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		filters := pf.Dimensions
		if c.IsAborted() {
			return
		}
		filters = database.StripEventNameFilter(filters)
		pf.Dimensions = filters
		ctx, scope, ok := importScope(c, db, site)
		if !ok {
			return
		}

		ctx = chListSurfaceCtx(ctx, db, site, siteID, startDate, endDate, pf, limit)
		stats, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.ScreenResolutionStat, error) {
				return db.GetScreenResolutionStats(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.ScreenResolutionStat { return d.ScreenResolutions }))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get screen resolution stats"})
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "screen_resolution", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"screen_resolutions": stats, "imported": imported})
	}
}

// * GetEntryPagesHandler gets entry pages for a site
func GetEntryPagesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxStats)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		filters := pf.Dimensions
		if c.IsAborted() {
			return
		}
		filters = database.StripEventNameFilter(filters)
		pf.Dimensions = filters
		ctx, scope, ok := importScope(c, db, site)
		if !ok {
			return
		}

		ctx = chListSurfaceCtx(ctx, db, site, siteID, startDate, endDate, pf, limit)
		pages, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.TopPage, error) {
				return db.GetEntryPages(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.TopPage { return d.EntryPages }))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get entry pages"})
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "entry_page", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"pages": pages, "imported": imported})
	}
}

// * GetExitPagesHandler gets exit pages for a site
func GetExitPagesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxStats)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		filters := pf.Dimensions
		if c.IsAborted() {
			return
		}
		filters = database.StripEventNameFilter(filters)
		pf.Dimensions = filters
		ctx, scope, ok := importScope(c, db, site)
		if !ok {
			return
		}

		ctx = chListSurfaceCtx(ctx, db, site, siteID, startDate, endDate, pf, limit)
		pages, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.TopPage, error) {
				return db.GetExitPages(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.TopPage { return d.ExitPages }))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get exit pages"})
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "exit_page", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"pages": pages, "imported": imported})
	}
}

// * GetGoalStatsHandler gets goal/event counts for a site (custom events only, excludes pageview)
func GetGoalStatsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		limit, ok := ParseLimit(c, "limit", 20, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		filters := pf.Dimensions
		if c.IsAborted() {
			return
		}

		ctx, scope, ok := importScope(c, db, site)
		if !ok {
			return
		}
		// imported (native vs imported provenance) is ALWAYS computed from Postgres, unconditionally
		// of which engine answers the counts below (PULSE-282 Track A10's own constraint: "native vs
		// imported split in the wire shape" — chGoalsEligible already refuses ClickHouse outright
		// whenever an import span is in range, so whenever the counts below DO come from ClickHouse,
		// this provenance is already guaranteed to report no imported days).
		imported, err := db.EventsProvenance(ctx, scope, startDate, endDate, len(filters) > 0)
		if err != nil {
			slog.Error("failed to load imported history", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load imported history"})
			return
		}
		ctx = chGoalsSurfaceCtx(ctx, db, site, siteID, startDate, endDate, pf, limit)
		stats, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.GoalCountStat, error) {
				return db.GetGoalCounts(ctx, siteID, startDate, endDate, limit, filters)
			},
			chGoalsArm(chReadRouter(), db, site, siteID, startDate, endDate, pf, limit))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get goal stats"})
			return
		}

		// * imported: the goals card's provenance (PULSE-120 M12-f), as /dashboard serves it in imported_goals.
		c.JSON(http.StatusOK, gin.H{"goal_counts": stats, "imported": imported})
	}
}
