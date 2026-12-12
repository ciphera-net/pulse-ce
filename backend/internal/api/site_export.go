package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── GET /sites/:id/export — the member export (PULSE-132, design §9.2) ──────
//
// Settings → Export's Spreadsheet download. The file is made where the numbers are: this
// handler owns the range, the site's timezone and the imported-history provenance, and the
// browser only asks and saves. Member-only (verifySiteOwnership), analytics.export, the
// `expensive` rate tier, and full fidelity — no floor, like the two exports beside it: the
// caller is the controller's own staff reading their own data.
//
// 🔴 ALL OR NOTHING. The whole file is built in memory before a single byte is written, so a
// query that fails or a budget that runs out is a JSON error, never a truncated file that
// looks complete. The one budget covers every query; the server's 30-second WriteTimeout is
// extended for the write where the connection allows it (extendExportWriteDeadline).

const (
	// exportBudget is the time every table's queries share, from the moment the handler
	// starts reading. It sits inside the server's 30 s WriteTimeout on its own, so an export
	// that cannot extend its write deadline still answers — with a file or a 503 — before
	// the connection is cut. Past it the export is too large for one synchronous request.
	exportBudget = 20 * time.Second
	// exportWriteWindow is the extra time the write itself gets on top of the budget, for a
	// file of up to 18 full tables on a slow link.
	exportWriteWindow = 40 * time.Second
	// exportQueryConcurrency bounds the fan-out. The dashboard's own semaphores still apply
	// on top (acquireExportQuerySlot), so an export shares the pool like any other read.
	exportQueryConcurrency = 4
	// exportMaxTotalRows is the ceiling on every table together. The row cap bounds one
	// table; eighteen tables at the cap are 900,000 rows held in memory twice (rows, then the
	// file), which is a pod's worth of memory for one request. Past it the export is too
	// large, and says so, like a budget overrun.
	exportMaxTotalRows = 250_000
	// exportMaxSpanDays is the widest range any export answers for: ten years, the month
	// grain's own cap (database.MaxDaysPerInterval). Only the daily table can go past a year;
	// this stops a typed-in from=1900-01-01 from becoming a hundred chunked reads.
	exportMaxSpanDays = 10 * database.MaxDateRangeDays
	// exportRankedMaxDays is how far a ranked table reaches: a year at a time. The leaf reads
	// are bounded by the same cap as the dashboard's.
	exportRankedMaxDays = database.MaxDateRangeDays
	// exportDefaultLimit is the row limit when the request names none: the smallest option,
	// as every export route here defaults to its smallest page.
	exportDefaultLimit = 100
)

// exportFormats is the `format` allowlist: a zip of CSVs, an Excel workbook, one JSON object.
var exportFormats = []string{"csv", "xlsx", "json"}

// siteExportRequest is a validated request, before its range is resolved.
type siteExportRequest struct {
	// Tables are the requested tables in REGISTRY order, whatever order they were asked in:
	// the workbook, the zip and the notes read the same, predictable sequence.
	Tables  []*exportTableSpec
	Metrics map[string]bool
	Grain   string
	// AllTime is period=all; From/To are the explicit site-local days otherwise.
	AllTime bool
	From    string
	To      string
	// Limit is the row limit for the ranked tables; LimitAll says it is the cap (`all`).
	Limit    int
	LimitAll bool
	Format   string
}

// hasSeries reports whether the daily table was asked for.
func (r *siteExportRequest) hasSeries() bool {
	for _, t := range r.Tables {
		if t.Series {
			return true
		}
	}
	return false
}

// hasRanked reports whether any table other than the daily one was asked for.
func (r *siteExportRequest) hasRanked() bool {
	for _, t := range r.Tables {
		if !t.Series {
			return true
		}
	}
	return false
}

// splitList reads a comma-separated parameter, trimmed, empties dropped.
func splitExportList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseSiteExportParams validates every parameter but the filters (ParsePageFilters' own) and
// the range's resolution (it may need the data window). The error is the 400's message.
func parseSiteExportParams(q url.Values) (*siteExportRequest, error) {
	req := &siteExportRequest{}

	names := splitExportList(q.Get("tables"))
	if len(names) == 0 {
		return nil, fmt.Errorf("tables is required: one or more of %s", strings.Join(exportTableNames(), ", "))
	}
	asked := make(map[string]bool, len(names))
	for _, n := range names {
		t, ok := exportTableFor(n)
		if !ok {
			return nil, fmt.Errorf("unknown table %q: use %s", n, strings.Join(exportTableNames(), ", "))
		}
		// * Keyed by the table's own name: an alias and the name it stands for are one table.
		asked[t.Name] = true
	}
	for _, t := range exportTableRegistry {
		if asked[t.Name] {
			req.Tables = append(req.Tables, t)
		}
	}

	req.Metrics = make(map[string]bool, len(exportMetrics))
	if metrics := splitExportList(q.Get("metrics")); len(metrics) > 0 {
		for _, m := range metrics {
			if !exportAllows(exportMetrics, m) {
				return nil, fmt.Errorf("unknown metric %q: use %s", m, strings.Join(exportMetrics, ", "))
			}
			req.Metrics[m] = true
		}
	} else {
		for _, m := range exportMetrics {
			req.Metrics[m] = true
		}
	}

	req.Grain = strings.TrimSpace(q.Get("grain"))
	if req.Grain == "" {
		req.Grain = "day"
	}
	if !exportAllows(exportGrains, req.Grain) {
		return nil, fmt.Errorf("grain must be one of %s", strings.Join(exportGrains, ", "))
	}

	period := strings.TrimSpace(q.Get("period"))
	req.From, req.To = strings.TrimSpace(q.Get("from")), strings.TrimSpace(q.Get("to"))
	switch {
	case period == PeriodAll && (req.From != "" || req.To != ""):
		return nil, errors.New("give either period=all or from and to, not both")
	case period == PeriodAll:
		req.AllTime = true
	case period != "":
		return nil, errors.New("period must be all; for any other range give from and to (YYYY-MM-DD)")
	case req.From == "" || req.To == "":
		return nil, errors.New("from and to are required (YYYY-MM-DD), or period=all")
	}

	switch limit := strings.TrimSpace(q.Get("limit")); limit {
	case "":
		req.Limit = exportDefaultLimit
	case "100":
		req.Limit = 100
	case "1000":
		req.Limit = 1000
	case "all":
		req.Limit, req.LimitAll = exportRowCap, true
	default:
		return nil, errors.New("limit must be 100, 1000 or all")
	}

	req.Format = strings.TrimSpace(q.Get("format"))
	if req.Format == "" {
		req.Format = "csv"
	}
	if !exportAllows(exportFormats, req.Format) {
		return nil, fmt.Errorf("format must be one of %s", strings.Join(exportFormats, ", "))
	}
	return req, nil
}

// exportAllows reports whether v is on an allowlist.
func exportAllows(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func exportTableNames() []string {
	out := make([]string, 0, len(exportTableRegistry))
	for _, t := range exportTableRegistry {
		out = append(out, t.Name)
	}
	return out
}

// exportDateRange resolves explicit from/to site-local days to query instants: the first
// day's midnight to the last day's final microsecond (see ParseDateRange on why a
// microsecond, never a nanosecond). Unlike ParseDateRange it carries NO 366-day cap —
// the daily table may run past a year; checkExportSpan applies the per-table rules.
func exportDateRange(fromStr, toStr string, loc *time.Location) (time.Time, time.Time, error) {
	from, err := time.ParseInLocation("2006-01-02", fromStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid from date, use YYYY-MM-DD")
	}
	to, err := time.ParseInLocation("2006-01-02", toStr, loc)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid to date, use YYYY-MM-DD")
	}
	if to.Before(from) {
		return time.Time{}, time.Time{}, errors.New("from must be on or before to")
	}
	// AddDate, never Add(24h): a DST day is 23 or 25 hours long.
	return from, to.AddDate(0, 0, 1).Add(-time.Microsecond), nil
}

// exportCalendarDays counts the site-local days [start, end] covers, inclusive. Calendar
// arithmetic, not a duration: a range crossing a DST change is a whole number of days.
func exportCalendarDays(start, end time.Time, loc *time.Location) int {
	s, e := start.In(loc), end.In(loc)
	sd := time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC)
	ed := time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, time.UTC)
	return int(ed.Sub(sd).Hours()/24) + 1
}

// errRankedRangeTooLong is the refusal the Export tab mirrors by disabling the other tables
// on a range past a year ("Other tables cover up to a year at a time.").
var errRankedRangeTooLong = fmt.Errorf("only the daily table covers more than a year: every other table covers up to %d days at a time. Choose a shorter range, or export the daily table on its own", exportRankedMaxDays)

// checkExportSpan applies the range rules that depend on what was asked for. The error is
// the 400's message.
func checkExportSpan(req *siteExportRequest, start, end time.Time, loc *time.Location) error {
	days := exportCalendarDays(start, end, loc)
	if days > exportMaxSpanDays {
		return fmt.Errorf("an export covers at most %d days", exportMaxSpanDays)
	}
	if req.hasRanked() && days > exportRankedMaxDays {
		return errRankedRangeTooLong
	}
	if !req.hasSeries() {
		return nil
	}
	switch req.Grain {
	case "hour":
		// * The hour series is chunked like the day series, so its limit is rows, not
		// * days: a series is never cut by the row limit, so it must fit the cap whole.
		if hours := int(end.Sub(start).Hours()) + 1; hours > exportRowCap {
			return fmt.Errorf("hourly rows over this range would exceed %d rows; choose a shorter range or a coarser grain", exportRowCap)
		}
	case "week", "month":
		// * Week and month buckets are one query each (a bucket cannot be split across
		// * chunks without double-counting its visitors), so the query's own cap applies.
		if err := database.ValidateIntervalSpan(req.Grain, start, end); err != nil {
			return fmt.Errorf("%s rows cover at most %d days; choose a shorter range or monthly rows", req.Grain, database.MaxDaysPerInterval[req.Grain])
		}
	}
	return nil
}

// exportTable is one built table: its projected columns and rows, and what the notes say.
type exportTable struct {
	Spec      *exportTableSpec
	Columns   []string
	Rows      [][]any
	Truncated bool
	// Imported is the table's imported-history provenance; nil on the custom-event tables,
	// which are Pulse-measured by construction.
	Imported *database.ImportedProvenance
}

// siteExport is the whole export, ready for any writer.
type siteExport struct {
	Domain      string
	Timezone    string
	Loc         *time.Location
	Start       time.Time
	End         time.Time
	From        string
	To          string
	GeneratedAt time.Time
	Filters     []database.DimensionFilter
	// Events are the request's event conditions, which every table read.
	Events []database.EventCondition
	// Any is the request's "Match any": the filters were joined with OR, and the notes say so.
	Any bool
	// Grain is the daily table's grain, or "" when the export has no daily table.
	Grain    string
	Limit    int
	LimitAll bool
	Tables   []*exportTable
	Notes    []string
}

// RowCounts is the rows each table shipped, for the audit row.
func (e *siteExport) RowCounts() map[string]int {
	out := make(map[string]int, len(e.Tables))
	for _, t := range e.Tables {
		out[t.Spec.Name] = len(t.Rows)
	}
	return out
}

// exportRead is one table's read, for the line every export logs (PULSE-143): which table
// waited for a query slot, which took the time, and which never finished. Without it a refused
// export says only that the whole request ran out, never which of its tables did.
type exportRead struct {
	Table  string `json:"table"`
	WaitMs int64  `json:"wait_ms"`
	ReadMs int64  `json:"read_ms"`
	Rows   int    `json:"rows"`
	// Outcome is "read", "refused" (its read has no ClickHouse form with the request's event
	// conditions), "failed" (its own error, a timeout, or cancelled by another table's failure) or
	// "not started" (the export had already stopped when its turn came).
	Outcome string `json:"outcome"`
}

// exportEventFilterRefusal is an export one or more of whose tables cannot follow the request's event
// conditions: such a table's read has no ClickHouse form with them (a week or month series, which reads
// per-day state; a row limit past the shared build's; a range the filtered build refuses), and conditions
// have no Postgres form (design an internal note §6.3).
// The export answers 422 naming every such table, never a file with the conditions left out of some (§8).
type exportEventFilterRefusal struct {
	// Specs are the refused tables, in registry order.
	Specs []*exportTableSpec
}

func (e *exportEventFilterRefusal) Error() string {
	names := make([]string, len(e.Specs))
	for i, s := range e.Specs {
		names[i] = s.Name
	}
	return "export tables cannot follow the event filter: " + strings.Join(names, ", ")
}

// Message is the 422's error text, naming the tables by their titles.
func (e *exportEventFilterRefusal) Message() string {
	if len(e.Specs) == 1 {
		return fmt.Sprintf("The %s table can't be filtered by an event with these settings. Leave it out of the export or remove the event filter.", e.Specs[0].Title)
	}
	titles := make([]string, len(e.Specs))
	for i, s := range e.Specs {
		titles[i] = s.Title
	}
	list := strings.Join(titles[:len(titles)-1], ", ") + " and " + titles[len(titles)-1]
	return list + " can't be filtered by an event with these settings. Leave them out of the export or remove the event filter."
}

// errExportTooLarge is an export past the row ceiling: refused like a budget overrun.
var errExportTooLarge = errors.New("export exceeds the total row ceiling")

// exportOverran reports whether err means the export ran out of room — the budget, a
// query's own timeout, or the row ceiling — rather than failed. A statement cancelled by a
// context arrives from lib/pq as SQLSTATE 57014 (query_canceled), not always wrapping the
// context's error, so both shapes are read.
func exportOverran(budget context.Context, err error) bool {
	if errors.Is(err, errExportTooLarge) || errors.Is(err, context.DeadlineExceeded) || errors.Is(budget.Err(), context.DeadlineExceeded) {
		return true
	}
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "57014"
}

// acquireExportQuerySlot takes the dashboard's two query semaphores — the site's and the
// global one that protects the database pool — so an export competes for connections on
// the same terms as every dashboard read. The returned release must be called.
func acquireExportQuerySlot(ctx context.Context, siteID string) (func(), error) {
	siteSem := getSiteQuerySem(siteID)
	select {
	case siteSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case globalQuerySem <- struct{}{}:
	case <-ctx.Done():
		<-siteSem
		return nil, ctx.Err()
	}
	return func() { <-globalQuerySem; <-siteSem }, nil
}

// buildSiteExport runs every requested table's read inside ctx (the request budget) and
// assembles the export. Nothing is written anywhere: an error means no file.
//
// One imported-history scope is loaded for the whole export and handed to every leaf read,
// and every table's provenance is computed from it BEFORE the fan-out (the first computation
// warms the scope's one supplied-dimensions read), so the notes describe exactly the numbers
// they ship with — even if the import is cancelled while the export runs.
func buildSiteExport(ctx context.Context, db SiteExportStore, site *database.Site, req *siteExportRequest, start, end time.Time, pf database.PageFilters, now time.Time) (*siteExport, error) {
	tz := EffectiveSiteTimezone(site)
	loc := database.SiteLocation(site)
	filters := pf.Dimensions
	pageviewFilters := database.StripEventNameFilter(filters)
	// An event condition is a filter: imported history has no visitor to test, so it is not merged
	// under one (design §6.3), and every provenance below says so.
	filtered := len(pageviewFilters) > 0 || pf.HasEvents()

	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, fmt.Errorf("load imported history: %w", err)
	}
	ctx = database.WithImportScope(ctx, scope)

	in := &exportInput{
		Site: site, Start: start, End: end, Loc: loc, Grain: req.Grain,
		PageviewFilters: pageviewFilters, EventFilters: filters, Events: pf.Events, Any: pf.Any,
		SeriesSpan: scope.SeriesSpan(start, end, req.Grain, filtered),
		Scope:      scope,
	}

	tables := make([]*exportTable, len(req.Tables))
	for i, spec := range req.Tables {
		t := &exportTable{Spec: spec}
		switch {
		case spec.Series:
			p := scope.SeriesProvenance(start, end, req.Grain, filtered)
			t.Imported = &p
		case spec.ImportDimension != "":
			p, err := db.DimensionProvenance(ctx, scope, spec.ImportDimension, start, end, filtered)
			if err != nil {
				return nil, fmt.Errorf("load imported history for %s: %w", spec.Name, err)
			}
			t.Imported = &p
		}
		tables[i] = t
	}

	// * The ceiling is counted as tables land, not after: the first table that crosses it
	// * fails the group, which cancels every read still running, so an export that is too
	// * large stops holding rows as soon as it is known to be too large.
	var total atomic.Int64
	// * Each goroutine writes only its own element, so the reads need no lock.
	reads := make([]exportRead, len(tables))
	// * A table that cannot follow the event conditions is noted, not failed: the others keep
	// * reading, so the 422 names every such table at once, never one per attempt.
	refused := make([]bool, len(tables))
	began := time.Now()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(exportQueryConcurrency)
	for i, t := range tables {
		g.Go(func() error {
			r := &reads[i]
			r.Table, r.Outcome = t.Spec.Name, "not started"
			queued := time.Now()
			release, err := acquireExportQuerySlot(gctx, site.ID)
			if err != nil {
				return err
			}
			defer release()
			r.WaitMs = time.Since(queued).Milliseconds()
			read := time.Now()
			rows, incomplete, err := t.Spec.Fetch(gctx, db, in, req.Limit+1)
			r.ReadMs = time.Since(read).Milliseconds()
			if err != nil {
				if errors.Is(err, errEventFilterOnPostgres) {
					r.Outcome, refused[i] = "refused", true
					return nil
				}
				r.Outcome = "failed"
				return fmt.Errorf("export table %s: %w", t.Spec.Name, err)
			}
			t.Truncated = incomplete
			if !t.Spec.Series && len(rows) > req.Limit {
				rows, t.Truncated = rows[:req.Limit], true
			}
			r.Rows, r.Outcome = len(rows), "read"
			if total.Add(int64(len(rows))) > exportMaxTotalRows {
				return errExportTooLarge
			}
			t.Columns, t.Rows = projectExportColumns(t.Spec.Columns, rows, req.Metrics)
			return nil
		})
	}
	err = g.Wait()
	logExportReads(site.ID, reads, time.Since(began), total.Load(), err)
	if err != nil {
		return nil, err
	}
	var refusal exportEventFilterRefusal
	for i, t := range tables {
		if refused[i] {
			refusal.Specs = append(refusal.Specs, t.Spec)
		}
	}
	if len(refusal.Specs) > 0 {
		return nil, &refusal
	}

	e := &siteExport{
		Domain: site.Domain, Timezone: tz, Loc: loc,
		Start: start, End: end,
		From: FormatDateInTimezone(start, tz), To: FormatDateInTimezone(end, tz),
		GeneratedAt: now.In(loc), Filters: filters, Events: pf.Events, Any: pf.Any,
		Limit: req.Limit, LimitAll: req.LimitAll, Tables: tables,
	}
	if req.hasSeries() {
		e.Grain = req.Grain
	}
	e.Notes = buildExportNotes(e)
	return e, nil
}

// logExportReads writes the one line every export leaves, built or refused: each table's wait
// for a query slot, its read time, its rows and how it ended. It is logged before the handler
// decides what the error means, so a refused export and a failed one carry the same detail.
func logExportReads(siteID string, reads []exportRead, took time.Duration, rows int64, err error) {
	attrs := []any{"siteID", siteID, "took_ms", took.Milliseconds(), "rows", rows, "tables", reads}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	slog.Info("export: table reads", attrs...)
}

// projectExportColumns keeps the columns the request's metrics select, and every column no
// metric governs.
func projectExportColumns(cols []exportColumn, rows [][]any, metrics map[string]bool) ([]string, [][]any) {
	keep := make([]int, 0, len(cols))
	names := make([]string, 0, len(cols))
	for i, c := range cols {
		if c.Metric == "" || metrics[c.Metric] {
			keep = append(keep, i)
			names = append(names, c.Name)
		}
	}
	out := make([][]any, len(rows))
	for r, row := range rows {
		projected := make([]any, len(keep))
		for j, i := range keep {
			projected[j] = row[i]
		}
		out[r] = projected
	}
	return names, out
}

// exportChunkDays is the daily table's chunk: the time series' own per-read cap.
const exportChunkDays = database.MaxDateRangeDays

// fetchExportSeries is the daily table: one row per bucket of the grain, across the whole
// range. Day and hour buckets are read in chunks of at most a year (each within the series
// read's own cap, database.MaxDaysPerInterval) — those buckets never straddle a chunk
// boundary, because the chunks are cut at site-local midnights. Week and month buckets are
// one read: a bucket split across two reads would come back as two partial buckets.
func fetchExportSeries(ctx context.Context, db SiteExportStore, in *exportInput, _ int) ([][]any, bool, error) {
	tz := EffectiveSiteTimezone(in.Site)
	var stats []*database.DailyStat
	if in.Grain == "week" || in.Grain == "month" {
		// Week/month (PUL-5/PUL-4): one read through the series arm, whose week/month branch reads
		// per-day state (chSeriesWeekMonthArm — the same arm the standalone /daily route uses). A
		// shape per-day state cannot answer (a filtered export, imported history in range) stays
		// on Postgres and is counted as ineligible (chConsumerSeriesCtx).
		s, err := routedSeriesPage(ctx, db, in.Site, in.Start, in.End, in.Grain, in.pageviewPage(), in.Scope, func(ctx context.Context) ([]*database.DailyStat, error) {
			return db.GetTimeSeriesStats(ctx, in.Site.ID, in.Start, in.End, in.Grain, in.PageviewFilters, tz)
		})
		if err != nil {
			return nil, false, err
		}
		stats = s
	} else {
		for _, ch := range exportSeriesChunks(in.Start, in.End, in.Loc) {
			s, err := fetchExportSeriesChunk(ctx, db, in, ch[0], ch[1], tz)
			if err != nil {
				return nil, false, err
			}
			stats = append(stats, s...)
		}
	}

	firstDay := in.Start.In(in.Loc).Format("2006-01-02")
	lastDay := in.End.In(in.Loc).Format("2006-01-02")
	rows := make([][]any, 0, len(stats))
	for _, s := range stats {
		label, bucketFirst, bucketLast := exportBucket(s.Date.In(in.Loc), in.Grain)
		// * The instrument is decided by the span over the bucket's days INSIDE the range
		// * (ImportedSpan.Instrument): a week whose first days precede the range holds no
		// * data for them from either instrument.
		if bucketFirst < firstDay {
			bucketFirst = firstDay
		}
		if bucketLast > lastDay {
			bucketLast = lastDay
		}
		rows = append(rows, []any{
			label,
			s.Visitors,
			exportCount(s.Visits),
			s.Pageviews,
			exportRate(s.BounceRate),
			exportRate(s.AvgDuration),
			exportRate(s.AvgScrollDepth),
			in.SeriesSpan.Instrument(bucketFirst, bucketLast),
		})
	}
	return rows, false, nil
}

// fetchExportSeriesChunk is one of fetchExportSeries' own exportSeriesChunks windows (hour or
// day grain only — the week/month branch above routes its single read itself), routed through the series arm
// (CH_READ_EXPORT) exactly like the dashboard chart's own series read (chread_series.go's
// routedSeries, the same helper PublicDailySeries uses for the public-API/MCP daily exports).
//
// 🔑 A chunk wider than DASHBOARD_CH_MAX_RANGE is simply INELIGIBLE (chSeriesEligible's own range
// gate, dashboard_engine_range.go) and falls straight to the unchanged Postgres leaf for THAT
// chunk alone — the same "ineligible is not an attempt" behaviour every other routed surface
// already has, counted as a plain Postgres read, never a fallback. fetchExportSeries' own
// chunking (exportChunkDays, a year) is sized for Postgres's read cap, not ClickHouse's narrower
// one, and deliberately NOT re-chunked smaller here to fit it: card ranges past
// DASHBOARD_CH_MAX_RANGE move onto ClickHouse only once a long day-state merge is memory-safe
// (handover 35 §1.4, blocked on the §1.1b work), and shrinking this chunk size now would just
// move the SAME long-range cost onto a day-state merge that is not yet sized for it — the export
// keeps exactly the chunking it already had, and each chunk routes or falls back on its own.
func fetchExportSeriesChunk(ctx context.Context, db SiteExportStore, in *exportInput, start, end time.Time, tz string) ([]*database.DailyStat, error) {
	return routedSeriesPage(ctx, db, in.Site, start, end, in.Grain, in.pageviewPage(), in.Scope, func(ctx context.Context) ([]*database.DailyStat, error) {
		return db.GetTimeSeriesStats(ctx, in.Site.ID, start, end, in.Grain, in.PageviewFilters, tz)
	})
}

// exportSeriesChunks cuts [start, end] into consecutive windows of at most exportChunkDays
// site-local days, each from a midnight to the final microsecond of its last day.
func exportSeriesChunks(start, end time.Time, loc *time.Location) [][2]time.Time {
	var out [][2]time.Time
	s := start.In(loc)
	day := time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, loc)
	cur := start
	for !cur.After(end) {
		next := day.AddDate(0, 0, exportChunkDays)
		chunkEnd := next.Add(-time.Microsecond)
		if chunkEnd.After(end) {
			chunkEnd = end
		}
		out = append(out, [2]time.Time{cur, chunkEnd})
		day, cur = next, next
	}
	return out
}

// exportBucket labels a series bucket in site-local wall-clock time and names the days it
// covers (YYYY-MM-DD, inclusive). A week is Monday-anchored and a month starts on the 1st —
// the buckets GetTimeSeriesStats draws — each dated by its first day.
func exportBucket(t time.Time, grain string) (string, string, string) {
	day := t.Format("2006-01-02")
	switch grain {
	case "hour":
		return t.Format("2006-01-02 15:04"), day, day
	case "week":
		return day, day, t.AddDate(0, 0, 6).Format("2006-01-02")
	case "month":
		return day, day, time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, t.Location()).Format("2006-01-02")
	}
	return day, day, day
}

// extendExportWriteDeadline gives the write room past the server's 30-second WriteTimeout,
// scoped to this route (raising the server-wide timeout would drop slow-loris protection for
// every other endpoint, as realtime_stream.go notes). Gin's writer unwraps to the
// connection's (Unwrap, gin v1.12), so http.ResponseController reaches it — pinned against a
// real connection by TestExtendExportWriteDeadlineReachesTheConnection. Where it cannot (a test
// recorder, a future wrapping middleware) the export still fits the 30 s on its own
// (exportBudget), so the caller logs the error rather than failing the export.
func extendExportWriteDeadline(c *gin.Context) error {
	return http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(exportBudget + exportWriteWindow))
}

// ExportSiteHandler serves GET /sites/:id/export.
func ExportSiteHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		req, err := parseSiteExportParams(c.Request.URL.Query())
		if err != nil {
			BadRequest(c, err.Error())
			return
		}
		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}

		loc := database.SiteLocation(site)
		var start, end time.Time
		if req.AllTime {
			// * All time is the dashboard's: the events floor to today, resolved here per
			// * request (the client never computes it).
			if start, end, ok = memberRange(c, db, site, database.SurfaceDashboard, "", "", PeriodAll); !ok {
				return
			}
		} else if start, end, err = exportDateRange(req.From, req.To, loc); err != nil {
			BadRequest(c, err.Error())
			return
		}
		if err := checkExportSpan(req, start, end, loc); err != nil {
			BadRequest(c, err.Error())
			return
		}

		if err := extendExportWriteDeadline(c); err != nil {
			slog.Warn("export: cannot extend the write deadline; the export keeps to the server's WriteTimeout", "error", err, "siteID", site.ID)
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), exportBudget)
		defer cancel()

		// CH_READ_EXPORT (PULSE-298): the list tables at the default 100-row size read the shared
		// ClickHouse build; larger row limits, the series, goals and event properties stay on Postgres.
		export, err := buildSiteExport(WithCHConsumer(ctx, CHExportSurface), db, site, req, start, end, pf, time.Now())
		if err != nil {
			var refusal *exportEventFilterRefusal
			if errors.As(err, &refusal) {
				names := make([]string, len(refusal.Specs))
				for i, s := range refusal.Specs {
					names[i] = s.Name
				}
				c.JSON(http.StatusUnprocessableEntity, gin.H{"error": refusal.Message(), "code": "export_event_filter_tables", "tables": names})
				return
			}
			if errors.Is(c.Request.Context().Err(), context.Canceled) {
				// * The member closed the tab or cancelled the download: nobody is
				// * waiting for an answer, and nothing failed.
				slog.Info("export: cancelled by the client", "siteID", site.ID)
				c.Abort()
				return
			}
			if exportOverran(ctx, err) {
				slog.Warn("export: too large to build in one request", "error", err, "siteID", site.ID, "tables", len(req.Tables), "limit", req.Limit)
				c.JSON(http.StatusServiceUnavailable, gin.H{
					"error": "This export is too large to make in one go. Choose a shorter range, fewer tables or fewer rows per table.",
					"code":  "export_too_large",
				})
				return
			}
			slog.Error("export: failed to build", "error", err, "siteID", site.ID)
			// The dashboard's own answers for a read ClickHouse refused or could not make (a range past the
			// row guard, a shape with no ClickHouse form, ClickHouse unavailable), else a plain 500.
			respondAnalyticsReadError(c, err, "Failed to build the export")
			return
		}

		body, contentType, ext, err := writeSiteExport(export, req.Format)
		if err != nil {
			slog.Error("export: failed to write the file", "error", err, "siteID", site.ID, "format", req.Format)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to build the export"})
			return
		}

		auditSiteExport(c, db, site, req, export, !pf.Empty())

		c.Header("Content-Disposition", `attachment; filename="`+exportFilename(export, ext)+`"`)
		// * Without this the browser hides Content-Disposition from the app's own script
		// * on this cross-origin API, and the file saves under a generic name (servePDF).
		c.Header("Access-Control-Expose-Headers", "Content-Disposition")
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, contentType, body)
	}
}

// exportFilename is pulse-<domain>-<from>-<to>.<ext>, in site-local days. The domain is
// stored lowercase ASCII (punycode for an IDN); anything outside [a-z0-9.-] is replaced
// anyway, because a filename is not the place to discover a stored value's shape.
func exportFilename(e *siteExport, ext string) string {
	return fmt.Sprintf("pulse-%s-%s-%s.%s", filenameDomain(e.Domain), e.From, e.To, ext)
}

// filenameDomain reduces a stored domain to [a-z0-9.-] for a file name ("site" when nothing is
// left). Shared by the export and the report PDF.
func filenameDomain(stored string) string {
	domain := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return '-'
	}, stored)
	if domain == "" {
		domain = "site"
	}
	return domain
}

// auditSiteExport writes the export's org_audit_log row, as the member who asked. The
// payload says what was exported — never the data. Best-effort like every audit write here:
// a failed row is logged, and the member still gets the file they are entitled to.
func auditSiteExport(c *gin.Context, db *database.Client, site *database.Site, req *siteExportRequest, e *siteExport, filtered bool) {
	if site.OrganizationID == nil {
		return
	}
	tables := make([]string, 0, len(req.Tables))
	for _, t := range req.Tables {
		tables = append(tables, t.Name)
	}
	var grain any
	if e.Grain != "" {
		grain = e.Grain
	}
	payload := map[string]any{
		"site_id":    site.ID,
		"tables":     tables,
		"format":     req.Format,
		"from":       e.From,
		"to":         e.To,
		"grain":      grain,
		"filtered":   filtered,
		"row_counts": e.RowCounts(),
	}
	if err := db.InsertAuditLog(c.Request.Context(), *site.OrganizationID, auditActorID(c), nil, "site_exported", "site", payload); err != nil {
		slog.Error("audit log write failed", "error", err, "action", "site_exported", "siteID", site.ID)
	}
}
