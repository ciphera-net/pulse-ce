package api

import (
	"context"
	"encoding/csv"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * ExportDailyHandler exports daily time-series stats for a site as CSV or JSON.
// * Query params: from (YYYY-MM-DD), to (YYYY-MM-DD), format (csv|json).
func ExportDailyHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		// * The member export keeps full fidelity: the caller is the controller's
		// * own staff reading their own data, same as the dashboard.
		c.Request = c.Request.WithContext(WithCHConsumer(c.Request.Context(), CHExportSurface))
		writeDailyExport(c, db, site, false)
	}
}

// * APIKeyExportDailyHandler is the same export behind an API key.
// *
// * It exists as a separate handler purely to swap the authorization step:
// * verifySiteAccess authorizes on organizationID and falls through to is_public,
// * neither of which is correct for a scoped credential. The body below is shared,
// * so the CSV columns cannot drift between the two surfaces.
func APIKeyExportDailyHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifyAPIKeySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		// * The key path publishes the same rows as the member export: the floor that
		// * withheld a small day's per-session metrics here was removed from every
		// * surface on 21-10-2026 (D8). It still sends the two headers it always sent
		// * (writeDailyExport), because the public contract is additive-only.
		c.Request = c.Request.WithContext(WithCHConsumer(c.Request.Context(), CHPublicAPISurface))
		writeDailyExport(c, db, site, true)
	}
}

// * writeDailyExport renders the daily time-series export for an already-authorized
// * site. Authorization is the caller's job and is deliberately not repeated here.
// * keyPath adds the API-key surface's two compatibility headers (see below); the
// * rows are the same on both paths.
func writeDailyExport(c *gin.Context, db *database.Client, site *database.Site, keyPath bool) {
	{
		startDate, endDate, err := parseDateRangeExport(c, site.Timezone)
		if err != nil {
			BadRequest(c, err.Error())
			return
		}

		// * One imported-history scope for the rows, their instrument and the
		// * X-Pulse-Imported-* headers (PublicDailySeries), so they describe the
		// * same days. The series is the site's own zone, as it always was.
		stats, imported, span, err := PublicDailySeries(c.Request.Context(), db, site, startDate, endDate)
		if err != nil {
			slog.Error("export: failed to fetch daily stats", "error", err, "siteID", site.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch stats"})
			return
		}

		// This body also serves the API-key surface (/api/public/v1), whose output
		// is a 24-month additive-only contract. The internal DailyStat now carries
		// nullable averages (nil = not measured, F11) and true-instant bucket
		// timestamps (site offset attached, F10); this export has published zeros
		// and date-at-UTC-midnight since Phase 1, so both are converted back HERE,
		// at the boundary, and nowhere else. The `date` field is a calendar DATE
		// encoded as midnight-Z — its day is correct read as a date; only a client
		// misreading it as an instant ever saw a shifted value.
		//
		// The metric fields are pointers so an imported day can report them as
		// null (see the loop). Unmeasured values stay 0 on a Pulse-measured day,
		// so its rows are byte-identical to what this surface has always
		// published. (Until 21-10-2026 the key path also nulled the metrics of a
		// day under five visitors; D8 removed that floor.)
		zeroWhenNil := func(p *float64) *float64 {
			if p == nil {
				z := 0.0
				return &z
			}
			v := *p
			return &v
		}
		type dailyExportRow struct {
			Date               string   `json:"date"`
			Pageviews          int      `json:"pageviews"`
			Visitors           int      `json:"visitors"`
			BounceRate         *float64 `json:"bounce_rate"`
			AvgDuration        *float64 `json:"avg_duration"`
			AvgScrollDepth     *float64 `json:"avg_scroll_depth"`
			AvgVisibleDuration *float64 `json:"avg_visible_duration"`
			// Instrument (M4, JSON only — the CSV columns are a published
			// contract): "imported" for a day inside the imported span, even one
			// the source counted nobody on; "measured" for every other day.
			Instrument string `json:"instrument"`
		}
		rowsOut := make([]dailyExportRow, 0, len(stats))
		for _, row := range stats {
			out := dailyExportRow{
				Date:               row.Date.Format("2006-01-02") + "T00:00:00Z",
				Pageviews:          row.Pageviews,
				Visitors:           row.Visitors,
				BounceRate:         zeroWhenNil(row.BounceRate),
				AvgDuration:        zeroWhenNil(row.AvgDuration),
				AvgScrollDepth:     zeroWhenNil(row.AvgScrollDepth),
				AvgVisibleDuration: zeroWhenNil(row.AvgVisibleDuration),
				Instrument:         dayInstrument(span, row.Date.Format("2006-01-02")),
			}
			// * An imported day has counts but no Pulse-measured session to
			// * average (ruling D2: rates are Pulse-measured only), so its
			// * rates are NOT REPORTED: null in JSON, an empty CSV cell. The zero
			// * above is only honest for a day nobody visited; next to an imported
			// * day's visitors it would claim a 0% bounce rate that nobody
			// * measured. It is not a withheld value, and never was.
			if out.Instrument == publicv1.InstrumentImported {
				out.BounceRate = nil
				out.AvgDuration = nil
				out.AvgScrollDepth = nil
				out.AvgVisibleDuration = nil
			}
			rowsOut = append(rowsOut, out)
		}

		// The key path always sent these two headers (CSV has nowhere to put a meta
		// object), and its contract is additive-only, so they stay, saying what is
		// now always true: no minimum cell size, nothing withheld. pulse-cli prints
		// its withheld-days note only on a non-zero count.
		if keyPath {
			c.Header("X-Pulse-Min-Cell-Size", "0")
			c.Header("X-Pulse-Suppressed-Day-Metrics", "0")
		}
		setImportedHeaders(c, imported)

		fmtMetric := func(p *float64) string {
			if p == nil {
				return ""
			}
			return fmt.Sprintf("%.1f", *p)
		}

		format := c.DefaultQuery("format", "csv")
		switch format {
		case "csv":
			c.Header("Content-Type", "text/csv; charset=utf-8")
			c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=pulse-daily-%s.csv", time.Now().Format("2006-01-02")))
			w := csv.NewWriter(c.Writer)
			_ = w.Write([]string{"date", "pageviews", "visitors", "bounce_rate", "avg_duration", "avg_scroll_depth", "avg_visible_duration"})
			for _, row := range rowsOut {
				_ = w.Write([]string{
					row.Date[:10],
					strconv.Itoa(row.Pageviews),
					strconv.Itoa(row.Visitors),
					fmtMetric(row.BounceRate),
					fmtMetric(row.AvgDuration),
					fmtMetric(row.AvgScrollDepth),
					fmtMetric(row.AvgVisibleDuration),
				})
			}
			w.Flush()

		case "json":
			c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=pulse-daily-%s.json", time.Now().Format("2006-01-02")))
			c.JSON(http.StatusOK, rowsOut)

		default:
			BadRequest(c, "Unsupported format. Use csv or json.")
		}
	}
}

// * ExportPagesHandler exports top pages for a site as CSV or JSON.
// * Query params: from (YYYY-MM-DD), to (YYYY-MM-DD), format (csv|json), limit (1-1000).
func ExportPagesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		c.Request = c.Request.WithContext(WithCHConsumer(c.Request.Context(), CHExportSurface))
		writePagesExport(c, db, site)
	}
}

// * PublicPagesStore is the slice of the database client the key-path top-pages
// * export needs. Narrow, like the rest of this surface, so the export can be
// * tested against constructed rows rather than against whatever a live
// * database happens to contain today.
type PublicPagesStore interface {
	SiteAccessStore
	DimensionProvenanceStore
	GetTopPagesWithVisitors(ctx context.Context, siteID string, startDate, endDate time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPageWithVisitors, error)
}

// * APIKeyExportPagesHandler is the top-pages export behind an API key.
// *
// * Unlike the daily export, this one does NOT share a body with the dashboard:
// * the key path takes the public `filter=` syntax and its two-dimension cap
// * (writeAPIKeyPagesExport). Until 21-10-2026 it also withheld a filtered row
// * under five visitors; D8 removed that floor from every surface, so every row
// * the query returns is published.
func APIKeyExportPagesHandler(db PublicPagesStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifyAPIKeySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		// PULSE-236 C3: the public API consumer, as on the key daily export — the leaf below is
		// routed under CH_READ_PUBLIC_API when the request is eligible (routedTopPagesWithVisitors).
		c.Request = c.Request.WithContext(WithCHConsumer(c.Request.Context(), CHPublicAPISurface))
		writeAPIKeyPagesExport(c, db, site)
	}
}

// * writeAPIKeyPagesExport renders the top-pages export for a key caller.
// *
// * Two differences from the dashboard body, both of them the point: the
// * internal `filters=v2:` DSL is refused in favour of the public `filter=`
// * syntax, and the two-dimension cap applies.
func writeAPIKeyPagesExport(c *gin.Context, db PublicPagesStore, site *database.Site) {
	if refuseLegacyFilterParam(c) {
		return
	}

	startDate, endDate, err := parseDateRangeExport(c, EffectiveSiteTimezone(site))
	if err != nil {
		publicV1BadRequest(c, "invalid_date_range", err.Error())
		return
	}

	limit, ok := ParseLimit(c, "limit", 100, LimitMin, LimitMaxPages)
	if !ok {
		return
	}

	filters, ok := ParsePublicFilters(c)
	if !ok {
		return
	}
	filters = database.StripEventNameFilter(filters)

	pages, imported, err := pagesWithProvenance(c.Request.Context(), db, site, startDate, endDate, len(filters) > 0,
		func(ctx context.Context) ([]*database.TopPageWithVisitors, error) {
			return routedTopPagesWithVisitors(ctx, db, site, startDate, endDate, filters, limit,
				func(ctx context.Context) ([]*database.TopPageWithVisitors, error) {
					return db.GetTopPagesWithVisitors(ctx, site.ID, startDate, endDate, limit, filters)
				})
		})
	if err != nil {
		slog.Error("public api: top pages query failed", "error", err, "site_id", site.ID)
		publicV1ServerError(c, "pages_query_failed", "Failed to fetch pages")
		return
	}

	// * A filtered export always sent these three headers, including as zero (CSV
	// * has nowhere to put a meta object), and the contract is additive-only, so
	// * they stay, saying what is now always true: no minimum cell size, nothing
	// * withheld (D8, 21-10-2026). pulse-cli prints its note only on a non-zero
	// * count; pulse-client-go reads the headers' presence.
	if len(filters) > 0 {
		c.Header("X-Pulse-Min-Cell-Size", "0")
		c.Header("X-Pulse-Suppressed-Rows", "0")
		c.Header("X-Pulse-Suppressed-Pageviews", "0")
	}
	setImportedHeaders(c, imported)

	format := c.DefaultQuery("format", "csv")
	switch format {
	case "csv":
		c.Header("Content-Type", "text/csv; charset=utf-8")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=pulse-pages-%s.csv", time.Now().Format("2006-01-02")))
		w := csv.NewWriter(c.Writer)
		// * Columns unchanged from what shipped: path and pageviews. The query's
		// * visitor count is not a column (it would be a new column on an
		// * existing contract).
		_ = w.Write([]string{"path", "pageviews"})
		for _, p := range pages {
			_ = w.Write([]string{p.Path, strconv.Itoa(p.Pageviews)})
		}
		w.Flush()

	case "json":
		// * The shape this surface has always published: TopPage's keys with
		// * only path and pageviews filled (visitors 0, the two rates null),
		// * now a pagesExportRow so the row can carry its instrument without
		// * TopPage — the dashboard's /pages shape — gaining it (M4-f).
		out := make([]pagesExportRow, 0, len(pages))
		for _, p := range pages {
			out = append(out, pagesExportRow{Path: p.Path, Pageviews: p.Pageviews, Instrument: p.Sources.Instrument()})
		}
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=pulse-pages-%s.json", time.Now().Format("2006-01-02")))
		c.JSON(http.StatusOK, out)

	default:
		publicV1BadRequest(c, "unsupported_format", "Unsupported format. Use csv or json.")
	}
}

// * writePagesExport renders the top-pages export for an already-authorized site.
func writePagesExport(c *gin.Context, db *database.Client, site *database.Site) {
	{
		startDate, endDate, err := parseDateRangeExport(c, site.Timezone)
		if err != nil {
			BadRequest(c, err.Error())
			return
		}

		limitStr := c.DefaultQuery("limit", "100")
		limit, _ := strconv.Atoi(limitStr)
		if limit <= 0 || limit > 1000 {
			limit = 100
		}

		filters, ok := ParseFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}
		filters = database.StripEventNameFilter(filters)

		pages, imported, err := pagesWithProvenance(c.Request.Context(), db, site, startDate, endDate, len(filters) > 0,
			func(ctx context.Context) ([]*database.TopPage, error) {
				// CH_READ_EXPORT (PULSE-298): eligible at limit <= 250, the shared build's list size.
				return routedList(ctx, db, site, startDate, endDate, filters, limit, func(ctx context.Context) ([]*database.TopPage, error) {
					return db.GetTopPages(ctx, site.ID, startDate, endDate, limit, filters)
				}, func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
			})
		if err != nil {
			slog.Error("export: failed to fetch top pages", "error", err, "siteID", site.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch pages"})
			return
		}
		setImportedHeaders(c, imported)

		format := c.DefaultQuery("format", "csv")
		switch format {
		case "csv":
			c.Header("Content-Type", "text/csv; charset=utf-8")
			c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=pulse-pages-%s.csv", time.Now().Format("2006-01-02")))
			w := csv.NewWriter(c.Writer)
			_ = w.Write([]string{"path", "pageviews"})
			for _, p := range pages {
				_ = w.Write([]string{p.Path, strconv.Itoa(p.Pageviews)})
			}
			w.Flush()

		case "json":
			c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=pulse-pages-%s.json", time.Now().Format("2006-01-02")))
			c.JSON(http.StatusOK, memberPagesExportRows(pages))

		default:
			BadRequest(c, "Unsupported format. Use csv or json.")
		}
	}
}

// * pagesExportRow is a row of the JSON pages export, member and API key (M4-f).
// *
// * Both paths used to serialise database.TopPage — the dashboard's /pages row —
// * directly, so the export's shape was whatever that struct's was. A row of its
// * own reproduces those exact bytes (same keys, same order: path, pageviews,
// * visitors, bounce_rate, avg_duration) and adds instrument without TopPage
// * gaining it. Pinned by the public contract goldens.
type pagesExportRow struct {
	Path        string   `json:"path"`
	Pageviews   int      `json:"pageviews"`
	Visitors    int      `json:"visitors"`
	BounceRate  *float64 `json:"bounce_rate"`
	AvgDuration *float64 `json:"avg_duration"`
	// Instrument: measured, imported or mixed (the row's RowSources).
	Instrument string `json:"instrument"`
}

// * memberPagesExportRows maps the member export's TopPage rows. A nil input
// * stays nil: the member export has always answered a range with no pages as
// * JSON null (GetTopPages' nil slice), and an additive change is not the place
// * to turn that into [].
func memberPagesExportRows(pages []*database.TopPage) []pagesExportRow {
	if pages == nil {
		return nil
	}
	out := make([]pagesExportRow, 0, len(pages))
	for _, p := range pages {
		out = append(out, pagesExportRow{Path: p.Path, Pageviews: p.Pageviews, Visitors: p.Visitors,
			BounceRate: p.BounceRate, AvgDuration: p.AvgDuration, Instrument: p.Sources.Instrument()})
	}
	return out
}

// * pagesWithProvenance runs a pages export's read against ONE imported-history
// * scope and returns the page rows' provenance from that same scope (M4): the
// * scope is loaded once, handed to the leaf read, and the "page" dimension's
// * provenance computed first, so the headers describe the rows they ship with.
func pagesWithProvenance[T any](ctx context.Context, db DimensionProvenanceStore, site *database.Site, start, end time.Time, filtered bool,
	read func(ctx context.Context) (T, error)) (T, database.ImportedProvenance, error) {
	var zero T
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return zero, database.ImportedProvenance{}, err
	}
	ctx = database.WithImportScope(ctx, scope)
	imported, err := db.DimensionProvenance(ctx, scope, "page", start, end, filtered)
	if err != nil {
		return zero, database.ImportedProvenance{}, err
	}
	rows, err := read(ctx)
	if err != nil {
		return zero, database.ImportedProvenance{}, err
	}
	return rows, imported, nil
}

// * parseDateRangeExport parses and validates from/to query params for export handlers.
// * Both params are required, must be YYYY-MM-DD, and the range cannot exceed 366 days.
func parseDateRangeExport(c *gin.Context, timezone string) (time.Time, time.Time, error) {
	return ParseDateRange(c.Query("from"), c.Query("to"), timezone)
}

// * ParseDateRange is parseDateRangeExport over plain values: YYYY-MM-DD in the
// * site's timezone, `to` inclusive, inverted ranges and spans over 366 days
// * refused.
func ParseDateRange(fromStr, toStr, timezone string) (time.Time, time.Time, error) {
	if fromStr == "" || toStr == "" {
		return time.Time{}, time.Time{}, fmt.Errorf("from and to date parameters are required (YYYY-MM-DD)")
	}

	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}

	from, err := time.ParseInLocation("2006-01-02", fromStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid from date format, use YYYY-MM-DD")
	}

	to, err := time.ParseInLocation("2006-01-02", toStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid to date format, use YYYY-MM-DD")
	}

	// * End of the last requested day — at MICROSECOND precision, not nanosecond.
	// *
	// * A nanosecond here is not a smaller epsilon, it is a different day. Postgres
	// * timestamps hold microseconds and ROUND rather than truncate, so
	// * 23:59:59.999999999 is stored as the next day at 00:00:00. GetTimeSeriesStats
	// * bounds its generate_series with ($3 AT TIME ZONE tz)::date, so a boundary
	// * that rounded up emitted one whole extra day of real data the caller never
	// * asked for.
	// *
	// * Measured against production 07-08-2026: from=2026-08-01&to=2026-08-02
	// * returned three rows, and /stats over the identical range returned the
	// * correct two-day total — the two endpoints disagreed about what `to` meant.
	// *
	// * It went unnoticed because the query clamps the series with
	// * LEAST(..., NOW()::date), which absorbs the overshoot for any range ending
	// * today. Only a range ending in the past shows it, and the dashboard almost
	// * never asks for one.
	// * And the NEXT LOCAL MIDNIGHT, not +24h: a DST day is 23 or 25 hours long (endOfLocalDay).
	to = endOfLocalDay(to)

	// * An inverted range is a caller mistake, not an empty result. Without this
	// * check `from` after `to` produced a header-only CSV with a 200 — a warehouse
	// * sync with its parameters swapped would load nothing and reconcile to zero
	// * forever, with no signal that anything was wrong. parseDateRange (the
	// * dashboard path) has always rejected this; only the export path did not.
	if to.Before(from) {
		return time.Time{}, time.Time{}, fmt.Errorf("`from` must be on or before `to`")
	}

	// * ONE cap, the database layer's (it bounds the same queries), never a second literal
	// * that can drift from it. The exports take explicit from/to only, so "All time"
	// * (period=all) never reaches here — and the public API reuses this cap on purpose.
	if to.Sub(from) > database.MaxDateRangeDays*24*time.Hour {
		return time.Time{}, time.Time{}, fmt.Errorf("date range cannot exceed %d days", database.MaxDateRangeDays)
	}

	return from, to, nil
}
