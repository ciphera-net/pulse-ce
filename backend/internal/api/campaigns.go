package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * GetCampaignsHandler gets campaign statistics for a site
func GetCampaignsHandler(db *database.Client) gin.HandlerFunc {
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

		// * Parse date range (default: last 30 days)
		startDate, endDate, ok := dashboardRange(c, db, site, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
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

		ctx = chCampaignsSurfaceCtx(ctx, db, site, siteID, startDate, endDate, pf, limit)
		campaigns, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.CampaignStat, error) {
				return db.GetCampaigns(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.CampaignStat { return d.Campaigns }))
		if err != nil {
			slog.Error("failed to get campaign stats", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get campaign stats"})
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "campaign", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"campaigns": campaigns, "imported": imported})
	}
}
