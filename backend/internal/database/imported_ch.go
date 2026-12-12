package database

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ─── Imported history on ClickHouse: the read side (PUL-17, Phase 2) ───────────────────────────
//
// Design: an internal note §4 and its as-built
// section. The ClickHouse twin of the seam in imported.go: the SAME scope, the SAME clip (Span) and
// the SAME rule-6 decision (importSupplies) decide what merges — this file adds no second clip and
// no second "what did the import supply" — and the ClickHouse statements read the imported rows of
// the request's own generation (internal/analytics/chimport) instead of Postgres's imported_*.
//
// 🔑 THE TWO MECHANISMS ARE KEPT, NOT RE-INVENTED.
//   - Headline and series (imported.go's mechanism A) merge in GO with the very functions the
//     Postgres leaves call — addImportedTotals and mergeImportedSeries — over buckets read from the
//     generation by importedBucketsCHSQL, the twin of importedBuckets (same monthly rule, same
//     Monday weeks). Not a port: shared code.
//   - Breakdowns (mechanism B) merge in SQL BEFORE every limit (rule 5), as UNION ALL + GROUP BY with
//     constant presence markers. ClickHouse's final statement runs without join_use_nulls, where an
//     unmatched FULL OUTER JOIN side reads its type's default ('' and 0) instead of NULL
//     (today_single_pass_ch_sql.go's closing comment), so the Postgres join shape cannot be copied.
//     The imported side of every card is ImportedCHFamilySQL, one SELECT per family whose key
//     expressions are the ClickHouse twins of importedSingleDimension, importedGeoDimension,
//     importedCampaigns, the referrer and channel sides (stats.go) and the goals side (GetGoalCounts).

// ImportedMerge is what one ClickHouse build merges: the imported days [From, Through] of ImportID,
// read from its ready generation Gen, for the card families in Families. A nil *ImportedMerge merges
// nothing, and every statement then runs byte-for-byte what it ran before this existed.
type ImportedMerge struct {
	ImportID string
	// Gen is the ready generation whose triple is exactly the request's (ImportMergePlan.Key).
	Gen     string
	From    string
	Through string
	// Families are the card families that merge, sorted: the seam's dimension names
	// (ImportableDimensions) and ImportedEventsFamily for the goals card. The headline and the day,
	// week and month series always merge when a merge exists (rule 6 exempts them).
	Families []string
}

// Has reports whether family merges.
func (m *ImportedMerge) Has(family string) bool {
	if m == nil {
		return false
	}
	for _, f := range m.Families {
		if f == family {
			return true
		}
	}
	return false
}

// CacheKey identifies the merge for a shared build's cache key: two builds of one (site, range,
// filters) with different merges are different builds (chdash.SharedBuildKey.Imported).
func (m *ImportedMerge) CacheKey() string {
	if m == nil {
		return ""
	}
	return m.ImportID + "|" + m.Gen + "|" + m.From + "|" + m.Through + "|" + strings.Join(m.Families, ",")
}

// ImportMergePlan is the ONE decision both ClickHouse engines' gates read for a request whose
// import scope is in hand (design §4.1): what would merge on the Postgres path, from the same
// scope, the same clip and the same rule-6 probe. Its zero value merges nothing.
type ImportMergePlan struct {
	// Span is what an unfiltered read of the range merges (nil: nothing, so the request is
	// ClickHouse-eligible as if the site had never imported).
	Span *ImportedSpan
	// Key is the request's mirror triple (import, bound, version): the generation a merge must
	// read. Set whenever Span is.
	Key ImportMirrorKey
	// Families are the card families that merge (sorted), as ImportedMerge.Families.
	Families []string
	// Filtered is true when a filter left the imported days out (rule 1): nothing merges, and the
	// request is ClickHouse-eligible with no merge (the design's Phase 0).
	Filtered bool
	// Unsupported names a shape a ClickHouse merge does not answer yet (Postgres serves it, counted),
	// "" otherwise. Today one: an event_name-only filter with imported days in range, where the
	// cards merge (their filters are stripped of event_name) but campaigns and goals do not.
	Unsupported string
}

// Merges reports whether anything merges.
func (p ImportMergePlan) Merges() bool { return p.Span != nil }

// Has reports whether family's card merges.
func (p ImportMergePlan) Has(family string) bool {
	for _, f := range p.Families {
		if f == family {
			return true
		}
	}
	return false
}

// ImportMergeFamilies are the card families a merge plan probes, in rule-6 order: every importable
// dimension (ImportableDimensions) and the goals card's ImportedEventsFamily. The dimensions only
// public surfaces read (utm_source, utm_medium, utm_campaign) are among them, so their arms ask the
// same plan.
var ImportMergeFamilies = append(append([]string(nil), ImportableDimensions...), ImportedEventsFamily)

// PlanImportMerge decides what a read of [start, end] under filters would merge on the Postgres
// path, for the request's own scope. It issues no query when nothing can merge (no import, a range
// outside the clip, a surface that withholds the source); otherwise its one Postgres probe is
// importSupplies' — the same memoised read the request's provenance already made, so a dashboard
// pays nothing new for it.
//
// Filters: a pageview filter leaves every card's imported days out (rule 1; campaigns and goals
// read the unstripped filters, which hold it too), so nothing merges and the plan says Filtered.
// An event_name-only filter leaves the cards merged but campaigns and goals not — a split no
// ClickHouse build expresses yet, so the plan says Unsupported.
func (c *Client) PlanImportMerge(ctx context.Context, scope *ImportScope, start, end time.Time, filters []DimensionFilter) (ImportMergePlan, error) {
	if scope == nil || scope.Coverage == nil {
		return ImportMergePlan{}, nil
	}
	return c.planImportMerge(ctx, scope, start, end, filters)
}

// PlanMergePage is PlanMerge for a page's filters with their event conditions. An event condition
// leaves every card's imported days out, as a pageview filter does (rule 1): an import has no visitor
// to test, so nothing merges and the plan says Filtered whenever imported days are in range.
func (s *ImportScope) PlanMergePage(ctx context.Context, start, end time.Time, pf PageFilters) (ImportMergePlan, error) {
	if pf.HasEvents() {
		if s == nil || s.Coverage == nil {
			return ImportMergePlan{}, nil
		}
		return ImportMergePlan{Filtered: s.mergeSpan(start, end) != nil}, nil
	}
	return s.PlanMerge(ctx, start, end, pf.Dimensions)
}

// PlanMerge is PlanImportMerge on the Client that loaded the scope.
func (s *ImportScope) PlanMerge(ctx context.Context, start, end time.Time, filters []DimensionFilter) (ImportMergePlan, error) {
	if s == nil || s.Coverage == nil {
		return ImportMergePlan{}, nil
	}
	if s.client == nil {
		return ImportMergePlan{}, errors.New("plan import merge: the scope was not loaded by a Client")
	}
	return s.client.planImportMerge(ctx, s, start, end, filters)
}

func (c *Client) planImportMerge(ctx context.Context, scope *ImportScope, start, end time.Time, filters []DimensionFilter) (ImportMergePlan, error) {
	if len(StripEventNameFilter(filters)) > 0 {
		return ImportMergePlan{Filtered: scope.mergeSpan(start, end) != nil}, nil
	}
	span := scope.mergeSpan(start, end)
	if span == nil {
		return ImportMergePlan{}, nil
	}
	if len(filters) > 0 {
		return ImportMergePlan{Unsupported: "event_name_filter"}, nil
	}
	cov := scope.Coverage
	plan := ImportMergePlan{
		Span: span,
		Key:  ImportMirrorKey{ImportID: cov.ImportID, SiteID: scope.SiteID, Through: cov.Through, Version: cov.MirrorVersion},
	}
	for _, f := range ImportMergeFamilies {
		supplied, err := c.importSupplies(ctx, scope, span, f)
		if err != nil {
			return ImportMergePlan{}, fmt.Errorf("plan import merge: %w", err)
		}
		if supplied {
			plan.Families = append(plan.Families, f)
		}
	}
	plan.Families = sortedCopy(plan.Families)
	return plan, nil
}

// Merge is the plan's ImportedMerge for its ready generation gen.
func (p ImportMergePlan) Merge(gen string) *ImportedMerge {
	if p.Span == nil {
		return nil
	}
	return &ImportedMerge{ImportID: p.Span.ImportID, Gen: gen, From: p.Span.From, Through: p.Span.Through, Families: p.Families}
}

// MirrorGeneration memoises, on the request's scope, the ready generation of the scope's mirror key
// (or that there is none), so every ClickHouse arm of one request binds the same generation: the
// lookup runs once, however many cards ask. lookup is the ClickHouse read
// (chdash.Client.ImportedGeneration); a failed lookup is not memoised.
func (s *ImportScope) MirrorGeneration(lookup func() (string, bool, error)) (string, bool, error) {
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	if s.mirrorDone {
		return s.mirrorGen, s.mirrorReady, nil
	}
	gen, ok, err := lookup()
	if err != nil {
		return "", false, err
	}
	s.mirrorGen, s.mirrorReady, s.mirrorDone = gen, ok, true
	return gen, ok, nil
}

// ErrImportedHistoryNotReady is a request that must merge an import whose ClickHouse copy is not
// ready yet, after the ingest cut. Before the cut such a request keeps the Postgres path (exact: the
// per-card leaves read Postgres `events` and merge the imported_* tables); after it that path is
// refused, because `events` receives nothing, so the request has no answer until the reconciler has
// copied the import (internal/analytics/chimport): at most one pass (30 s) plus the copy after an
// import completes, its version moves or a drift check retires its copy; longer for a copy of a
// million rows or more that meets the 19:00-20:00 UTC peak, and on a pod in its first two minutes.
// It is a matter of time and never of the request's shape: the API answers 503 with Retry-After, and
// a retry made once the copy is ready is served. Serving the native rows without the imported days
// instead would answer with totals that are silently low.
var ErrImportedHistoryNotReady = errors.New("imported history: its ClickHouse copy is not ready yet")

// ImportedNotReadyClass is ErrImportedHistoryNotReady's label on the error counters
// (pulse_analytics_read_error_total{class}, pulse_dashboard_engine_error_total{reason}), apart from
// the ClickHouse failure classes: nothing failed on ClickHouse, so a query over those counters can
// leave it out (a sum over every class counts both). metrics.WarmAnalyticsRead spells it too (that
// package cannot import this one).
const ImportedNotReadyClass = "imported_not_ready"

// sortedCopy returns a sorted copy.
func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// ─── The imported side of a ClickHouse build ────────────────────────────────────────────────────

// importedCHBase is every imported read's WHERE: the request's import, its ready generation (the
// partition), the site, and the clipped span. Named parameters: {imp_id:UUID}, {imp_gen:UUID},
// {site_id:UUID}, {imp_from:Date32}, {imp_through:Date32}.
const importedCHBase = `import_id = {imp_id:UUID} AND gen = {imp_gen:UUID} AND site_id = {site_id:UUID}
				AND date >= {imp_from:Date32} AND date <= {imp_through:Date32}`

// ImportedCHCard maps a merge family onto the ClickHouse statement's card name.
func ImportedCHCard(family string) string {
	switch family {
	case "entry_page":
		return "entry"
	case "exit_page":
		return "exit"
	case ImportedEventsFamily:
		return "goal"
	}
	return family
}

// importedCHHide is the hide-unknown clause of country (geo=false) and region/city (geo=true),
// on the RAW stored values, exactly as importedSingleDimension / importedGeoDimension apply it.
func importedCHHide(geo bool) string {
	h := ` AND ({hide_unknown:UInt8} = 0 OR (value NOT IN ('', 'Unknown')`
	if geo {
		h += ` AND parent NOT IN ('', 'Unknown')`
	}
	return h + `))`
}

// ImportedCHFamilySQL is one family's imported side on ClickHouse: one row per key, columns
// (k1, k2, k3, k4, k5 String, pageviews, visits, visitors Int64), from the request's generation.
// The key expressions are the Postgres sides' twins:
//   - page / entry_page / exit_page: `value` (imported_dimensions); entry and exit rank by VISITS
//     (stats_extra.go), which this returns in `visits`;
//   - country, browser, os, device, language, screen_resolution: `value` (importedSingleDimension;
//     device's native column is device_type, the stored values are the same vocabulary);
//   - region, city: (value, parent), an empty parent read as 'Unknown' (importedGeoDimension);
//   - referrer: the stored hostname convention (stats.go's referrerSide);
//   - channel: the native classifier over the stored referrer and utm_medium, a NULL medium read
//     as the empty string (chChannelCaseExpr, the same text the native rows run);
//   - campaign: tagged rows only, (utm_source, utm_medium, utm_campaign, term, content), a NULL
//     medium or campaign and the term and content read as the empty string (importedCampaigns);
//   - utm_source / utm_medium / utm_campaign: the rows carrying that tag, keyed by its value
//     (importedUTMDimension);
//   - events (the goals card): `name`, `count` in the pageviews column, SUM(COALESCE(visitors, 0)).
//
// A NULL pageviews or visits contributes 0 (importedPageviewsVisitors / importedVisitsVisitors), and
// no key column can be NULL — what makes UNION ALL + GROUP BY equal to the Postgres FULL OUTER JOIN.
func ImportedCHFamilySQL(family string) string {
	dim := func(keys, group, extra string) string {
		return fmt.Sprintf(`SELECT %s, toInt64(sum(coalesce(pageviews, 0))) AS pageviews, toInt64(sum(coalesce(visits, 0))) AS visits,
				toInt64(sum(visitors)) AS visitors
			FROM pulse_imported.imported_dimensions
			WHERE %s AND dimension = '%s'%s
			GROUP BY %s`, keys, importedCHBase, family, extra, group)
	}
	acq := func(keys, group, extra string) string {
		return fmt.Sprintf(`SELECT %s, toInt64(sum(pageviews)) AS pageviews, toInt64(sum(visits)) AS visits,
				toInt64(sum(visitors)) AS visitors
			FROM pulse_imported.imported_acquisition
			WHERE %s%s
			GROUP BY %s`, keys, importedCHBase, extra, group)
	}
	const one = `value AS k1, '' AS k2, '' AS k3, '' AS k4, '' AS k5`
	switch family {
	case "page", "entry_page", "exit_page", "browser", "os", "device", "language", "screen_resolution":
		return dim(one, "value", "")
	case "country":
		return dim(one, "value", importedCHHide(false))
	case "region", "city":
		return dim(`value AS k1, if(parent = '', 'Unknown', parent) AS k2, '' AS k3, '' AS k4, '' AS k5`, "value, parent", importedCHHide(true))
	case "referrer":
		return acq(`referrer AS k1, '' AS k2, '' AS k3, '' AS k4, '' AS k5`, "referrer", "")
	case "channel":
		return acq(chChannelCaseExpr("referrer", "utm_medium")+` AS k1, '' AS k2, '' AS k3, '' AS k4, '' AS k5`, "k1", "")
	case "campaign":
		return acq(`assumeNotNull(utm_source) AS k1, coalesce(utm_medium, '') AS k2, coalesce(utm_campaign, '') AS k3, '' AS k4, '' AS k5`,
			"k1, k2, k3", ` AND utm_source IS NOT NULL AND utm_source != ''`)
	case "utm_source", "utm_medium", "utm_campaign":
		return acq(fmt.Sprintf(`assumeNotNull(%s) AS k1, '' AS k2, '' AS k3, '' AS k4, '' AS k5`, family), "k1",
			fmt.Sprintf(` AND %[1]s IS NOT NULL AND %[1]s != ''`, family))
	case ImportedEventsFamily:
		return fmt.Sprintf(`SELECT name AS k1, '' AS k2, '' AS k3, '' AS k4, '' AS k5, toInt64(sum(count)) AS pageviews,
				toInt64(0) AS visits, toInt64(sum(coalesce(visitors, 0))) AS visitors
			FROM pulse_imported.imported_events
			WHERE %s
			GROUP BY name`, importedCHBase)
	}
	panic(fmt.Sprintf("imported history: no ClickHouse side for family %q", family))
}

// importedCHStatementFamilies are the families the dashboard statement's ch_imp holds (the public
// UTM dimensions are not dashboard cards).
var importedCHStatementFamilies = []string{
	"page", "entry_page", "exit_page", "referrer", "channel", "campaign",
	"country", "region", "city", "device", "browser", "os", "language", "screen_resolution",
	ImportedEventsFamily,
}

// importedCHDimCards are the standard-dimension cards ch_dim_merged takes imported rows for.
var importedCHDimCards = []string{"referrer", "channel", "country", "city", "region", "language", "browser", "os", "device", "screen_resolution"}

// buildCHImpSQL materializes `ch_imp`: every merging family's imported rows for the request, one
// narrow table (card, k1..k5, pageviews, visits, visitors) — a real temporary table, never a CTE
// the final statement would re-run at each of its references (buildCHDimOutSQL's lesson). A
// family not in {imp_families:Array(String)} contributes no rows, so one statement text serves
// every merge plan.
func buildCHImpSQL() string {
	var parts []string
	for _, f := range importedCHStatementFamilies {
		parts = append(parts, fmt.Sprintf(`SELECT '%s' AS card, * FROM (%s) WHERE has({imp_families:Array(String)}, '%s')`,
			ImportedCHCard(f), ImportedCHFamilySQL(f), f))
	}
	return "CREATE TEMPORARY TABLE ch_imp AS\n" + strings.Join(parts, "\nUNION ALL\n")
}

// buildCHDimMergedSQL materializes `ch_dim_merged`: ch_dim_out (the native standard dimensions,
// one row per key) with the imported rows of the merging dimensions added BEFORE any ranking, by
// UNION ALL + GROUP BY. The measured columns (bounce rate, duration) come from the native row only,
// NULL on an imported-only key (D2); no_native / has_imported are the row's presence flags.
func buildCHDimMergedSQL() string {
	cards := make([]string, len(importedCHDimCards))
	for i, c := range importedCHDimCards {
		cards[i] = "'" + c + "'"
	}
	return fmt.Sprintf(`CREATE TEMPORARY TABLE ch_dim_merged AS
SELECT dim, value, parent, sum(pv) AS pageviews, sum(vis) AS visitors,
	anyIf(br, is_n = 1) AS bounce_rate, anyIf(ad, is_n = 1) AS avg_duration,
	toUInt8(max(is_n) = 0) AS no_native, max(is_i) AS has_imported
FROM (
	SELECT dim, value, parent, toInt64(pageviews) AS pv, toInt64(visitors) AS vis, bounce_rate AS br, avg_duration AS ad,
		toUInt8(1) AS is_n, toUInt8(0) AS is_i
	FROM ch_dim_out
	UNION ALL
	SELECT card, k1, k2, pageviews, visitors, CAST(NULL AS Nullable(Float64)), CAST(NULL AS Nullable(Float64)), toUInt8(0), toUInt8(1)
	FROM ch_imp WHERE card IN (%s)
) u
GROUP BY dim, value, parent`, strings.Join(cards, ", "))
}

// BuildTodaySinglePassClickHouseImportedSetupSQL is the unfiltered setup sequence plus ch_imp and
// ch_dim_merged: what a build with an ImportedMerge runs. A merge never runs filtered (a filter
// leaves the imported days out, rule 1), so there is no filtered variant. Call it per build and
// never keep its result in a package var: like TodaySinglePassClickHouseSetupSQL, its ch_marks
// stage follows CERBERUS_HOLDS_VISIBILITY, which NewClient applies after package init.
func BuildTodaySinglePassClickHouseImportedSetupSQL() []string {
	return append(BuildTodaySinglePassClickHouseSetupSQL(""), buildCHImpSQL(), buildCHDimMergedSQL())
}

// TodaySinglePassClickHouseImportedSQL is the final statement of a build with an ImportedMerge:
// TodaySinglePassClickHouseSQL with every mergeable card reading its merged source. Built once.
var TodaySinglePassClickHouseImportedSQL = buildTodaySinglePassCHFinalQueryWith(chFinalQueryOpts{imported: true})

// importedCHDropSQL drops the two imported stages (TodaySinglePassClickHouseDropSQL drops the rest).
var importedCHDropSQL = []string{
	"DROP TEMPORARY TABLE IF EXISTS ch_dim_merged",
	"DROP TEMPORARY TABLE IF EXISTS ch_imp",
}

// TodaySinglePassClickHouseImportedDropSQL is TodaySinglePassClickHouseDropSQL plus the two
// imported stages, dependency-reverse.
var TodaySinglePassClickHouseImportedDropSQL = append(append([]string(nil), importedCHDropSQL...), TodaySinglePassClickHouseDropSQL...)

// ImportedCHParams are a merge's named parameters, added to TodaySinglePassClickHouseParams'.
func ImportedCHParams(m *ImportedMerge) map[string]any {
	families := m.Families
	if families == nil {
		families = []string{}
	}
	return map[string]any{
		"imp_id":       m.ImportID,
		"imp_gen":      m.Gen,
		"imp_from":     m.From,
		"imp_through":  m.Through,
		"imp_families": families,
	}
}

// ─── Flags on the tagged rows ───────────────────────────────────────────────────────────────────

// The merged statement carries a breakdown row's presence flags in a slot its card leaves NULL
// otherwise: n3 for the standard dimensions, pages, entry, exit and campaigns; n5 for goals (whose
// n3 and n4 carry native_count and native_visitors). Bit 0: no native row; bit 1: an imported row.
const (
	importedFlagNoNative = 1
	importedFlagImported = 2
)

func sourcesFromFlags(flags int64) RowSources {
	return RowSources{NoNative: flags&importedFlagNoNative != 0, Imported: flags&importedFlagImported != 0}
}

// ─── Headline and series: mechanism A, shared Go code ───────────────────────────────────────────

// ImportedBucket is one bucket of imported headline counts read from ClickHouse (importedBucket,
// exported for internal/analytics/chdash, which runs ImportedBucketsCHSQL).
type ImportedBucket = importedBucket

// ImportedBucketsCHSQL is importedBuckets' ClickHouse twin over the request's generation: day,
// Monday-week or month buckets of imported_daily, the month carrying imported_monthly's unique
// count when the month lies wholly inside the span and the source counted the whole month, else
// the sum of its days. Columns: (day String 'YYYY-MM-DD', pageviews, visits, visitors Int64),
// ordered by day. The monthly join reads no join_use_nulls: an unmatched month reads full_month =
// false, which takes the day sum — exactly Postgres's LEFT JOIN with a NULL full_month.
func ImportedBucketsCHSQL(interval string) (string, error) {
	const base = `import_id = {imp_id:UUID} AND gen = {imp_gen:UUID} AND site_id = {site_id:UUID}
			AND date >= {imp_from:Date32} AND date <= {imp_through:Date32}`
	switch interval {
	case "day":
		return `SELECT toString(date), toInt64(pageviews), toInt64(visits), toInt64(visitors)
			FROM pulse_imported.imported_daily WHERE ` + base + ` ORDER BY date`, nil
	case "week":
		return `SELECT toString(toMonday(date)) AS d, toInt64(sum(pageviews)), toInt64(sum(visits)), toInt64(sum(visitors))
			FROM pulse_imported.imported_daily WHERE ` + base + ` GROUP BY d ORDER BY d`, nil
	case "month":
		return `WITH months AS (
				SELECT toStartOfMonth(date) AS month, sum(pageviews) AS pv, sum(visits) AS vs, sum(visitors) AS dv
				FROM pulse_imported.imported_daily WHERE ` + base + `
				GROUP BY month
			)
			SELECT toString(m.month), toInt64(m.pv), toInt64(m.vs),
				toInt64(if(m.month >= {imp_from:Date32} AND addDays(addMonths(m.month, 1), -1) <= {imp_through:Date32} AND mo.full_month,
					mo.visitors, m.dv))
			FROM months m
			LEFT JOIN (
				SELECT month, visitors, full_month FROM pulse_imported.imported_monthly
				WHERE import_id = {imp_id:UUID} AND gen = {imp_gen:UUID}
			) mo ON mo.month = m.month
			ORDER BY m.month`, nil
	}
	return "", fmt.Errorf("imported buckets: interval %q is not day, week or month", interval)
}

// ApplyImportedHeadlineAndSeries merges a build's imported headline and series in Go, with the
// Postgres leaves' own functions: the month buckets added to the headline (addImportedTotals: counts
// only, the rates and MeasuredVisits stay native), the day buckets into the day series, the week or
// month buckets into the long-range series — never the hour or minute series, which an imported day
// cannot be split into (seriesMergesImported). DailyStats is merged when the build's interval is a
// mergeable grain. Every argument may be nil when that grain was not built.
func ApplyImportedHeadlineAndSeries(dash *TodayDashboard, interval string, months, days, weeks, monthSeries []ImportedBucket) {
	if dash == nil {
		return
	}
	if dash.Stats != nil {
		var t importedBucket
		for _, m := range months {
			t.Pageviews += m.Pageviews
			t.Visits += m.Visits
			t.Visitors += m.Visitors
		}
		addImportedTotals(dash.Stats, t)
	}
	mergeImportedSeries(dash.SeriesDay, days)
	mergeImportedSeries(dash.SeriesWeek, weeks)
	mergeImportedSeries(dash.SeriesMonth, monthSeries)
	switch interval {
	case "day":
		mergeImportedSeries(dash.DailyStats, days)
	case "week":
		mergeImportedSeries(dash.DailyStats, weeks)
	case "month":
		mergeImportedSeries(dash.DailyStats, monthSeries)
	}
}

// MergeImportedSeries is mergeImportedSeries, exported for a series read that is not a whole
// dashboard (chdash's week/month series).
func MergeImportedSeries(stats []*DailyStat, buckets []ImportedBucket) {
	mergeImportedSeries(stats, buckets)
}
