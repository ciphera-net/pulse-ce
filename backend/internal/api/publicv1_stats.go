package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
)

// * publicPeriods are the relative ranges the API accepts.
// *
// * A deliberate subset of ResolvePeriod's vocabulary. The dashboard also knows
// * 1h, 24h, today, yesterday and week; publishing all of them would commit us
// * to every one for 24 months in exchange for guesses about which anyone
// * wants. Adding a period later is additive, removing one is not.
var publicPeriods = map[string]bool{
	"7d":    true,
	"30d":   true,
	"month": true,
	"year":  true,
}

// * defaultPublicPeriod is what a caller gets for asking with no range at all.
// * The resolved dates come back in meta.range regardless, so a default is
// * never silent — the response says exactly which days it covered.
const defaultPublicPeriod = "7d"

// * PublicStatsStore is the slice of the database client the aggregate needs:
// * the reads, and the imported-history scope they merge against (M4).
type PublicStatsStore interface {
	SiteAccessStore
	ImportScopeLoader
	GetStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*database.Stats, error)
	GetFilteredStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) (*database.Stats, error)
}

// * RealtimeReader answers "who is on the site right now" for every live surface: the orb, the live
// * pages list, share links, this API's /realtime, MCP and the Analyst. LivePresence implements it
// * (live_presence.go): ClickHouse with the realtime view's visibility, the Redis presence list only
// * as its fallback. Both methods take the request context, which *realtime.Tracker's do not, so the
// * raw Redis list (which keeps a session Cerberus convicted after counting it) cannot be wired in.
type RealtimeReader interface {
	GetActiveVisitorsCount(ctx context.Context, siteID string) (int, error)
	GetActiveVisitorsByPage(ctx context.Context, siteID string, limit int) ([]realtime.PageVisitors, error)
}

// * APIKeyStatsHandler returns a whole-site aggregate over a date range.
// *
// * Relative periods are resolved HERE, in the site's timezone, and echoed back.
// * A client resolving "the last 7 days" locally would use its own timezone and
// * silently disagree with the dashboard — the same query returning different
// * numbers depending on where it ran, with nothing in the response to reveal
// * it. The server owns timezone-sensitive computation; the echo is what lets
// * the caller print what it actually asked for.
func APIKeyStatsHandler(db PublicStatsStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifyAPIKeySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		start, end, rng, ok := resolvePublicRange(c, EffectiveSiteTimezone(site))
		if !ok {
			return
		}

		filters, ok := ParsePublicFilters(c)
		if !ok {
			return
		}

		// * The numbers and meta.imported come from one imported-history
		// * scope, so the field cannot claim a day the numbers left out, or
		// * the reverse (PublicImportedStats). A filter never merges imported
		// * days (they hold no visits to select from).
		stats, imported, err := PublicImportedStats(WithCHConsumer(c.Request.Context(), CHPublicAPISurface), db, site, start, end, filters)
		if err != nil {
			slog.Error("public api: stats query failed", "error", err, "site_id", site.ID)
			publicV1ServerError(c, "stats_query_failed", "Failed to load stats")
			return
		}
		if stats == nil {
			// * No result and no error is a broken store contract, never "no data":
			// * answering it with nulls would publish numbers nobody measured.
			slog.Error("public api: stats query returned no result", "site_id", site.ID)
			publicV1ServerError(c, "stats_query_failed", "Failed to load stats")
			return
		}

		// * Nothing is withheld (D8, 21-10-2026): meta.suppressed is always false
		// * and min_cell_size is omitted, as /breakdown has always done.
		meta := publicv1.Meta{Range: &rng, Imported: imported}
		c.JSON(http.StatusOK, publicv1.StatsEnvelope{Data: MapPublicStats(*stats), Meta: meta})
	}
}

// * APIKeyRealtimeHandler returns the live visitor count and its busiest pages.
// *
// * It accepts NO filters, permanently. A filtered five-minute window is the
// * shortest path from "aggregates only" to describing one person's current
// * session, so the parameter is refused outright: since D8 (21-10-2026) no floor
// * would catch a small filtered slice. Refusing loudly rather than ignoring:
// * a silently dropped filter would have the caller believing a number that
// * answers a different question.
func APIKeyRealtimeHandler(db SiteAccessStore, tracker RealtimeReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		if len(c.QueryArray("filter")) > 0 {
			publicV1BadRequest(c, "filters_not_supported_on_realtime",
				"The realtime endpoint does not accept filters. A filtered five-minute window describes individual visitors rather than a population, so the parameter is refused rather than ignored.")
			return
		}

		site := verifyAPIKeySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		limit, ok := ParseLimit(c, "limit", 20, LimitMin, 100)
		if !ok {
			return
		}

		if tracker == nil {
			// * No reader is wired (main always wires LivePresence; a test may
			// * not). Without one there is no answer, and returning zero would
			// * be a wrong one: a visible failure beats stale or invented data.
			publicV1Error(c, http.StatusServiceUnavailable, publicv1.ErrorTypeServerError,
				"realtime_unavailable", "Realtime data is temporarily unavailable. Please retry shortly.")
			return
		}

		visitors, err := tracker.GetActiveVisitorsCount(c.Request.Context(), site.ID)
		if err != nil {
			slog.Error("public api: realtime count failed", "error", err, "site_id", site.ID)
			publicV1Error(c, http.StatusServiceUnavailable, publicv1.ErrorTypeServerError,
				"realtime_unavailable", "Realtime data is temporarily unavailable. Please retry shortly.")
			return
		}

		pages, err := tracker.GetActiveVisitorsByPage(c.Request.Context(), site.ID, limit)
		if err != nil {
			// * The count is the headline and it succeeded. Failing the whole
			// * response because the breakdown did would be worse than
			// * returning the number with an empty, honestly-empty list.
			slog.Warn("public api: realtime page breakdown failed", "error", err, "site_id", site.ID)
			pages = nil
		}

		converted := make([]publicv1.PathVisitors, 0, len(pages))
		for _, p := range pages {
			converted = append(converted, publicv1.PathVisitors{Path: p.Path, Visitors: p.Visitors})
		}

		// * Every page is listed whatever its count: the five-visitor floor on top
		// * paths was removed from every surface on 21-10-2026 (D8). meta stays,
		// * with suppressed false and no suppressed_rows/suppressed_total.
		c.JSON(http.StatusOK, publicv1.RealtimeEnvelope{
			Data: publicv1.Realtime{Visitors: visitors, TopPaths: converted},
			Meta: publicv1.Meta{},
		})
	}
}

// * resolvePublicRange turns period= or from/to into absolute instants plus the
// * echo that goes back in meta.
// *
// * period and explicit dates are mutually exclusive rather than one silently
// * winning: a caller sending both has a bug, and answering one of them hides
// * it behind plausible numbers.
func resolvePublicRange(c *gin.Context, timezone string) (time.Time, time.Time, publicv1.Range, bool) {
	start, end, rng, perr := ResolvePublicRangeValues(c.Query("period"), c.Query("from"), c.Query("to"), timezone)
	if perr != nil {
		publicV1BadRequest(c, perr.Code, perr.Message)
		return time.Time{}, time.Time{}, publicv1.Range{}, false
	}
	return start, end, rng, true
}

// * ResolvePublicRangeValues is resolvePublicRange over plain values, so a
// * caller whose range arrives as JSON (an MCP tool) resolves it identically —
// * server-side, in the site's timezone, echoed back.
func ResolvePublicRangeValues(period, from, to, timezone string) (time.Time, time.Time, publicv1.Range, *PublicError) {
	if period != "" && (from != "" || to != "") {
		return time.Time{}, time.Time{}, publicv1.Range{}, badRequest("conflicting_range",
			"Use either period, or from and to — not both.")
	}

	if from == "" && to == "" {
		if period == "" {
			period = defaultPublicPeriod
		}
		if !publicPeriods[period] {
			return time.Time{}, time.Time{}, publicv1.Range{}, badRequest("unknown_period",
				"period must be one of: 7d, 30d, month, year. Use from and to for any other range.")
		}
		start, end, err := ResolvePeriod(period, timezone)
		if err != nil {
			return time.Time{}, time.Time{}, publicv1.Range{}, badRequest("unknown_period", err.Error())
		}
		return start, end, publicv1.Range{
			From:     FormatDateInTimezone(start, timezone),
			To:       FormatDateInTimezone(end, timezone),
			Timezone: timezone,
			Period:   period,
		}, nil
	}

	// * Reuses the export path's parser rather than a second copy: it already
	// * carries the 366-day cap and the inverted-range check that a swapped
	// * from/to would otherwise turn into a silent empty result.
	start, end, err := ParseDateRange(from, to, timezone)
	if err != nil {
		return time.Time{}, time.Time{}, publicv1.Range{}, badRequest("invalid_date_range", err.Error())
	}
	return start, end, publicv1.Range{
		From:     FormatDateInTimezone(start, timezone),
		To:       FormatDateInTimezone(end, timezone),
		Timezone: timezone,
	}, nil
}
