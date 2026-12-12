package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * JourneyQueryStore is the minimal DB interface for user journey handlers: the site check and the
// * data window. The Journeys rows themselves are read through journeysReader (ClickHouse only).
type JourneyQueryStore interface {
	SiteAccessStore
	DataWindowReader
}

// * Ensure *database.Client implements JourneyQueryStore at compile time.
var _ JourneyQueryStore = (*database.Client)(nil)

// journeysReader is the two Journeys reads the handlers serve. routedJourneysReader (production)
// sends each through the read router under journeys_read (chread_journeys.go); the handler tests
// substitute a fake to pin what a request threads into the read.
type journeysReader interface {
	EntryPoints(ctx context.Context, siteID string, startDate, endDate time.Time, pf database.PageFilters) ([]*database.EntryPoint, error)
	Flow(ctx context.Context, siteID string, startDate, endDate time.Time, depth int, entryPath string, pf database.PageFilters) (database.JourneyFlow, error)
}

// * ParseJourneyFilters parses the `filters` param for the journeys endpoints: the dimensions the
// * journeys store keeps per session (country, device, referrer on journey_flows) and any event
// * condition (applied on journey_flows.session_id; design 15-11-2026-event-and-outbound-link-filter-
// * design.md §7). On another dimension it writes a 400 with a supported_dimensions hint, aborts the
// * request, and returns the zero value — callers must check c.IsAborted() before proceeding. Format
// * errors surface via the shared ParsePageFilters.
func ParseJourneyFilters(c *gin.Context) database.PageFilters {
	pf, ok := ParsePageFilters(c)
	if !ok {
		// ParsePageFilters has written the 400 but does not abort, and this function's callers stop on
		// c.IsAborted(): without the Abort they carried on, read the journeys unfiltered and wrote a
		// second body after the 400 (measured 16-11-2026 with an event condition: the 400's JSON
		// followed by "Failed to get journey flow"; a malformed filter did the same).
		c.Abort()
		return database.PageFilters{}
	}
	if c.IsAborted() {
		return database.PageFilters{}
	}
	for _, f := range pf.Dimensions {
		if !database.ValidJourneyDimension(f.Dimension) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
				"error":                "Unsupported journey filter dimension: " + f.Dimension,
				"supported_dimensions": database.JourneyFilterDimensions,
			})
			return database.PageFilters{}
		}
	}
	return pf
}

// GetJourneyFlowHandler returns the Journeys Sankey bounded on the server (PUL-17, Option B of the
// options round; an internal note §12.9): per column its exact
// totals and its top database.JourneyFlowTopPages pages, and the drawn hops as index-encoded links.
// The body is bounded by the depth alone. It replaced GET /sites/:id/journeys/transitions, which
// returned every distinct (step, from, to) key in range and was deleted once the frontend read this
// route (§12.10).
//
// A request reads as /transitions read it — the member-strict site check, the range
// (start_date/end_date or period, resolved in the site's timezone), entry_path and the journeys
// filters (a 400 naming the supported dimensions for any other one) — with two differences:
//   - depth is clamped to [2, 6], the UI's Depth switcher, where /transitions took up to 10. A
//     larger value is clamped, a smaller one raised, and a value that is not a number reads as the
//     default, parseIntParam's rule: never a 400.
//   - min_sessions is not read. Every total here is exact and the cut is the top 50, so a floor
//     would only hide sessions (Option C of the round, rejected); the UI only ever sent 1.
//
// Routed under journeys_read like the other Journeys reads (chread_journeys.go).
func GetJourneyFlowHandler(db JourneyQueryStore) gin.HandlerFunc {
	return journeyFlowHandler(db, routedJourneysReader{})
}

func journeyFlowHandler(db JourneyQueryStore, reads journeysReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		startDate, endDate, ok := memberRange(c, db, site, database.SurfaceJourneys, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		depth := parseIntParam(c.DefaultQuery("depth", strconv.Itoa(database.JourneyFlowDefaultDepth)), database.JourneyFlowDefaultDepth,
			database.JourneyFlowMinDepth, database.JourneyFlowMaxDepth)
		entryPath := c.Query("entry_path")

		pf := ParseJourneyFilters(c)
		if c.IsAborted() {
			return
		}

		flow, err := reads.Flow(c.Request.Context(), siteID, startDate, endDate, depth, entryPath, pf)
		if err != nil {
			respondAnalyticsReadError(c, err, "Failed to get journey flow")
			return
		}

		c.JSON(http.StatusOK, flow)
	}
}

// * GetJourneyEntryPointsHandler returns the most common entry pages for sessions.
func GetJourneyEntryPointsHandler(db JourneyQueryStore) gin.HandlerFunc {
	return journeyEntryPointsHandler(db, routedJourneysReader{})
}

func journeyEntryPointsHandler(db JourneyQueryStore, reads journeysReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		startDate, endDate, ok := memberRange(c, db, site, database.SurfaceJourneys, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf := ParseJourneyFilters(c)
		if c.IsAborted() {
			return
		}

		entries, err := reads.EntryPoints(c.Request.Context(), siteID, startDate, endDate, pf)
		if err != nil {
			respondAnalyticsReadError(c, err, "Failed to get entry points")
			return
		}

		// * Return empty array instead of null when no results.
		if entries == nil {
			entries = []*database.EntryPoint{}
		}

		c.JSON(http.StatusOK, gin.H{"entry_points": entries})
	}
}

// * parseIntParam parses a string to int with a default, clamping to min (and max if > 0).
func parseIntParam(raw string, defaultVal, min, max int) int {
	val, err := strconv.Atoi(raw)
	if err != nil {
		return defaultVal
	}
	if val < min {
		val = min
	}
	if max > 0 && val > max {
		val = max
	}
	return val
}
