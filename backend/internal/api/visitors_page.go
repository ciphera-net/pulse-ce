package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * The Visitors page in beta (PUL-85, 20-11-2026; flag new-visitors in the frontend): what the
// * roster's endpoints add for it, and its strip. Design and rulings:
// * an internal note ("The build", R98 to R116).
// *
// *   GET /sites/:id/visitors                 filters=, only=converted|went_on|one_page, sort=own_events,
// *                                           include=day (each row's day for the marks, and its own events)
// *   GET /sites/:id/visitors/:key/visits     include=campaign (each visit's first pageview's tags)
// *   GET /sites/:id/visitors/summary         the strip: the range and the period before, same filter
// *
// * A request without the new parameters is answered as it was, byte for byte: the roster's wire
// * gains only omitempty fields.

const (
	visitorsIncludeDay      = "day"
	visitorsIncludeCampaign = "campaign"
)

// parseVisitorsInclude reads include= on an endpoint that answers one extra part, named allowed: true when it was
// asked for. Anything else is a 400 naming the one value it takes.
func parseVisitorsInclude(c *gin.Context, allowed string) (bool, bool) {
	raw := strings.TrimSpace(c.Query("include"))
	if raw == "" {
		return false, true
	}
	asked := false
	for _, name := range strings.Split(raw, ",") {
		if strings.TrimSpace(name) != allowed {
			BadRequest(c, "include must be "+allowed)
			return false, false
		}
		asked = true
	}
	return asked, true
}

// parseVisitorOnly reads only= (a quick tab): absent is every visitor, anything else must be one of
// database.VisitorOnlyValues.
func parseVisitorOnly(c *gin.Context) (database.VisitorOnly, bool) {
	raw := strings.TrimSpace(c.Query("only"))
	if raw == "" {
		return "", true
	}
	if _, ok := AllowlistString(raw, "only", database.VisitorOnlyValues); !ok {
		BadRequest(c, "only must be one of: "+strings.Join(database.VisitorOnlyValues, ", "))
		return "", false
	}
	return database.VisitorOnly(raw), true
}

// attachVisitorDays sets each row's day for the marks (its visits, each its steps in the trail's shape, under the
// trail's collection settings) and, where the list did not count them itself, its own events. The day is read over the
// rows' own span (database.VisitorDaySpan), never the whole range.
func attachVisitorDays(ctx context.Context, db *database.Client, site *database.Site, rows []database.VisitorListRow, keys []string) error {
	start, end, ok := database.VisitorDaySpan(rows)
	if !ok {
		return nil
	}
	days, err := db.VisitorDays(ctx, site.ID, keys, start, end)
	if err != nil {
		return err
	}
	for i := range rows {
		day, ok := days[rows[i].VisitorKey]
		if !ok {
			continue
		}
		if rows[i].OwnEvents == nil {
			own := day.OwnEvents
			rows[i].OwnEvents = &own
		}
		for v := range day.Visits {
			applyTrailSettings(day.Visits[v].Steps, site)
		}
		rows[i].Day = day.Visits
	}
	return nil
}

// visitorPreviousRange is the period before [start, end], of the same length. A range of whole site-local days (a
// local midnight to the end of a local day, as every calendar preset and start_date/end_date resolve) moves by
// calendar days, as the dashboard's previousDateRange does (pulse lib/hooks/periodUrl.ts): the same number of days,
// ending the day before the range starts, so a DST change inside either window never makes them differ by a day. Any
// other range (a rolling window: 1h, 24h, minutes=) moves by its own duration.
func visitorPreviousRange(start, end time.Time, loc *time.Location) (time.Time, time.Time) {
	s, e := start.In(loc), end.In(loc)
	startDay := time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, loc)
	endDay := time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, loc)
	if start.Equal(startDay) && end.Equal(endOfLocalDay(endDay)) {
		days := int(time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, time.UTC).Sub(
			time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC)).Hours() / 24)
		prevEnd := startDay.AddDate(0, 0, -1)
		return prevEnd.AddDate(0, 0, -days), endOfLocalDay(prevEnd)
	}
	span := end.Sub(start)
	before := start.Add(-time.Microsecond)
	return before.Add(-span), before
}

// GetVisitorsSummaryHandler serves GET /sites/:id/visitors/summary: the Visitors page's strip. The range's figures and
// the period before's, both under the same filter (the quick tab never narrows the strip): visitors, pageviews, visits,
// the seconds of every visit with a measured time, and Converted, the visitors who fired one of the site's NAMED
// events (R114), null when the site has named none. previous is null when the period before reaches back past the
// visitor floor (part of it could not be counted) or the range is empty.
func GetVisitorsSummaryHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := resolveVisitorScope(c, db)
		if !ok {
			return
		}
		filters, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		named, err := db.NamedEventNames(c.Request.Context(), scope.site.ID)
		if err != nil {
			slog.Error("visitors: summary: named events failed", "error", err, "siteID", scope.site.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load the summary"})
			return
		}

		ctx := chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID)
		q := database.VisitorScopedQuery{SiteID: scope.site.ID, Timezone: scope.site.Timezone, Start: scope.start, End: scope.end,
			Filters: filters, Named: named}
		prevStart, prevEnd := visitorPreviousRange(scope.start, scope.end, database.SiteLocation(scope.site))
		compared := !scope.empty && !prevStart.Before(scope.floor)

		current := emptyVisitorSummary(named)
		var previous *database.VisitorSummary
		g, gctx := errgroup.WithContext(ctx)
		if !scope.empty {
			g.Go(func() error {
				s, err := db.VisitorSummary(gctx, q)
				current = s
				return err
			})
		}
		if compared {
			pq := q
			pq.Start, pq.End = prevStart, prevEnd
			g.Go(func() error {
				s, err := db.VisitorSummary(gctx, pq)
				previous = &s
				return err
			})
		}
		if err := g.Wait(); err != nil {
			slog.Error("visitors: summary failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load the summary")
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"current":       current,
			"previous":      previous,
			"named_events":  len(named),
			"range_floor":   scope.floor.UTC().Format(time.RFC3339),
			"site_timezone": scope.site.Timezone,
		})
	}
}

// emptyVisitorSummary is the figures of a range with nothing in it: zeros, no seconds, and Converted 0 when the site
// has named an event (nil when it has not, as VisitorSummary answers).
func emptyVisitorSummary(named []string) database.VisitorSummary {
	out := database.VisitorSummary{}
	if len(named) > 0 {
		zero := 0
		out.Converted = &zero
	}
	return out
}
