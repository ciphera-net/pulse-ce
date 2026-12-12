package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// GetPageScrollHandler serves an opened page's Scroll depth tab: how far the page's visits scroll,
// for every visit and per device, referrer or country, in one read.
//
// Query: path (default "/"), by (device | referrer | country, default device), and start_date,
// end_date, period and filters exactly as the Pages table reads them. The answer's `all` is the
// dashboard's scroll_depth under the request's filters plus `page is <path>`; each row's `depth` is
// it under those plus `<by> is <value>` (database.PageScrollClickHouseSQL). Values that are NULL or
// empty count in `all` only. At most database.PageScrollRowLimit rows, most visits first.
//
// A ClickHouse read only, under the Pages table's surface (CH_READ_PAGES_TABLE): a request the
// router sends to Postgres is database.ErrPagesListNotOnPostgres, a 500, never an empty answer;
// a ClickHouse failure is classified like every analytics read's (respondAnalyticsReadError).
//
// The read is always filtered (it carries the page), so over DASHBOARD_CH_MAX_RANGE it is the
// filtered raw read the dashboard's own filtered build is, admitted by the same rule
// (chPageScrollEligible) and run under the same two guards (chPagesListArm): a page's scroll depth
// answers on the ranges the dashboard filtered to that page answers on. A range either guard
// refuses has no answer: after the ingest cut that is the router's refusal, a 422 that says to
// choose a shorter range.
func GetPageScrollHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		path := c.Query("path")
		if path == "" {
			path = "/"
		}
		by, ok := AllowlistQuery(c, "by", database.PageScrollDimensions[0], database.PageScrollDimensions)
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
		filters = append(append([]database.DimensionFilter{}, filters...), database.DimensionFilter{Dimension: "page", Operator: "is", Values: []string{path}})

		ctx := chPageScrollSurfaceCtx(c.Request.Context(), db, site, siteID, startDate, endDate, filters)
		out, err := database.RouteRead(ctx,
			database.PagesListNotOnPostgres[*database.PageScrollBreakdown],
			chPagesListArm(chReadRouter(), site, siteID, startDate, endDate, filters, true,
				func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, snapshotAt time.Time, budget time.Duration, where string, args []any) (*database.PageScrollBreakdown, error) {
					return cc.GetPageScrollCH(ctx, in, snapshotAt, budget, where, args, by, database.PageScrollRowLimit)
				}))
		if err != nil {
			slog.Error("failed to get page scroll depth", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get scroll depth")
			return
		}

		c.JSON(http.StatusOK, out)
	}
}
