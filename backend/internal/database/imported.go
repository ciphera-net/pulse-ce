package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/lib/pq"
)

// ─── Imported history: the read seam (PULSE-83 M3, PULSE-101) ────────────────
//
// Design: an internal note §3.5–§3.7.
//
// 🔑 THE SEAM IS THE LEAF FUNCTIONS, NOT A HANDLER LAYER. MCP, the public API and the exports
// call GetStatsForDateRange & co. directly (mcp_tools.go, publicv1_stats.go, export.go), so a
// merge in the dashboard handlers would have missed every one of them — the design review's first
// blocker. Each leaf the §3.5 table marks "yes" asks importedSpan what it may merge, and reads the
// imported side through the helpers in this file; nothing else computes a dashboard number from
// imported_*.
//
// The rules, in the order a read applies them:
//
//  1. ANY FILTER → NOTHING IMPORTED, AND NOTHING READ. importedSpan returns before it looks at the
//     site. The imported tables carry no per-visit rows, so a filtered imported number cannot
//     exist; blending an unfiltered one into a filtered view would be a lie.
//  2. sites.import_through IS NULL → NO IMPORT. The ~every site that never imports pays the one
//     column its loaded row already carries (Site.ImportThrough), or one primary-key read of
//     `sites` when the caller did not hand the seam a scope — never a data_imports query.
//  3. THE CLIP. An imported day counts only inside [range_start, import_through], inside the
//     requested days, inside the history window (D3), and strictly BEFORE the day of the first
//     native pageview — that day computed now, in the site's CURRENT zone, from an INSTANT, so a
//     timezone change after the import moves the boundary with the native data. The instant is the
//     earlier of the one recorded when the import was planned (native_start_at) and the first
//     pageview the events count NOW (importCoverage): Cerberus can give a convicted session back
//     after the plan, which moves Pulse's own first day earlier, and no day may ever be counted by
//     both instruments.
//  4. COUNTS ADD, DEFINITIONS DO NOT BLEND (D2). Pageviews, visits and visitors add. Bounce rate,
//     duration, scroll depth and visible time stay Pulse-measured: computed over native visits
//     only, and NULL — never 0 — where a range or a row has none.
//  5. BREAKDOWNS MERGE IN SQL BEFORE THE LIMIT. A native top-N merged afterwards drops an
//     imported-only key that should have ranked, and misranks the rest (the review's second
//     blocker); see breakdown.
//  6. A CARD MERGES ONLY WHAT THE IMPORT HOLDS. No source supplies every dimension (GA4 has no exit
//     pages; Plausible's export and Fathom no language or screen size; Simple Analytics no region
//     or city), so every breakdown merges, and says `included`, only when the import holds that
//     dimension's rows inside the clipped span; otherwise it runs its native query and its
//     provenance says "surface_unsupported" (importSupplies, DimensionProvenance). The headline
//     and the series are exempt: every source writes imported_daily.
//
// 🔑 ONE SNAPSHOT PER REQUEST. A handler loads the site's ImportScope once (LoadImportScope, free
// when the site has no import), computes the response's provenance from it, and hands it to every
// leaf read through WithImportScope — so the numbers and the `imported` field that describes them
// come from the same coverage and the same clip, and cannot disagree even if the import is
// cancelled mid-request. Since M4 (PULSE-103) the public surfaces — the REST API, MCP and the
// exports — load theirs the same way. A caller that hands no scope gets one loaded per leaf read,
// with the same rules, including the read surface's (ReadSurface).

// ImportableDimensions is every breakdown the seam merges imported rows into, by the dimension's
// Pulse name ("campaign" is the dashboard's five-column campaigns table).
//
// It is the ALLOWLIST, not a description: importedSpan refuses any other dimension, so a card that
// must stay native — visitor timezones, funnels, journeys, the visitors surface, the /pages/table
// surface — cannot start reading imported rows because it was routed through a shared helper. The
// goals card merges imported events since M12, but NOT as a dimension: it enters under its own
// family, ImportedEventsFamily, because this list is also the public /breakdown route's and MCP's
// vocabulary, and neither serves goals.
//
// Being on the list makes a dimension MERGEABLE, not merged: each card merges only what the import
// actually holds (rule 6, importSupplies), so a source that cannot measure a dimension leaves that
// card native and says so.
var ImportableDimensions = []string{
	"page", "entry_page", "exit_page",
	"referrer", "channel", "campaign", "utm_source", "utm_medium", "utm_campaign",
	"country", "region", "city", "device", "browser", "os", "language", "screen_resolution",
}

// acquisitionDimensions are the importable dimensions read from imported_acquisition. Whether the
// import supplied them is ANY acquisition row in the span, not a TAGGED one: an untagged visit is a
// fact about the traffic (no campaign), not a sign the source cannot measure campaigns, so the
// campaign and UTM cards of an import whose days carried no tag still include those days.
var acquisitionDimensions = map[string]bool{
	"referrer": true, "channel": true, "campaign": true, "utm_source": true, "utm_medium": true, "utm_campaign": true,
}

// ImportedEventsFamily is the goals card's row family (PULSE-120 M12-f): imported_events. It is NOT
// an importable DIMENSION — ImportableDimensions is also the public /breakdown route's and MCP's
// vocabulary, and neither serves goals — so it enters the seam under its own name: importedSpan
// accepts it beside the allowlist, importSupplies probes imported_events for it, and
// EventsProvenance is its card's provenance. Only GetGoalCounts reads it.
const ImportedEventsFamily = "events"

// suppliedFamily is the row family that says whether the import supplied a dimension: its own
// imported_dimensions rows, or "acquisition" (or "events", the goals card's own family).
func suppliedFamily(dimension string) string {
	if acquisitionDimensions[dimension] {
		return "acquisition"
	}
	return dimension
}

// importedDimensionFamilies is every importable dimension stored in imported_dimensions (migration
// 195's CHECK list): what importSupplies probes there.
var importedDimensionFamilies = func() []string {
	var out []string
	for _, d := range ImportableDimensions {
		if !acquisitionDimensions[d] {
			out = append(out, d)
		}
	}
	return out
}()

// IsImportableDimension reports whether a dimension may merge imported rows.
func IsImportableDimension(dim string) bool {
	for _, d := range ImportableDimensions {
		if d == dim {
			return true
		}
	}
	return false
}

// Reasons an ImportedProvenance gives for imported days it did NOT count. Stable wire values, and
// the SAME constants the public contract publishes (pulse-api-go publicv1), so the member dashboard
// and the public surfaces cannot spell one reason two ways.
const (
	// ImportedReasonFiltered: a filter was active, so the imported days in range were left out
	// (rule 1). From/Through name the days that were left out.
	ImportedReasonFiltered = publicv1.ImportedReasonFiltered
	// ImportedReasonGranularity: the series is in buckets finer than a day (hour, minute), and an
	// imported day cannot be split into them. The headline beside it may still include the days.
	ImportedReasonGranularity = publicv1.ImportedReasonGranularity
	// ImportedReasonSurfaceUnsupported: the import holds no rows for this card's dimension in the
	// range — its source cannot measure it (GA4 has no exit pages; Plausible's export no language
	// or screen size; Simple Analytics no region or city) — so the card is Pulse-measured only.
	// From/Through name the imported days the card could not include.
	ImportedReasonSurfaceUnsupported = publicv1.ImportedReasonSurfaceUnsupported
	// ImportedReasonSurfaceExcluded: the surface answering the read does not serve history from
	// this import's source (MCP_EXCLUDED_IMPORT_SOURCES, the §2.3a hedge; see ReadSurface). It wins
	// over every other reason: no filter or dimension would bring the days in on this surface.
	ImportedReasonSurfaceExcluded = publicv1.ImportedReasonSurfaceExcluded
)

// ImportedProvenance says whether a response's numbers include imported history, and which days.
// It is computed from the SAME clip the merge uses (ImportScope.Span), so it cannot disagree with
// the numbers beside it.
//
// 🔑 It IS the public contract's type (design §3.5a, M4-a), not a copy of it: the member dashboard's
// `imported` / `imported_cards` and the public API's meta.imported, the MCP outputs' `imported`
// and the export headers are one shape and cannot drift. Wire shape:
//
//	{"included": bool, "from": "YYYY-MM-DD"|null, "through": "YYYY-MM-DD"|null, "source": "ga4"|null, "reason": "filtered"|null}
//
// From/Through/Source are set when imported days fall in the range (whether or not they were
// counted), and null otherwise — never "": included=false with every string null means the range
// touches no imported day, or the site has no import. Reason is null unless days were left out.
type ImportedProvenance = publicv1.Imported

// Row instruments: which instrument measured a breakdown row or a series bucket (M4-c). The public
// contract's constants.
const (
	InstrumentMeasured = publicv1.InstrumentMeasured
	InstrumentImported = publicv1.InstrumentImported
	InstrumentMixed    = publicv1.InstrumentMixed
)

// RowSources is which instruments contributed to one breakdown row: the per-key presence flags the
// merged query selects (breakdown.query). Carried on every breakdown row struct, never serialised.
//
// 🔑 THE ZERO VALUE IS "measured". A read that merged nothing — every site without an import, every
// filtered read, every card the import does not supply — never touches it, so a native-only row is
// Pulse-measured by construction and no leaf has to remember to say so.
type RowSources struct {
	// NoNative: no Pulse-measured row contributed (the key came from the imported side only).
	NoNative bool
	// Imported: an imported row contributed.
	Imported bool
}

// Instrument is the row's `instrument` wire value.
func (r RowSources) Instrument() string {
	switch {
	case !r.Imported:
		return InstrumentMeasured
	case r.NoNative:
		return InstrumentImported
	default:
		return InstrumentMixed
	}
}

// sourcesDest is where a breakdown leaf scans a row's two presence columns: none when the read
// merged nothing (span nil: the native query, which selects no such columns), else NoNative and
// Imported, in the order breakdown.query selects them. A leaf that forgot them would fail its
// scan on the first merged row — loudly, never as a silently "measured" row.
func sourcesDest(span *ImportedSpan, r *RowSources) []any {
	if span == nil {
		return nil
	}
	return []any{&r.NoNative, &r.Imported}
}

// ImportCoverage is a site's visible import: the one non-cancelled import, while
// sites.import_through is set.
type ImportCoverage struct {
	ImportID string
	Source   string
	// RangeStart and Through are days on the SOURCE's calendar (YYYY-MM-DD). The read path places
	// an imported day on the site-local day of the same date (§3.7): Google's 2025-03-01 is the
	// site's 2025-03-01, whatever the two zones.
	RangeStart string
	// Through is sites.import_through: range_end on completion, the last whole day of a failed one.
	Through        string
	SourceTimezone string
	// NativeStartAt is where Pulse-measured history starts, as an INSTANT: the earlier of the first
	// counted native pageview when the import was planned (data_imports.native_start_at) and the
	// first one the events count now; nil when there is neither. Its day is computed at READ time,
	// in the site's current zone (Span).
	NativeStartAt *time.Time
	// MirrorVersion is data_imports.mirror_version (migration 229), read in the SAME statement as
	// Through: the counter the database bumps whenever a write changes a row this import exposes.
	// (ImportID, Through, MirrorVersion) is the key of the ClickHouse copy a read may use
	// (internal/analytics/chimport): a copy of any other triple is never read. No Postgres read uses
	// it.
	MirrorVersion int64
}

// ImportedSpan is what one read merges: the imported days [From, Through], inclusive, of ImportID.
// A nil span means nothing imported is counted.
type ImportedSpan struct {
	ImportID string
	Source   string
	From     string
	Through  string
}

// Instrument is the instrument of a series bucket covering the days [first, last] (YYYY-MM-DD,
// inclusive; a day bucket passes one day twice), decided by the SPAN, never by whether the source
// reported a row: a day inside the span is imported even when the source counted nobody that day,
// and any other day is Pulse-measured, zero or not (M4-c). A week or month bucket that straddles
// the span's edge adds both, so it is mixed. A nil span (nothing merged) makes every bucket
// measured.
//
// The caller passes the bucket's days INSIDE the requested range: a week bucket whose first days
// precede the range holds no data for them, from either instrument.
func (s *ImportedSpan) Instrument(first, last string) string {
	if s == nil || last < s.From || first > s.Through {
		return InstrumentMeasured
	}
	if first >= s.From && last <= s.Through {
		return InstrumentImported
	}
	return InstrumentMixed
}

// ImportScope is what the seam knows about one site for one request: the calendar its days are on,
// its history window, and its visible import (nil when it has none).
type ImportScope struct {
	SiteID string
	// Timezone is the site's CURRENT zone, the calendar of the requested days and of the native
	// boundary.
	Timezone string
	// RetentionMonths is the site's history window (ruling D3): its team's plan's retention
	// (Site.DataRetentionMonths). 0 keeps everything, which only a scope for an unknown site has.
	RetentionMonths int
	Coverage        *ImportCoverage
	// surface is the read surface the scope was loaded for (ReadSurface, from the loading
	// context), and excluded whether that surface withholds Coverage's source
	// (MCP_EXCLUDED_IMPORT_SOURCES). Decided once, at load: the numbers (importedSpan) and the
	// provenance (Provenance, DimensionProvenance) read the same flag.
	surface  ReadSurface
	excluded bool
	// now fixes "today" for the history window, so a merge and the provenance computed from one
	// scope agree even when a request straddles a midnight.
	now time.Time
	// supplied memoises importSupplies per span: which row families the import holds inside it,
	// read for every family in ONE statement, so each card's merge and its provenance decide from
	// the same read. The dashboard's fan-out asks from several goroutines, hence suppliedMu.
	suppliedMu sync.Mutex
	supplied   map[string]map[string]bool
	// client is the Client that loaded the scope: PlanMerge's rule-6 probe (importSupplies) runs
	// on it, so a gate holding only the scope (a handler whose store is an interface) can plan.
	client *Client
	// mirrorGen memoises the ClickHouse generation lookup (MirrorGeneration, imported_ch.go), so
	// every arm of one request binds the same copy.
	mirrorMu    sync.Mutex
	mirrorDone  bool
	mirrorReady bool
	mirrorGen   string
}

type importScopeKey struct{}

// ReadSurface names the surface a read answers for, where a surface must treat imported history
// differently from the rest. The zero value is every surface that has no rule of its own (the
// member dashboard, share links, the REST API, the exports).
type ReadSurface string

// ReadSurfaceMCP is the MCP server's tools. MCP_EXCLUDED_IMPORT_SOURCES withholds sources on it
// (design §2.3a: a hedge on serving one source's history to an AI vendor, built in regardless of
// whether counsel asks for it).
const ReadSurfaceMCP ReadSurface = "mcp"

type readSurfaceKey struct{}

// WithReadSurface marks every read given the returned context as answering for surface.
//
// 🔴 The mark is enforced INSIDE the seam, not by the caller: a leaf read that loads its own scope
// (no WithImportScope on its context, or one for another site) reads the mark from the same
// context, so a surface's exclusion holds on every path a number can take — including a handler
// that forgot to hand the leaf its scope.
func WithReadSurface(ctx context.Context, surface ReadSurface) context.Context {
	return context.WithValue(ctx, readSurfaceKey{}, surface)
}

func readSurfaceFrom(ctx context.Context) ReadSurface {
	s, _ := ctx.Value(readSurfaceKey{}).(ReadSurface)
	return s
}

// SetMCPExcludedImportSources sets the import sources the MCP surface withholds (config
// MCP_EXCLUDED_IMPORT_SOURCES, validated at boot). NewClient applies the configured list; this is
// for a Client built without one. Call it before the Client serves reads.
func (c *Client) SetMCPExcludedImportSources(sources []string) {
	m := make(map[string]bool, len(sources))
	for _, s := range sources {
		m[s] = true
	}
	c.mcpExcludedSources = m
}

// excludes reports whether surface withholds history imported from source.
func (c *Client) excludes(surface ReadSurface, source string) bool {
	return surface == ReadSurfaceMCP && c.mcpExcludedSources[source]
}

// applySurface records on scope the surface it is loaded for and whether that surface withholds
// its import's source.
func (c *Client) applySurface(ctx context.Context, scope *ImportScope) {
	scope.surface = readSurfaceFrom(ctx)
	scope.excluded = scope.Coverage != nil && c.excludes(scope.surface, scope.Coverage.Source)
}

// WithImportScope returns ctx carrying scope, so every leaf read given ctx for scope.SiteID merges
// against this one snapshot. A scope is only ever applied to its own site: a leaf reading another
// site ignores it and loads that site's own.
func WithImportScope(ctx context.Context, scope *ImportScope) context.Context {
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, importScopeKey{}, scope)
}

// LoadImportScope builds a site's scope from its loaded row. It issues NO query when the row's
// import_through is NULL (rule 2), which is every site that never imported.
func (c *Client) LoadImportScope(ctx context.Context, site *Site) (*ImportScope, error) {
	if site == nil {
		return nil, errors.New("load import scope: nil site")
	}
	scope := &ImportScope{SiteID: site.ID, Timezone: site.Timezone, RetentionMonths: site.DataRetentionMonths, now: time.Now(), client: c}
	if site.ImportThrough != nil {
		cov, err := c.importCoverage(ctx, site.ID)
		if err != nil {
			return nil, fmt.Errorf("load import scope: %w", err)
		}
		scope.Coverage = cov
	}
	c.applySurface(ctx, scope)
	return scope, nil
}

// ImportCoverage returns the site's visible import, or nil when it has none. It reads
// sites.import_through first and touches data_imports only when that is set.
func (c *Client) ImportCoverage(ctx context.Context, siteID string) (*ImportCoverage, error) {
	scope, err := c.loadImportScopeByID(ctx, siteID)
	if err != nil {
		return nil, err
	}
	return scope.Coverage, nil
}

// importScopeFor is the leaf reads' way to their site's scope: the request's, when a handler put
// one on ctx for this site AND this read surface, else a fresh one. A scope loaded for another
// surface is never reused: its exclusion was decided for that surface, and reusing it on the MCP
// surface could merge a source the MCP surface withholds.
func (c *Client) importScopeFor(ctx context.Context, siteID string) (*ImportScope, error) {
	if s, ok := ctx.Value(importScopeKey{}).(*ImportScope); ok && s != nil && s.SiteID == siteID && s.surface == readSurfaceFrom(ctx) {
		return s, nil
	}
	return c.loadImportScopeByID(ctx, siteID)
}

// loadImportScopeByID loads a scope from the sites row: one primary-key read, and a data_imports
// read only when import_through is set. An unknown site has no import.
func (c *Client) loadImportScopeByID(ctx context.Context, siteID string) (*ImportScope, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	scope := &ImportScope{SiteID: siteID, now: time.Now(), client: c}
	var hasImport bool
	var planID, heldPlanID sql.NullString
	err := c.getDB().QueryRowContext(ctx,
		`SELECT timezone, `+siteRetentionPlansSQL+`, import_through IS NOT NULL FROM sites WHERE id = $1`, siteID,
	).Scan(&scope.Timezone, &planID, &heldPlanID, &hasImport)
	if errors.Is(err, sql.ErrNoRows) {
		c.applySurface(ctx, scope)
		return scope, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load import scope: %w", err)
	}
	scope.RetentionMonths = siteRetentionMonths(planID, heldPlanID)
	if hasImport {
		if scope.Coverage, err = c.importCoverage(ctx, siteID); err != nil {
			return nil, fmt.Errorf("load import scope: %w", err)
		}
	}
	c.applySurface(ctx, scope)
	return scope, nil
}

// importCoverage is the coverage a scope clips with: the visible import, its native boundary moved
// EARLIER when the events now count a pageview before the one recorded at plan time. nil when the
// site has no visible import.
//
// 🔑 native_start_at is a snapshot of the COUNTED pageviews when the import was planned (§3.3), and
// what counts can grow backwards afterwards: ClearConviction gives a convicted session back (a
// rebuttal, a withdrawn rule), with no age limit. A pre-launch session convicted when the import
// was planned and released after it would otherwise put native pageviews on days the import also
// covers — the one overlap a read-time clip on the stored instant alone cannot see. Taking the
// earlier instant closes it. A LATER live instant (the first session convicted since) moves nothing:
// the import already ends before the stored instant's day. The events read is firstCountedPageview,
// one probe of idx_events_visible, and only a site with a visible import pays it.
func (c *Client) importCoverage(ctx context.Context, siteID string) (*ImportCoverage, error) {
	cov, err := c.visibleImport(ctx, siteID)
	if err != nil || cov == nil {
		return cov, err
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	first, err := c.firstCountedPageview(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("native boundary: %w", err)
	}
	if first.Valid && (cov.NativeStartAt == nil || first.Time.Before(*cov.NativeStartAt)) {
		t := first.Time
		cov.NativeStartAt = &t
	}
	return cov, nil
}

// visibleImport reads the site's visible import. import_through is read in the same statement, so
// the coverage never pairs one import's rows with a bound another transaction has since cleared —
// and so is mirror_version, so the (import, bound, version) triple a ClickHouse read keys on is one
// snapshot too. 🔴 Its FROM and WHERE are visibleImportFromWhere (imported_mirror.go), shared with the
// mirror's desired set (ListImportMirrorKeys), so the two can never disagree on what is visible.
// nil when a cancel won the race (import_through is cleared in the cancel's own transaction).
// Its NativeStartAt is the stored snapshot; importCoverage is what the clip reads.
func (c *Client) visibleImport(ctx context.Context, siteID string) (*ImportCoverage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var cov ImportCoverage
	err := c.getDB().QueryRowContext(ctx, `
		SELECT di.id, di.source, to_char(di.range_start, 'YYYY-MM-DD'), to_char(s.import_through, 'YYYY-MM-DD'),
		       COALESCE(di.source_timezone, ''), di.native_start_at, di.mirror_version`+
		visibleImportFromWhere+` AND s.id = $1`, siteID,
	).Scan(&cov.ImportID, &cov.Source, &cov.RangeStart, &cov.Through, &cov.SourceTimezone, &cov.NativeStartAt, &cov.MirrorVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("visible import: %w", err)
	}
	return &cov, nil
}

// Span is THE clip (rule 3): the imported days a read of [start, end] counts, or nil for none.
//
// Only WHOLE days count. A range that starts after its first day's midnight, or ends before its
// last day's final hour (see lastWholeDay for why an hour), leaves that day out: an imported day
// cannot be split, and counting all of it would put a day's traffic into a one-hour window (a live
// window just past midnight, the rolling 24 h). The product's own ranges run midnight to the last
// microsecond of a day, so every day of them is whole.
func (s *ImportScope) Span(start, end time.Time) *ImportedSpan {
	if s == nil || s.Coverage == nil {
		return nil
	}
	cov := s.Coverage
	loc := zoneOrUTC(s.Timezone)

	from := firstWholeDay(start, loc)
	through := lastWholeDay(end, loc)
	from = laterDay(from, cov.RangeStart)
	if floor := RetentionFloorDay(&Site{Timezone: s.Timezone, DataRetentionMonths: s.RetentionMonths}, s.now); floor != "" {
		from = laterDay(from, floor)
	}
	through = earlierDay(through, cov.Through)
	if cov.NativeStartAt != nil {
		// * The day BEFORE the first native pageview's day, in the site's zone as it is NOW
		// * (importCoverage has already taken the earlier of the recorded and the live instant).
		n := cov.NativeStartAt.In(loc)
		through = earlierDay(through, time.Date(n.Year(), n.Month(), n.Day()-1, 0, 0, 0, 0, time.UTC).Format(dayLayout))
	}
	if from == "" || through == "" || from > through {
		return nil
	}
	return &ImportedSpan{ImportID: cov.ImportID, Source: cov.Source, From: from, Through: through}
}

// Provenance describes what a read of [start, end] merged, from the same Span the leaf reads use.
// filtered is whether the read carried a filter (rule 1).
func (s *ImportScope) Provenance(start, end time.Time, filtered bool) ImportedProvenance {
	span := s.Span(start, end)
	if span == nil {
		return ImportedProvenance{}
	}
	from, through, source := span.From, span.Through, span.Source
	p := ImportedProvenance{Included: true, From: &from, Through: &through, Source: &source}
	switch {
	case s.excluded:
		p.Included, p.Reason = false, reasonPtr(ImportedReasonSurfaceExcluded)
	case filtered:
		p.Included, p.Reason = false, reasonPtr(ImportedReasonFiltered)
	}
	return p
}

func reasonPtr(r string) *string { return &r }

// SeriesProvenance is Provenance for a time series: an interval finer than a day includes nothing
// imported (ImportedReasonGranularity), because GetTimeSeriesStats merges day, week and month
// buckets only.
func (s *ImportScope) SeriesProvenance(start, end time.Time, interval string, filtered bool) ImportedProvenance {
	p := s.Provenance(start, end, filtered)
	if p.Included && !seriesMergesImported(interval) {
		p.Included, p.Reason = false, reasonPtr(ImportedReasonGranularity)
	}
	return p
}

// SeriesSpan is the span a time series read of [start, end] at interval merged — the same decision
// GetTimeSeriesStats makes through importedSpan — or nil when it merged nothing (a filter, an
// interval finer than a day, a surface that withholds the source, no imported day in range). A
// bucket's instrument is SeriesSpan(...).Instrument(its days).
func (s *ImportScope) SeriesSpan(start, end time.Time, interval string, filtered bool) *ImportedSpan {
	if filtered || !seriesMergesImported(interval) {
		return nil
	}
	return s.mergeSpan(start, end)
}

// mergeSpan is the span an unfiltered read of [start, end] merges: the clip, unless this scope's
// surface withholds the import's source.
func (s *ImportScope) mergeSpan(start, end time.Time) *ImportedSpan {
	if s == nil || s.excluded {
		return nil
	}
	return s.Span(start, end)
}

func seriesMergesImported(interval string) bool {
	return interval == "day" || interval == "week" || interval == "month"
}

// DimensionProvenance is Provenance for one breakdown card: `included` only when the import holds
// that dimension's rows inside the span (importSupplies — the same memoised read the card's leaf
// merged with), and otherwise ImportedReasonSurfaceUnsupported, naming the imported days the card
// could not include. That reason wins over "filtered": clearing a filter would not bring in a
// dimension the source never measured. ImportedReasonSurfaceExcluded wins over both.
func (c *Client) DimensionProvenance(ctx context.Context, scope *ImportScope, dimension string, start, end time.Time, filtered bool) (ImportedProvenance, error) {
	if !IsImportableDimension(dimension) {
		return ImportedProvenance{}, fmt.Errorf("imported history: %q is not an importable dimension", dimension)
	}
	p := scope.Provenance(start, end, filtered)
	span := scope.Span(start, end)
	if span == nil || scope.excluded {
		return p, nil
	}
	supplied, err := c.importSupplies(ctx, scope, span, dimension)
	if err != nil {
		return ImportedProvenance{}, err
	}
	if !supplied {
		p.Included, p.Reason = false, reasonPtr(ImportedReasonSurfaceUnsupported)
	}
	return p, nil
}

// EventsProvenance is DimensionProvenance for the goals card (PULSE-120 M12-f): `included` only when
// the import holds imported_events rows inside the span — every import made before M12 holds none,
// and neither does one whose customer left every event out — else "surface_unsupported", with the
// same precedence as a breakdown card's (excluded, then unsupported, then filtered).
func (c *Client) EventsProvenance(ctx context.Context, scope *ImportScope, start, end time.Time, filtered bool) (ImportedProvenance, error) {
	p := scope.Provenance(start, end, filtered)
	span := scope.Span(start, end)
	if span == nil || scope.excluded {
		return p, nil
	}
	supplied, err := c.importSupplies(ctx, scope, span, ImportedEventsFamily)
	if err != nil {
		return ImportedProvenance{}, err
	}
	if !supplied {
		p.Included, p.Reason = false, reasonPtr(ImportedReasonSurfaceUnsupported)
	}
	return p, nil
}

// importedSpan is every leaf read's entry to the seam. dimension is the breakdown being read ("" for
// the headline and the series); a dimension outside ImportableDimensions is a programming error. A
// breakdown whose rows the import does not hold inside the span gets no span (rule 6), and neither
// does any read on a surface that withholds the import's source (ReadSurface), so its leaf runs the
// native query exactly as before the seam existed.
func (c *Client) importedSpan(ctx context.Context, siteID string, start, end time.Time, filters []DimensionFilter, dimension string) (*ImportedSpan, error) {
	if dimension != "" && dimension != ImportedEventsFamily && !IsImportableDimension(dimension) {
		return nil, fmt.Errorf("imported history: %q is not an importable dimension", dimension)
	}
	if len(filters) > 0 {
		return nil, nil
	}
	scope, err := c.importScopeFor(ctx, siteID)
	if err != nil {
		return nil, err
	}
	span := scope.mergeSpan(start, end)
	if span == nil || dimension == "" {
		return span, nil
	}
	supplied, err := c.importSupplies(ctx, scope, span, dimension)
	if err != nil || !supplied {
		return nil, err
	}
	return span, nil
}

// importSupplies reports whether the scope's import holds rows of dimension's family inside span.
// The first ask for a span reads EVERY family in one statement — one primary-key probe each,
// imported_dimensions (import_id, dimension, date) and imported_acquisition (import_id, date) — so a
// dashboard's fourteen cards cost one round trip, only a site with a visible import pays it, and a
// card's provenance and its leaf read share the answer.
func (c *Client) importSupplies(ctx context.Context, scope *ImportScope, span *ImportedSpan, dimension string) (bool, error) {
	key := span.ImportID + "|" + span.From + "|" + span.Through
	scope.suppliedMu.Lock()
	defer scope.suppliedMu.Unlock()
	if families, ok := scope.supplied[key]; ok {
		return families[suppliedFamily(dimension)], nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT d.family, EXISTS (
			SELECT 1 FROM imported_dimensions x
			WHERE x.import_id = $1 AND x.site_id = $2 AND x.dimension = d.family
			  AND x.date >= $3::date AND x.date <= $4::date)
		FROM unnest($5::text[]) AS d(family)
		UNION ALL
		SELECT 'acquisition', EXISTS (
			SELECT 1 FROM imported_acquisition a
			WHERE a.import_id = $1 AND a.site_id = $2
			  AND a.date >= $3::date AND a.date <= $4::date)
		UNION ALL
		SELECT '`+ImportedEventsFamily+`', EXISTS (
			SELECT 1 FROM imported_events e
			WHERE e.import_id = $1 AND e.site_id = $2
			  AND e.date >= $3::date AND e.date <= $4::date)`,
		span.ImportID, scope.SiteID, span.From, span.Through, pq.Array(importedDimensionFamilies))
	if err != nil {
		return false, fmt.Errorf("imported history: supplied dimensions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	families := make(map[string]bool, len(importedDimensionFamilies)+2)
	for rows.Next() {
		var family string
		var held bool
		if err := rows.Scan(&family, &held); err != nil {
			return false, fmt.Errorf("imported history: supplied dimensions: scan: %w", err)
		}
		families[family] = held
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("imported history: supplied dimensions: %w", err)
	}
	if scope.supplied == nil {
		scope.supplied = map[string]map[string]bool{}
	}
	scope.supplied[key] = families
	return families[suppliedFamily(dimension)], nil
}

func zoneOrUTC(tz string) *time.Location {
	return SiteLocation(&Site{Timezone: tz})
}

// firstWholeDay is the first day of loc wholly inside a range starting at start. A second of slack
// absorbs a caller that rounds.
func firstWholeDay(start time.Time, loc *time.Location) string {
	l := start.In(loc)
	midnight := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	if l.Sub(midnight) > time.Second {
		midnight = time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
	}
	return midnight.Format(dayLayout)
}

// lastWholeDay is the last day of loc a range ending at end covers: the day end falls on, when end
// reaches into that day's final hour, else the day before.
//
// ⚠️ The final HOUR, not the final second, and on purpose: the member range parser ends a day at
// its midnight + 24 h − 1 µs (parseDateRange), which on a 25-hour DST fall-back day stops an hour
// short of the day's end. A one-second tolerance would drop that imported day from every range
// ending on it. No product range ends inside a day's last hour for any other reason; a live or
// rolling window is refused by its start (firstWholeDay) and ends on today, which is never imported.
func lastWholeDay(end time.Time, loc *time.Location) string {
	l := end.In(loc)
	next := time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, loc)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	if next.Sub(l) > time.Hour+time.Second {
		day = time.Date(l.Year(), l.Month(), l.Day()-1, 0, 0, 0, 0, loc)
	}
	return day.Format(dayLayout)
}

func laterDay(a, b string) string {
	if b > a {
		return b
	}
	return a
}

func earlierDay(a, b string) string {
	if b < a {
		return b
	}
	return a
}

// ─── The imported side of the headline and the series ────────────────────────

// importedBucket is one bucket of imported headline counts; Day is its first day.
type importedBucket struct {
	Day       string
	Pageviews int
	Visits    int
	Visitors  int
}

// importedBuckets reads the span's imported headline counts in day, week or month buckets.
//
// Visitors follow §3.6, the nearest honest analogue of Pulse's own monthly visitor identity:
//   - day: the source's per-day unique count, the same meaning as a native daily_stats row;
//   - week: the sum of the days' counts — the source has no weekly unique count, so a visitor
//     returning within the week counts once per day (documented, like the partial-month case);
//   - month: the source's month-level unique count (imported_monthly) when the month lies WHOLLY
//     inside the span and the source counted the whole month, else the sum of its days.
//
// The headline's range total is the month buckets added up: whole months by their monthly count,
// the partial months at either end by their days.
func (c *Client) importedBuckets(ctx context.Context, siteID string, span *ImportedSpan, interval string) ([]importedBucket, error) {
	var query string
	switch interval {
	case "day":
		query = `
			SELECT to_char(date, 'YYYY-MM-DD'), pageviews, visits, visitors
			FROM imported_daily
			WHERE import_id = $1 AND site_id = $2 AND date >= $3::date AND date <= $4::date
			ORDER BY date`
	case "week":
		query = `
			SELECT to_char(date_trunc('week', date::timestamp)::date, 'YYYY-MM-DD'),
				SUM(pageviews)::bigint, SUM(visits)::bigint, SUM(visitors)::bigint
			FROM imported_daily
			WHERE import_id = $1 AND site_id = $2 AND date >= $3::date AND date <= $4::date
			GROUP BY 1
			ORDER BY 1`
	case "month":
		query = `
			WITH months AS (
				SELECT date_trunc('month', date::timestamp)::date AS month,
					SUM(pageviews)::bigint AS pageviews, SUM(visits)::bigint AS visits,
					SUM(visitors)::bigint AS day_visitors
				FROM imported_daily
				WHERE import_id = $1 AND site_id = $2 AND date >= $3::date AND date <= $4::date
				GROUP BY 1
			)
			SELECT to_char(m.month, 'YYYY-MM-DD'), m.pageviews, m.visits,
				CASE WHEN m.month >= $3::date
				      AND (m.month + interval '1 month' - interval '1 day')::date <= $4::date
				      AND mo.full_month
				     THEN mo.visitors::bigint
				     ELSE m.day_visitors
				END
			FROM months m
			LEFT JOIN imported_monthly mo ON mo.import_id = $1 AND mo.month = m.month
			ORDER BY m.month`
	default:
		return nil, fmt.Errorf("imported buckets: interval %q is not day, week or month", interval)
	}
	rows, err := c.getDB().QueryContext(ctx, query, span.ImportID, siteID, span.From, span.Through)
	if err != nil {
		return nil, fmt.Errorf("imported buckets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []importedBucket
	for rows.Next() {
		var b importedBucket
		if err := rows.Scan(&b.Day, &b.Pageviews, &b.Visits, &b.Visitors); err != nil {
			return nil, fmt.Errorf("imported buckets: scan: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("imported buckets: %w", err)
	}
	return out, nil
}

// importedTotals is the span's imported headline: the month buckets added up (see importedBuckets).
func (c *Client) importedTotals(ctx context.Context, siteID string, span *ImportedSpan) (importedBucket, error) {
	months, err := c.importedBuckets(ctx, siteID, span, "month")
	if err != nil {
		return importedBucket{}, err
	}
	var t importedBucket
	for _, m := range months {
		t.Pageviews += m.Pageviews
		t.Visits += m.Visits
		t.Visitors += m.Visitors
	}
	return t, nil
}

// addImportedTotals merges the imported headline into a native one. The rates and their
// denominators stay Pulse-measured (D2): MeasuredVisits keeps the native visit count they divide by.
func addImportedTotals(stats *Stats, t importedBucket) {
	stats.Pageviews += t.Pageviews
	stats.Visitors += t.Visitors
	stats.Visits += t.Visits
}

// mergeImportedSeries adds imported buckets into a native series by bucket day. Every imported day
// is inside the requested range, so its bucket is already in the zero-filled series; one that is not
// (a caller's zone disagreeing with the site's) is dropped rather than invented.
//
// Visits: an imported-only bucket takes the imported visits; a bucket with native visitors and a
// known native visit count adds them; a native bucket whose visit count is NULL (a daily_stats row
// frozen before migration 164) stays NULL — half a count presented as a count would be an undercount
// nobody could see. The rates are untouched: the native query already leaves them NULL on a bucket
// with no native visitors.
func mergeImportedSeries(stats []*DailyStat, buckets []importedBucket) {
	if len(buckets) == 0 {
		return
	}
	byDay := make(map[string]importedBucket, len(buckets))
	for _, b := range buckets {
		byDay[b.Day] = b
	}
	for _, s := range stats {
		b, ok := byDay[s.Date.Format(dayLayout)]
		if !ok {
			continue
		}
		native := s.Visitors
		s.Pageviews += b.Pageviews
		s.Visitors += b.Visitors
		switch {
		case native == 0:
			v := b.Visits
			if s.Visits != nil {
				v += *s.Visits
			}
			s.Visits = &v
		case s.Visits != nil:
			v := *s.Visits + b.Visits
			s.Visits = &v
		}
	}
}

// ─── The imported side of the breakdowns ─────────────────────────────────────

// breakdown is a breakdown query split where the seam needs it: the native aggregate WITHOUT its
// ranking and limit, which run after imported rows are merged in (rule 5).
type breakdown struct {
	// native is the aggregate: one row per key, no ORDER BY, no LIMIT.
	native string
	// keys are the row key's output columns, in order.
	keys []string
	// counts are the columns that add across the two instruments.
	counts []string
	// measured are the Pulse-measured columns (bounce_rate, avg_duration): native values over native
	// visits, NULL on a row with none (D2).
	measured []string
	// orderBy is the dimension's own ranking, verbatim (e.g. `pageviews DESC, visitors DESC`).
	orderBy string
	// limit is the verbatim limit clause (`LIMIT $4`), or "".
	limit string
}

// importedSide is the imported half of a merged breakdown: a SELECT producing the breakdown's key
// columns under the SAME names, plus its count columns. It reads the site from $1 and the span from
// $p (import id), $p+1 and $p+2 (its first and last day).
type importedSide func(p int) string

// query returns the SQL and arguments for a breakdown. With no span it is the native query ranked
// and limited exactly as before the seam existed. With one, the native aggregate and the imported
// side are full-outer-joined on the key, their counts added, and the merged rows ranked by the
// dimension's own order and only then limited — so an imported-only key outranks native ones when
// its traffic says it should. The key columns tie-break the ranking, so a merged top-N is stable.
//
// A merged query also selects, LAST, the row's two presence flags (RowSources: no native row, an
// imported row), which the leaf scans through sourcesDest. Each side carries a constant marker
// column rather than being tested on a key or a count: the marker is non-NULL on every row a side
// produced and NULL only where the join found none, whatever that side's key or counts hold — and
// because both sides are one row per key, the flags describe the FINAL grouped row (a region under
// its country, a channel over its mapped tuples, a campaign's five columns).
func (b breakdown) query(span *ImportedSpan, side importedSide, args []any) (string, []any) {
	if span == nil {
		// * D2 (02-10-2026 PULSE-224 review, spec §5.3): append the row's own key column(s) as the
		// * FINAL tie-break -- the merged (span != nil) branch just below already does this
		// * (`ORDER BY %s, %s` with the key POSITIONS), so a plain, un-merged breakdown was the one
		// * shape left with no tie-break of its own, leaving two rows that genuinely tie on
		// * b.orderBy (e.g. two referrers with equal visitors AND pageviews) in whatever order the
		// * planner happens to produce -- nondeterministic, and liable to disagree with the Today
		// * single pass, which carries this identical tie-break on every one of its ranked cards.
		// * Harmless where a key is already the final orderBy term (goals' own hand-rolled query,
		// * which does not call this method, already ends on event_name) and otherwise exactly
		// * matches todaySinglePassDimOrderBy + the dimension's own key columns.
		// *
		// * 🔴 PULSE-236 (collation exactness): each appended key carries `COLLATE "C"` -- Postgres's
		// * database collation is en_US.utf8 (locale rules, case/punctuation-insensitive at the
		// * first level) while the ClickHouse engine compares String columns as raw bytes, so a
		// * default-collation tie-break could survive a limit boundary with a DIFFERENT row than
		// * ClickHouse keeps. "C" collation is Postgres's byte-order collation, matching ClickHouse
		// * exactly. Never applied to b.orderBy's own count columns -- those are numeric, not text.
		// *
		// * 🔴 `b.native` is wrapped in `SELECT * FROM (...) p236_ranked` before ORDER BY runs, not
		// * appended to directly -- measured directly at the prompt. Several callers rename their
		// * key column in the native SELECT's own output list (`rollupDimensionBreakdownImpl`'s
		// * `value AS referrer`, `rollupEntryExitBreakdown`'s `value AS path`,
		// * `rollupCampaignsBreakdown`'s five `split_part(...) AS utm_*`): Postgres's ORDER BY can
		// * reference such an alias BARE (a grammar special case for a plain ColId), but a
		// * `COLLATE "C"` clause forces normal expression resolution, which looks for an INPUT
		// * column of that name -- and the underlying relation only has `value`/`parent`, not the
		// * alias, so Postgres raises `column "referrer" does not exist" outright. Wrapping in a
		// * subquery re-materializes the alias as a genuine column of `p236_ranked`, which both
		// * forms of ORDER BY resolution can then see identically -- verified against the live
		// * database, the mismatched-alias case included.
		order := b.orderBy
		if len(b.keys) > 0 {
			keyCols := make([]string, len(b.keys))
			for i, k := range b.keys {
				keyCols[i] = fmt.Sprintf(`%s COLLATE "C"`, k)
			}
			order += ", " + strings.Join(keyCols, ", ")
		}
		return "SELECT * FROM (" + b.native + "\n\t\t) p236_ranked\n\t\tORDER BY " + order + "\n\t\t" + b.limit, args
	}
	p := len(args) + 1
	var cols, on, order []string
	// * PULSE-236: this branch's own tie-break used to be each key's ORDINAL position
	// * (`fmt.Sprint(i+1)`), which cannot carry a COLLATE clause -- Postgres parses a bare integer
	// * sort target as a column-position reference at the grammar level, and wrapping it in COLLATE
	// * turns it into an ordinary integer literal expression instead (which has no collation to
	// * override, and errors outright). Referencing the key by NAME instead needs the same
	// * subquery wrap the span==nil branch above needs, for a related but distinct reason: here
	// * BOTH `n` and `i` carry a real column of that name (the join's own two sides), so a bare,
	// * COLLATE-qualified reference is AMBIGUOUS, not merely absent (measured: `column reference
	// * "path" is ambiguous`) -- the unqualified-output-alias special case a bare ORDER BY term
	// * gets does not apply once COLLATE forces ordinary expression resolution. Wrapping in
	// * `p236_merged` exposes `cols`' own COALESCE(...) AS <key> as the ONE column of that name.
	for _, k := range b.keys {
		cols = append(cols, fmt.Sprintf("COALESCE(n.%[1]s, i.%[1]s) AS %[1]s", k))
		on = append(on, fmt.Sprintf("n.%[1]s = i.%[1]s", k))
		order = append(order, fmt.Sprintf(`%s COLLATE "C"`, k))
	}
	for _, c := range b.counts {
		cols = append(cols, fmt.Sprintf("COALESCE(n.%[1]s, 0) + COALESCE(i.%[1]s, 0) AS %[1]s", c))
	}
	for _, m := range b.measured {
		cols = append(cols, "n."+m)
	}
	cols = append(cols, "n.seam_native IS NULL AS no_native", "i.seam_imported IS NOT NULL AS has_imported")
	merged := fmt.Sprintf(`
		SELECT * FROM (
		SELECT %s
		FROM (SELECT *, TRUE AS seam_native FROM (%s
		) n0) n
		FULL OUTER JOIN (SELECT *, TRUE AS seam_imported FROM (%s
		) i0) i ON %s
		) p236_merged
		ORDER BY %s, %s
		%s`,
		strings.Join(cols, ", "), b.native, side(p), strings.Join(on, " AND "),
		b.orderBy, strings.Join(order, ", "), b.limit)
	return merged, append(args, span.ImportID, span.From, span.Through)
}

// importedDimensionSide reads one imported_dimensions dimension. keys are the SELECT's key
// expressions aliased to the native column names; groupBy their positions; measures the aggregate
// columns. extraWhere is appended to the WHERE (the hide-unknown clauses). The dimension name is
// one of migration 195's CHECK values, spliced from the callers' constants, never from input.
func importedDimensionSide(dimension, keys, groupBy, measures, extraWhere string) importedSide {
	return func(p int) string {
		return fmt.Sprintf(`
			SELECT %s, %s
			FROM imported_dimensions
			WHERE import_id = $%d AND site_id = $1 AND dimension = '%s'
			  AND date >= $%d::date AND date <= $%d::date%s
			GROUP BY %s`, keys, measures, p, dimension, p+1, p+2, extraWhere, groupBy)
	}
}

// importedAcquisitionSide reads imported_acquisition the same way.
func importedAcquisitionSide(keys, groupBy, measures, extraWhere string) importedSide {
	return func(p int) string {
		return fmt.Sprintf(`
			SELECT %s, %s
			FROM imported_acquisition
			WHERE import_id = $%d AND site_id = $1
			  AND date >= $%d::date AND date <= $%d::date%s
			GROUP BY %s`, keys, measures, p, p+1, p+2, extraWhere, groupBy)
	}
}

// importedPageviewsVisitors is the measure list of a breakdown ranked by pageviews and visitors. A
// source that does not measure pageviews for a dimension stores NULL, which contributes nothing to
// the sum: the row's pageviews then undercount by exactly what the source never measured, and its
// visitors are still counted.
const importedPageviewsVisitors = `SUM(COALESCE(pageviews, 0))::bigint AS pageviews, SUM(visitors)::bigint AS visitors`

// importedVisitsVisitors is the measure list of the entry- and exit-page breakdowns, whose count is
// VISITS (the source's sessions).
const importedVisitsVisitors = `SUM(COALESCE(visits, 0))::bigint AS visits, SUM(visitors)::bigint AS visitors`

// importedSingleDimension is the imported side of a one-column dimension breakdown whose native
// key is aliased `alias`. hideUnknown mirrors the native hide clause: a value the source could not
// resolve is stored as the dimension's Unknown (§3.4) — or empty — and is left out the same way.
func importedSingleDimension(dimension, alias string, hideUnknown bool) importedSide {
	hide := ""
	if hideUnknown {
		hide = ` AND value NOT IN ('', 'Unknown')`
	}
	return importedDimensionSide(dimension, `value AS `+alias, `1`, importedPageviewsVisitors, hide)
}

// importedGeoDimension is the imported side of region and city, keyed (name, country) like the
// native rows: the country code is the row's parent, and an unknown one reads 'Unknown' exactly as
// the native COALESCE(country, 'Unknown') does.
func importedGeoDimension(dimension, alias string, hideUnknown bool) importedSide {
	hide := ""
	if hideUnknown {
		hide = ` AND value NOT IN ('', 'Unknown') AND parent NOT IN ('', 'Unknown')`
	}
	return importedDimensionSide(dimension,
		`value AS `+alias+`, COALESCE(NULLIF(parent, ''), 'Unknown') AS country`, `1, 2`, importedPageviewsVisitors, hide)
}

// importedCampaigns is the imported side of the campaigns table: tagged acquisition rows only —
// utm_* are set only where the source saw a real tag (§3.4) — keyed like the native five columns.
// No source carries a term or content, so those are the empty string, exactly as for a native tag
// without them.
var importedCampaigns = importedAcquisitionSide(
	`utm_source, COALESCE(utm_medium, '') AS utm_medium, COALESCE(utm_campaign, '') AS utm_campaign,
				'' AS utm_term, '' AS utm_content`,
	`1, 2, 3`, `SUM(visitors)::bigint AS visitors, SUM(pageviews)::bigint AS pageviews`,
	` AND utm_source IS NOT NULL AND utm_source != ''`)

// importedUTMDimension is the imported side of one UTM parameter's ranking: the rows that carry
// that tag, keyed by its value. col is one of utmColumns' three values, never input.
func importedUTMDimension(col string) importedSide {
	return importedAcquisitionSide(col+` AS value`, `1`,
		`SUM(visitors)::bigint AS visitors, SUM(pageviews)::bigint AS pageviews`,
		` AND `+col+` IS NOT NULL AND `+col+` != ''`)
}
