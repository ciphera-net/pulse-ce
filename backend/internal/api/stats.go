package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventname"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
)

// * globalQuerySem limits the total number of concurrent dashboard DB queries across all sites.
// * With a DB pool of 60 connections, capping at 45 leaves headroom for other endpoints and
// * background workers while being generous enough that many sites can run in parallel.
var globalQuerySem = make(chan struct{}, 45)

// * perSiteQueryLimit caps concurrent dashboard queries per site so one busy site cannot
// * starve others. Each dashboard request runs ~15-17 queries in parallel; a limit of 10
// * means at most one full dashboard build per site at a time (with singleflight dedup,
// * this is the expected pattern).
const perSiteQueryLimit = 10

// * maxSiteQuerySemEntries caps the number of per-site semaphores to prevent unbounded memory growth.
// * When the map exceeds this size, it is reset. This is safe because semaphore channels are only
// * used to limit concurrency — a reset just means the next request creates a fresh semaphore.
const maxSiteQuerySemEntries = 1000

// * siteQuerySems holds per-site semaphore channels. Protected by siteQueryMu.
var (
	siteQueryMu   sync.Mutex
	siteQuerySems = map[string]chan struct{}{}
)

// * getSiteQuerySem returns (or creates) a per-site semaphore channel.
func getSiteQuerySem(siteID string) chan struct{} {
	siteQueryMu.Lock()
	defer siteQueryMu.Unlock()

	// * Evict all entries when map grows too large (simple and safe — semaphores are ephemeral)
	if len(siteQuerySems) > maxSiteQuerySemEntries {
		siteQuerySems = map[string]chan struct{}{}
	}

	sem, ok := siteQuerySems[siteID]
	if !ok {
		sem = make(chan struct{}, perSiteQueryLimit)
		siteQuerySems[siteID] = sem
	}
	return sem
}

// * liveQueryQuerySlots is the pod-wide budget for a LIVE-WINDOW (?minutes=N) dashboard
// * build's queries (liveQuerySem below) — PULSE-223.
// *
// * Before this, a live build acquired the same per-site semaphore (getSiteQuerySem,
// * perSiteQueryLimit=10) as an ordinary Today build of the same site. A Today build's
// * raw day-long scan can hold most or all of those 10 slots for seconds at a time
// * (PULSE-208); a live poll landing in that window queued behind it even though its own
// * queries, in isolation, run in milliseconds — a priority inversion between a rare,
// * expensive build and a frequent, cheap one sharing one queue. The warmer
// * (dashboard_warmer.go) already solves this shape for its own background builds with
// * warmerQuerySem; a live build needs the same isolation, but on the REQUEST path,
// * where a person is synchronously waiting.
// *
// * Sized larger than the warmer's 4: a live build is cheap (21 queries over only the
// * requested `minutes` of events — a few thousand rows at most for the default 5-minute
// * window, nothing like a full day's scan) and, unlike the warmer, nobody is idly
// * prefetching — a real poll is blocked on it. 8 lets several sites' live tabs build
// * concurrently without either queuing each other much or reopening the DB-pool
// * pressure globalQuerySem (45 of 60 connections) exists to cap.
const liveQueryQuerySlots = 8

// * liveQuerySem is the pod-wide budget for live-window dashboard queries
// * (liveQueryQuerySlots). A live build takes ONLY this — never the per-site or global
// * request-path slots — exactly mirroring how a background (warmer) build takes only
// * warmerQuerySem. See buildDashboard.
var liveQuerySem = make(chan struct{}, liveQueryQuerySlots)

// * acquireDashboardQuerySlots takes the two-tier concurrency budget every dashboard query in
// * this file shares: a per-site slot first (fairer — blocks only the busy site), then a pool
// * slot (global, warmer or live, whichever the caller passes). Either may be nil — a background
// * or live build passes nil for siteSem, exactly as runQuery's own siteSem/globalSem selection
// * does — in which case that layer is skipped. Returns a release func that undoes exactly what
// * was acquired, or ctx.Err() if the context is done first; it does not log on that path (the
// * caller decides whether a slot-acquisition failure is worth a log line — runQuery's is not,
// * matching its pre-extraction behaviour).
// *
// * PULSE-224 review minor: before this existed, the Today single-pass path's realtime-visitor
// * query ran ungated — the only dashboard query in the build bypassing the semaphores every
// * other one (including its own per-card fallback) goes through. Extracting runQuery's own
// * acquire logic into this function is what let the single-pass block reuse it verbatim instead
// * of hand-copying a second version that could drift from runQuery's.
func acquireDashboardQuerySlots(ctx context.Context, siteSem, globalSem chan struct{}) (func(), error) {
	release := func() {}
	if siteSem != nil {
		select {
		case siteSem <- struct{}{}:
			release = func() { <-siteSem }
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case globalSem <- struct{}{}:
		prevRelease := release
		release = func() { <-globalSem; prevRelease() }
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
	return release, nil
}

// * dashboardSFGroup deduplicates concurrent cache-miss rebuilds for the same dashboard key.
// * When the cache expires, only one request builds the response; others wait and share the result.
var dashboardSFGroup singleflight.Group

// filtersV2Prefix marks the escaped filter wire format. The format is
// versioned because escaping is ambiguous in-band: stored page paths routinely
// contain literal %2C/%7C/%3B/%25 (ingest re-encodes retained query strings via
// url.Values.Encode), so legacy URLs like "page|is|/search?q=a%2Cb" must keep
// matching that literal path and must NOT be unescaped. No legacy string can
// collide with the prefix: it would need a dimension named "v2:...", which
// ValidDimension rejects.
const filtersV2Prefix = "v2:"

// filtersAnyPrefix marks "Match any" (dashboard plan R65; design an internal note
// §3): `any:v2:country|is|DE,referrer|is|google` counts what fits EITHER filter. It goes in front of the version, so a
// parser that does not know it reads a legacy string whose first dimension is "any:v2:country" and refuses it: an old
// reader can never answer "Match all" for a "Match any" page. Valid only before "v2:".
const filtersAnyPrefix = "any:"

// unescapeFilterValue reverses the frontend's v2 filter-value escaping
// (lib/filters.ts escapeFilterValue): values are percent-escaped for the
// format's structural delimiters and "%" itself, nothing else. Decodes exactly
// those four sequences (uppercase only), %25 last so a decoded "%" can never be
// re-consumed.
func unescapeFilterValue(v string) string {
	v = strings.ReplaceAll(v, "%2C", ",")
	v = strings.ReplaceAll(v, "%7C", "|")
	v = strings.ReplaceAll(v, "%3B", ";")
	v = strings.ReplaceAll(v, "%25", "%")
	return v
}

// * ParseFilters parses the "filters" query parameter into a slice of DimensionFilter.
// * Format: "v2:dimension|operator|value,dimension|operator|value,..."
// * Multiple values per filter are separated by ";" (e.g. "browser|is|Chrome;Firefox")
// * v2 values are percent-escaped for "," "|" ";" "%" (see unescapeFilterValue);
// * input without the v2 prefix is legacy and its values are taken verbatim.
// * Returns nil if no filters query param is present.
// * Returns nil and writes a 400 response if the format is invalid.
// ParseFilters parses the `filters` query param. It returns (filters, true) on
// success (including when no filter is present), or (nil, false) after writing a
// 400 for a malformed filter. Callers MUST check ok and return on false — the
// error response is already written, so continuing would double-write the body.
func ParseFilters(c *gin.Context) ([]database.DimensionFilter, bool) {
	raw := strings.TrimSpace(c.DefaultQuery("filters", ""))
	if raw == "" {
		return nil, true
	}

	// 🔴 The anonymous share surface does not filter. See public_surface.go for the
	// measured reproduction; the short version is that an arbitrary filter on an
	// anonymous surface narrows a result set to one person, and a filter matching
	// nothing returns a distinguishable zero, which is an existence oracle.
	//
	// The refusal lives HERE, in the single shared parser, rather than in the ~34
	// handlers that call it. A per-handler guard is a list that has to be kept
	// complete forever by people who do not know it exists; this one covers every
	// caller of ParseFilters that already exists and every one anybody writes next,
	// which is the only version of the check that stays true.
	//
	// isPublicScopedRead, not IsPublicSurface: a filter must also be refused for an
	// authenticated caller granted a public site by the is_public fall-through (a
	// non-member), or the cross-tenant filter-pivot reopens on the authenticated group.
	if isPublicScopedRead(c) {
		rejectFilterOnPublicSurface(c)
		return nil, false
	}

	filters, msg := parseFilterString(raw)
	if msg != "" {
		BadRequest(c, msg)
		return nil, false
	}
	return filters, true
}

// ParsePageFilters is ParseFilters for a reader that honours event conditions: it returns the page's
// dimension filters AND its event conditions (database.PageFilters), with the same refusals (the anonymous
// share surface, a malformed string). A handler that calls it must hand the whole PageFilters to its read;
// one that takes only the dimensions would answer with the conditions left out, which is the fault the
// split between the two parsers exists to prevent (design: an internal note
// 15-11-2026-event-and-outbound-link-filter-design.md, section 5).
func ParsePageFilters(c *gin.Context) (database.PageFilters, bool) {
	raw := strings.TrimSpace(c.DefaultQuery("filters", ""))
	if raw == "" {
		return database.PageFilters{}, true
	}
	// The share surface filters nothing, event conditions included: see ParseFilters.
	if isPublicScopedRead(c) {
		rejectFilterOnPublicSurface(c)
		return database.PageFilters{}, false
	}
	pf, msg := parsePageFilterString(raw)
	if msg != "" {
		BadRequest(c, msg)
		return database.PageFilters{}, false
	}
	return pf, true
}

// errFilterEventNotHere is the 400 a reader still on ParseFilters answers to a request that carries an event
// condition. The refusal lives in the one shared parser, the device that keeps filters off share links: every
// reader that exists and every one written next is closed to event conditions until it opts in through
// ParsePageFilters, so none can answer with a condition left out.
const errFilterEventNotHere = "This view cannot be filtered by an event"

// errFilterAnyNotHere is the 400 a reader still on ParseFilters answers to a "Match any" page: a flat list of filters
// cannot carry the mode, so its builders would join the filters with AND (design 16-11-2026-match-any-filter-design.md
// §4). Every reader that honours Any parses with ParsePageFilters.
const errFilterAnyNotHere = "This view cannot use Match any"

// The parser's refusals of a "Match any" page it cannot build yet (design 16-11-2026-match-any-filter-design.md §5): an
// event condition keeps whole visitor-days and has its own SQL at each build, and the old event_name filter's
// two-build merge (dashboard_engine_event_name.go) answers per kind of row; neither joins the union in this version.
const (
	errMatchAnyNeedsV2     = "Match any needs the v2 filter format"
	errMatchAnyWithEvents  = "Match any cannot be combined with an event filter"
	errMatchAnyWithEvtName = "Match any cannot be combined with an event_name filter"
)

// parseFilterString is the parser behind ParseFilters, without the request: it takes the trimmed value of a
// `filters` query parameter and returns the filters, or the message a 400 carries for a malformed one. An empty
// value, or a "v2:" with nothing after it, returns no filters and no message. A string that carries an event
// condition is refused (errFilterEventNotHere). Saved filters validate through it too, so what the dashboard's
// stats routes accept is exactly what can be saved.
func parseFilterString(raw string) ([]database.DimensionFilter, string) {
	pf, msg := parsePageFilterString(raw)
	if msg != "" {
		return nil, msg
	}
	if pf.HasEvents() {
		return nil, errFilterEventNotHere
	}
	if pf.Any {
		return nil, errFilterAnyNotHere
	}
	return pf.Dimensions, ""
}

// The two event kinds' wire spellings, version 2 only (a legacy string never carries them):
//
//	event|is|signup                                   the visitors who did signup
//	event|is_not|signup;purchase                      the visitors who did neither
//	event_property:signup:plan|is|pro;team            the visitors with a signup whose plan is pro or team
//	event_property:outbound_link:url|contains|github  the visitors who pressed a link holding "github"
//
// An outbound link is not a third spelling: it is the property form on outbound_link's url, so one filter has
// one string and one cache key.
const (
	eventFilterDimension      = "event"
	eventPropertyFilterPrefix = "event_property:"
)

// parsePageFilterString parses a `filters` value into its dimension filters and its event conditions, or
// returns the message a 400 carries. Grammar: comma-separated `dimension|operator|value[;value...]`, values
// percent-escaped in version 2 (unescapeFilterValue), taken verbatim in a legacy string. The event kinds
// (eventFilterDimension, eventPropertyFilterPrefix) are refused as unknown dimensions in a legacy string, as
// before they existed.
func parsePageFilterString(raw string) (database.PageFilters, string) {
	if raw == "" {
		return database.PageFilters{}, ""
	}
	matchAny := strings.HasPrefix(raw, filtersAnyPrefix)
	if matchAny {
		raw = strings.TrimPrefix(raw, filtersAnyPrefix)
		if !strings.HasPrefix(raw, filtersV2Prefix) {
			return database.PageFilters{}, errMatchAnyNeedsV2
		}
	}
	isV2 := strings.HasPrefix(raw, filtersV2Prefix)
	if isV2 {
		raw = strings.TrimPrefix(raw, filtersV2Prefix)
		if raw == "" {
			return database.PageFilters{}, ""
		}
	}

	parts := strings.Split(raw, ",")
	pf := database.PageFilters{Dimensions: make([]database.DimensionFilter, 0, len(parts))}

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		segments := strings.SplitN(part, "|", 3)
		if len(segments) != 3 {
			return database.PageFilters{}, "Invalid filter format: expected dimension|operator|value"
		}

		dimension := strings.TrimSpace(segments[0])
		operator := strings.TrimSpace(segments[1])
		valuesRaw := strings.TrimSpace(segments[2])

		isEvent := isV2 && (dimension == eventFilterDimension || strings.HasPrefix(dimension, eventPropertyFilterPrefix))
		if !isEvent && !database.ValidDimension(dimension) {
			return database.PageFilters{}, "Unknown filter dimension: " + dimension
		}

		if !database.ValidOperator(operator) {
			return database.PageFilters{}, "Invalid filter operator: " + operator + ". Must be one of: is, is_not, contains, not_contains"
		}

		if valuesRaw == "" {
			return database.PageFilters{}, "Filter value cannot be empty"
		}

		values := strings.Split(valuesRaw, ";")
		for i, v := range values {
			v = strings.TrimSpace(v)
			if isV2 {
				v = unescapeFilterValue(v)
			}
			values[i] = v
		}

		if isEvent {
			cond, msg := parseEventCondition(dimension, operator, values)
			if msg != "" {
				return database.PageFilters{}, msg
			}
			pf.Events = append(pf.Events, cond)
			continue
		}

		pf.Dimensions = append(pf.Dimensions, database.DimensionFilter{
			Dimension: dimension,
			Operator:  operator,
			Values:    values,
		})
	}

	if pf.HasEvents() {
		// The old event_name filter is a test on a row; beside an event condition the page would mean two
		// things by "event" (and the old filter's two-build merge, dashboard_engine_event_name.go, stays out
		// of the new path).
		for _, f := range pf.Dimensions {
			if f.Dimension == "event_name" {
				return database.PageFilters{}, "An event filter cannot be combined with an event_name filter"
			}
		}
		if len(pf.Events) > database.MaxEventConditions {
			return database.PageFilters{}, fmt.Sprintf("At most %d event filters can be applied at once", database.MaxEventConditions)
		}
	}

	if matchAny {
		if pf.HasEvents() {
			return database.PageFilters{}, errMatchAnyWithEvents
		}
		for _, f := range pf.Dimensions {
			if f.Dimension == "event_name" {
				return database.PageFilters{}, errMatchAnyWithEvtName
			}
		}
		// With one filter "any" and "all" are the same page: it is written as All, so it reads, hashes and
		// caches exactly as the same filter always has.
		pf.Any = len(pf.Dimensions) > 1
	}

	return pf, ""
}

// parseEventCondition builds one event condition from a parsed `event` or `event_property:<event>:<key>`
// filter. is_not and not_contains negate the whole condition (the visitors who did NOT), never a row.
func parseEventCondition(dimension, operator string, values []string) (database.EventCondition, string) {
	c := database.EventCondition{
		Negate: operator == "is_not" || operator == "not_contains",
		Match:  database.EventMatchIs,
	}
	if operator == "contains" || operator == "not_contains" {
		c.Match = database.EventMatchContains
	}

	if dimension == eventFilterDimension {
		c.Events = make([]string, len(values))
		for i, v := range values {
			name, msg := filterEventName(v)
			if msg != "" {
				return database.EventCondition{}, msg
			}
			c.Events[i] = name
		}
		return c, ""
	}

	// The key is everything after the event's colon: an event name cannot hold a colon, a key can, and the
	// key is escaped with version 2's four sequences like a value.
	event, key, ok := strings.Cut(strings.TrimPrefix(dimension, eventPropertyFilterPrefix), ":")
	if !ok {
		return database.EventCondition{}, "Invalid event property filter: expected event_property:<event>:<key>"
	}
	name, msg := filterEventName(event)
	if msg != "" {
		return database.EventCondition{}, msg
	}
	key = unescapeFilterValue(key)
	if strings.TrimSpace(key) == "" {
		return database.EventCondition{}, "An event property filter needs a property key"
	}
	if len(key) > database.MaxEventPropertyKeyLen {
		return database.EventCondition{}, fmt.Sprintf("Property key too long (max %d characters)", database.MaxEventPropertyKeyLen)
	}
	c.Event, c.Key, c.Values = name, key, values
	return c, ""
}

// filterEventName lowers a filter's event name, as ingest stores every name, and checks it with ingest's own
// rule (internal/eventname), so a filter can only name an event that could have been stored. "pageview" is
// refused: every visitor has one.
func filterEventName(v string) (string, string) {
	name := strings.ToLower(strings.TrimSpace(v))
	if name == "" {
		return "", "An event filter needs an event name"
	}
	if msg := eventname.Valid(name); msg != "" {
		return "", "Invalid event name in filter: " + msg
	}
	if name == "pageview" {
		return "", "pageview cannot be used as an event filter"
	}
	return name, ""
}

// * StatsQueryStore is the minimal DB interface for stats handlers (allows mocks in tests).
type StatsQueryStore interface {
	SiteAccessStore
	DataWindowReader
	ImportScopeLoader
	GetStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*database.Stats, error)
	GetFilteredStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) (*database.Stats, error)
}

// * GetStatsHandler gets aggregated stats for a site
func GetStatsHandler(db StatsQueryStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		site := verifySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		// * Public-scoped reads get fixed allowlisted periods only (F1); members keep
		// * arbitrary start_date/end_date.
		startDate, endDate, _, ok := resolvePublicScopedRange(c, db, site)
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

		// * PULSE-282 Track A4/A13 (chread_stats.go): eligible exactly when this request's own
		// * (site, range, filters) can be answered from the SAME dashboard statement's headline
		// * card ClickHouse already computes — ineligible leaves ctx untagged, so RouteRead below
		// * runs the Postgres leaf exactly as it always has, with no router involvement at all.
		ctx = chStatsSurfaceCtx(ctx, siteID, startDate, endDate, pf, scope, database.SiteLocation(site))
		stats, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) (*database.Stats, error) {
				if len(filters) > 0 {
					return db.GetFilteredStatsForDateRange(ctx, siteID, startDate, endDate, filters)
				}
				return db.GetStatsForDateRange(ctx, siteID, startDate, endDate, site.Timezone)
			},
			chStatsArm(chReadRouter(), site, siteID, startDate, endDate, pf))
		if err != nil {
			slog.Error("failed to get stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get stats")
			return
		}

		c.JSON(http.StatusOK, statsResponse{Stats: stats, Imported: scope.Provenance(startDate, endDate, len(filters) > 0)})
	}
}

// * GetRealtimeHandler gets the number of people on the site right now (the orb, and the rail's
// * Unique visitors in realtime mode). presence is the shared LivePresence: ClickHouse with the
// * realtime view's own visibility, so a session Cerberus convicts leaves the orb when it leaves the
// * view (live_presence.go); nil answers from ClickHouse alone.
func GetRealtimeHandler(db *database.Client, presence RealtimeReader) gin.HandlerFunc {
	if presence == nil {
		presence = NewLivePresence(db, nil)
	}
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		if site := verifySiteAccess(c, db, siteID); site == nil {
			return
		}

		count, err := presence.GetActiveVisitorsCount(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get realtime stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get realtime stats")
			return
		}

		c.JSON(http.StatusOK, gin.H{"visitors": count})
	}
}

// * GetRealtimePagesHandler returns the paths people are on right now, from the same LivePresence as
// * GetRealtimeHandler, so the list and the count describe the same visitors; nil reads ClickHouse alone.
func GetRealtimePagesHandler(db *database.Client, presence RealtimeReader) gin.HandlerFunc {
	if presence == nil {
		presence = NewLivePresence(db, nil)
	}
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		if site := verifySiteOwnership(c, db, siteID); site == nil {
			return
		}

		pages, err := presence.GetActiveVisitorsByPage(c.Request.Context(), siteID, 20)
		if err != nil {
			// * The breakdown is best-effort: an empty list, and the failure logged so it is not silent.
			slog.Warn("failed to get realtime pages", "error", err, "siteID", siteID)
			c.JSON(http.StatusOK, gin.H{"pages": []realtime.PageVisitors{}})
			return
		}

		if pages == nil {
			pages = []realtime.PageVisitors{}
		}

		c.JSON(http.StatusOK, gin.H{"pages": pages})
	}
}

// * GetTopPagesHandler gets top pages for a site
func GetTopPagesHandler(db *database.Client) gin.HandlerFunc {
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

		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		// * Parse date range (default: last 30 days)
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
				return db.GetTopPages(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages }))
		if err != nil {
			slog.Error("failed to get top pages", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get top pages")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "page", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"pages": pages, "imported": imported})
	}
}

// * GetTopReferrersHandler gets top referrers for a site
func GetTopReferrersHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		referrers, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.TopReferrer, error) {
				return db.GetTopReferrers(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.TopReferrer { return d.TopReferrers }))
		if err != nil {
			slog.Error("failed to get top referrers", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get top referrers")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "referrer", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"referrers": referrers, "imported": imported})
	}
}

// * GetCountriesHandler gets country statistics for a site
func GetCountriesHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		countries, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.CountryStat, error) {
				return db.GetCountryStats(ctx, siteID, startDate, endDate, limit, filters, site.HideUnknownLocations)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.CountryStat { return d.Countries }))
		if err != nil {
			slog.Error("failed to get country stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get country stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "country", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"countries": countries, "imported": imported})
	}
}

// * GetCitiesHandler gets city statistics for a site
func GetCitiesHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		cities, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.CityStat, error) {
				return db.GetCityStats(ctx, siteID, startDate, endDate, limit, filters, site.HideUnknownLocations)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.CityStat { return d.Cities }))
		if err != nil {
			slog.Error("failed to get city stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get city stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "city", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"cities": cities, "imported": imported})
	}
}

// * GetRegionsHandler gets region statistics for a site
func GetRegionsHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		regions, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.RegionStat, error) {
				return db.GetRegionStats(ctx, siteID, startDate, endDate, limit, filters, site.HideUnknownLocations)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.RegionStat { return d.Regions }))
		if err != nil {
			slog.Error("failed to get region stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get region stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "region", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"regions": regions, "imported": imported})
	}
}

// * GetBrowsersHandler gets browser statistics for a site
func GetBrowsersHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		browsers, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.BrowserStat, error) {
				return db.GetBrowserStats(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.BrowserStat { return d.Browsers }))
		if err != nil {
			slog.Error("failed to get browser stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get browser stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "browser", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"browsers": browsers, "imported": imported})
	}
}

// * GetOSHandler gets OS statistics for a site
func GetOSHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		oss, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.OSStat, error) {
				return db.GetOSStats(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.OSStat { return d.OS }))
		if err != nil {
			slog.Error("failed to get os stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get OS stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "os", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"os": oss, "imported": imported})
	}
}

// * GetDevicesHandler gets device statistics for a site
func GetDevicesHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		devices, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.DeviceStat, error) {
				return db.GetDeviceStats(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.DeviceStat { return d.Devices }))
		if err != nil {
			slog.Error("failed to get device stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get device stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "device", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"devices": devices, "imported": imported})
	}
}

// * GetDailyStatsHandler gets daily stats for a site
func GetDailyStatsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		site := verifySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		interval, ok := AllowlistQuery(c, "interval", "day", AllowedStatsInterval)
		if !ok {
			return
		}
		// * Public-scoped reads are day-granular (F2: a sub-day bucket on a low-traffic
		// * public site is one visitor's arrival time) and fixed-window (F1).
		interval = clampPublicScopedInterval(c, interval)
		startDate, endDate, resolvedPeriod, ok := resolvePublicScopedRange(c, db, site)
		if !ok {
			return
		}
		if resolvedPeriod == PeriodAll {
			interval = database.IntervalForSpan(interval, startDate, endDate)
		}

		// * The interval and the range are parsed independently, so the combination has
		// * to be checked explicitly — otherwise interval=minute over a year expands to
		// * 527,040 series rows. The query builder enforces this too; this call is here
		// * so the caller gets a 400 explaining the limit rather than a 500.
		if err := database.ValidateIntervalSpan(interval, startDate, endDate); err != nil {
			BadRequest(c, err.Error())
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
		imported := scope.SeriesProvenance(startDate, endDate, interval, len(filters) > 0)

		ctx = chSeriesSurfaceCtx(ctx, db, site, siteID, startDate, endDate, interval, pf, scope)
		stats, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.DailyStat, error) {
				return db.GetTimeSeriesStats(ctx, siteID, startDate, endDate, interval, filters, site.Timezone)
			},
			chSeriesArm(chReadRouter(), site, siteID, startDate, endDate, interval, pf))
		if err != nil {
			slog.Error("failed to get time series stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get stats")
			return
		}

		// * Every caller gets every bucket's metrics, a share link included: the five-visitor
		// * floor that withheld a small day's per-session metrics was removed from every
		// * surface on 21-10-2026 (D8, "all data needs to be accurate").
		c.JSON(http.StatusOK, gin.H{"stats": stats, "interval": interval, "imported": imported})
	}
}

// * DateRange holds the resolved start and end dates for a dashboard query.
type DateRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// * DashboardResponse aggregates all stats
type DashboardResponse struct {
	// * Sanitized site payload — never database.Site. These handlers are dual-routed
	// * onto /api/v1/public, so anything here is readable by anonymous callers (F-10).
	Site      *PublicSiteResponse `json:"site"`
	DateRange DateRange           `json:"date_range"`
	// Interval is the bucket daily_stats is ACTUALLY in. It equals the requested
	// interval except on "All time" past a year, where the server picks week or month
	// (database.IntervalForSpan) — and the chart must label what it was given, not what
	// it asked for. Recomputed per request, never cached (like DateRange).
	Interval         string                  `json:"interval"`
	Stats            *database.Stats         `json:"stats"`
	RealtimeVisitors int                     `json:"realtime_visitors"`
	DailyStats       []*database.DailyStat   `json:"daily_stats"`
	TopPages         []*database.TopPage     `json:"top_pages"`
	EntryPages       []*database.TopPage     `json:"entry_pages"`
	ExitPages        []*database.TopPage     `json:"exit_pages"`
	TopReferrers     []*database.TopReferrer `json:"top_referrers"`
	// Campaigns joined the payload 02-09-2026 for the public share surface's
	// catch-up to the authed anatomy (an internal note
	// §2). Folded in here rather than exposing the standalone /campaigns endpoint
	// publicly, ON PURPOSE: a public read of this payload carries the fixed public
	// row limit, while the standalone handler has none and is member-strict. The
	// authed Campaigns card keeps its own endpoint (it needs filters and deeper
	// limits); this field is the public diet.
	Campaigns         []*database.CampaignStat          `json:"campaigns"`
	Countries         []*database.CountryStat           `json:"countries"`
	Cities            []*database.CityStat              `json:"cities"`
	Regions           []*database.RegionStat            `json:"regions"`
	Browsers          []*database.BrowserStat           `json:"browsers"`
	OS                []*database.OSStat                `json:"os"`
	Devices           []*database.DeviceStat            `json:"devices"`
	ScreenResolutions []*database.ScreenResolutionStat  `json:"screen_resolutions"`
	GoalCounts        []*database.GoalCountStat         `json:"goal_counts,omitempty"`
	ScrollDepth       *database.ScrollDepthDistribution `json:"scroll_depth,omitempty"`
	Channels          []*database.ChannelStat           `json:"channels"`
	Languages         []*database.LanguageStat          `json:"languages"`
	// LanguageGroups is the Audience → Languages card's GROUPED view (PULSE-173, option C):
	// one row per primary language subtag, computed server-side directly over the underlying
	// visits (never derived by combining the Languages rows above — visitors are not additive
	// across locales and rates cannot be averaged without weighting). Additive to the wire: a
	// caller that only reads `languages` sees no change. See database.GetLanguageGroupStats.
	//
	// `null` and `[]` mean different things and a reader must tell them apart: `[]` is "grouped,
	// nothing to show"; `null` is "no grouped view for this response", which a reader answers
	// with the per-locale `languages` list. It is null when the range holds imported language
	// history (grouping reads native events only, and the per-locale list merges the import) and
	// on a dashboard-cache entry written before this field existed.
	LanguageGroups []*database.LanguageGroupStat `json:"language_groups"`
	Timezones      []*database.TimezoneStat      `json:"timezones"`
	// Imported says whether the headline, the chart and the breakdown cards include history
	// imported from another analytics tool, and which days (PULSE-83, design §3.5). It is
	// computed from the same snapshot and clip the leaf reads merged with, so it cannot
	// disagree with the numbers, and it is cached WITH them for the same reason. It speaks for
	// the headline and the chart (not for a chart whose Interval is finer than a day: an
	// imported day cannot be split into hours); each breakdown card answers for itself in
	// ImportedCards, the goals card in ImportedGoals, and the cards that stay native (timezones,
	// scroll depth) have none.
	Imported database.ImportedProvenance `json:"imported"`
	// ImportedCards is each importable card's own provenance, keyed by the card's dimension
	// ("page", "entry_page", "exit_page", "referrer", "channel", "campaign", "country",
	// "region", "city", "browser", "os", "device", "language", "screen_resolution") — byte for
	// byte what that card's endpoint returns as `imported`. No source supplies every dimension
	// (GA4 has no exit pages; Plausible's export and Fathom no language or screen size; Simple
	// Analytics no region or city), so a card says `included` only when the import holds its
	// rows, and "surface_unsupported" when it holds none — while Imported may still say the
	// headline includes imported days. Only cards this response carries; cached with the
	// numbers, like Imported.
	ImportedCards map[string]database.ImportedProvenance `json:"imported_cards"`
	// ImportedGoals is the goals card's provenance (PULSE-120 M12-f): whether GoalCounts include
	// events imported from another tool (database.EventsProvenance: `included` only when the import
	// holds event rows in the range; "filtered" under any filter, the goals query's own filters).
	// Each row says which instruments counted it (GoalCountStat.Instrument). Cached with the rows.
	ImportedGoals database.ImportedProvenance `json:"imported_goals"`
}

// responseFromCached and cachedFromResponse are the ONLY conversions between
// the response and its cache shape, and their existence is a bug fix: the
// handler used to hand-copy the field list in FOUR places, so a field added
// to DashboardResponse and missed there was silently STRIPPED on every cache
// hit — first-hit responses carried it, every hit inside the TTL served it
// empty, and the flapping read as a data bug (campaigns, 02-09-2026). One
// mapping each way, pinned by TestDashboardCacheCarriesEveryResponseField's
// reflection round-trip: add a field to the response and forget it here or in
// DashboardCachedData, and that test names it.
//
// Deliberately NOT carried by the cache: Site (rebuilt per request from the
// live row — a cached name/domain would outlive an edit) and DateRange
// (recomputed from the request).
func responseFromCached(site *database.Site, cached *cache.DashboardCachedData) *DashboardResponse {
	return &DashboardResponse{
		Site:              NewPublicSiteResponse(site),
		Stats:             cached.Stats,
		RealtimeVisitors:  cached.RealtimeVisitors,
		DailyStats:        cached.DailyStats,
		TopPages:          cached.TopPages,
		EntryPages:        cached.EntryPages,
		ExitPages:         cached.ExitPages,
		TopReferrers:      cached.TopReferrers,
		Channels:          cached.Channels,
		Countries:         cached.Countries,
		Cities:            cached.Cities,
		Regions:           cached.Regions,
		Languages:         cached.Languages,
		LanguageGroups:    cached.LanguageGroups,
		Timezones:         cached.Timezones,
		Browsers:          cached.Browsers,
		OS:                cached.OS,
		Devices:           cached.Devices,
		ScreenResolutions: cached.ScreenResolutions,
		GoalCounts:        goalCountsFromCache(cached.GoalCounts, cached.GoalNativeVisitors),
		ScrollDepth:       cached.ScrollDepth,
		Campaigns:         cached.Campaigns,
		Imported:          cached.Imported,
		ImportedCards:     cached.ImportedCards,
		ImportedGoals:     cached.ImportedGoals,
	}
}

// goalCountsFromCache restores what a goal row's JSON does not carry (PULSE-120 M12): its
// Pulse-measured visitors, from the cache's side map. A row cached before M12 carries no instrument —
// it was Pulse-measured, all of it, so it reads as such, with native_count its count, rather than as
// a row whose native part is zero.
func goalCountsFromCache(rows []*database.GoalCountStat, nativeVisitors map[string]int) []*database.GoalCountStat {
	for _, g := range rows {
		if g == nil {
			continue
		}
		if g.Instrument == "" {
			g.Instrument, g.NativeCount, g.NativeVisitors = database.InstrumentMeasured, g.Count, g.Visitors
			continue
		}
		if v, ok := nativeVisitors[g.EventName]; ok {
			g.NativeVisitors = v
		}
	}
	return rows
}

// goalNativeVisitorsForCache is goalCountsFromCache's other half.
func goalNativeVisitorsForCache(rows []*database.GoalCountStat) map[string]int {
	var out map[string]int
	for _, g := range rows {
		if g == nil || g.NativeVisitors == 0 {
			continue
		}
		if out == nil {
			out = map[string]int{}
		}
		out[g.EventName] = g.NativeVisitors
	}
	return out
}

func cachedFromResponse(resp *DashboardResponse) *cache.DashboardCachedData {
	return &cache.DashboardCachedData{
		Stats:              resp.Stats,
		RealtimeVisitors:   resp.RealtimeVisitors,
		DailyStats:         resp.DailyStats,
		TopPages:           resp.TopPages,
		EntryPages:         resp.EntryPages,
		ExitPages:          resp.ExitPages,
		TopReferrers:       resp.TopReferrers,
		Channels:           resp.Channels,
		Countries:          resp.Countries,
		Cities:             resp.Cities,
		Regions:            resp.Regions,
		Languages:          resp.Languages,
		LanguageGroups:     resp.LanguageGroups,
		Timezones:          resp.Timezones,
		Browsers:           resp.Browsers,
		OS:                 resp.OS,
		Devices:            resp.Devices,
		ScreenResolutions:  resp.ScreenResolutions,
		GoalCounts:         resp.GoalCounts,
		GoalNativeVisitors: goalNativeVisitorsForCache(resp.GoalCounts),
		ScrollDepth:        resp.ScrollDepth,
		Campaigns:          resp.Campaigns,
		Imported:           resp.Imported,
		ImportedCards:      resp.ImportedCards,
		ImportedGoals:      resp.ImportedGoals,
	}
}

// * GetDashboardHandler gets all dashboard stats in a single request
// * Uses Redis caching to avoid N+1 query patterns and reduce database load
// * dashboardCacheKeyParts derives the three cache-key components for a dashboard fan-out.
// * Extracted from GetDashboardHandler so the collision rules below can be pinned by a test
// * instead of living only in a comment.
// *
// * Two rules, each of which has a way to go wrong silently:
// *
// *  1. The period is embedded in the interval component, so a sub-day period (1h) cannot
// *     collide with a full-day period (today) that formats to the same date range.
// *
// *  2. 🔴 A LIVE window is keyed at cache.LiveWindowCacheTTL resolution (5s today), not at
// *     MINUTE resolution. The ordinary components are YYYY-MM-DD, so without SOME finer
// *     quantization every rolling window on a given day would format to one key — and
// *     because the key would then stop changing, the newest minute would never move. The
// *     failure is silent and looks exactly like "realtime isn't updating".
// *
// *     🔴 PULSE-223: this used to truncate to the MINUTE, independent of
// *     cache.SetDashboard's separate 5s TTL for a live entry (dashboard_cache.go). The two
// *     were free to disagree because they were two different constants in two packages —
// *     and they did: the key stayed stable for up to 60s while the cached value expired
// *     every 5s, so on the dashboard's ~3-5s poll cadence nearly every poll paid a full
// *     21-query rebuild for a key that, from Redis's point of view, had not changed at all.
// *     Truncating to cache.LiveWindowCacheTTL itself — not a second local constant copying
// *     its value — makes the key change exactly as often as the entry expires, by
// *     construction: there is only one number to keep in sync with itself. This does not
// *     change the freshness a live view promises (still ≤ cache.LiveWindowCacheTTL stale);
// *     it only stops rebuilding the SAME bucket's answer over and over inside one TTL
// *     window.
// *
// *     The ":liveN" suffix is DEFENSIVE REDUNDANCY, not a second guard: start = end - N at
// *     cache.LiveWindowCacheTTL resolution, so two windows of different length almost
// *     always differ in their start component anyway. It is kept because it makes a key
// *     self-describing when reading Redis, and a mutation test confirmed it carries no
// *     correctness weight on its own.
func dashboardCacheKeyParts(startDate, endDate time.Time, interval, resolvedPeriod string, isLive bool, liveMinutes int) (string, string, string) {
	if isLive {
		// * Truncate (floor) to cache.LiveWindowCacheTTL so the key's resolution and the
		// * cached entry's expiry are the SAME number — see rule 2 above.
		return startDate.UTC().Truncate(cache.LiveWindowCacheTTL).Format("2006-01-02T15:04:05"),
			endDate.UTC().Truncate(cache.LiveWindowCacheTTL).Format("2006-01-02T15:04:05"),
			interval + ":live" + strconv.Itoa(liveMinutes)
	}
	cacheInterval := interval
	if resolvedPeriod != "" {
		cacheInterval = interval + ":" + resolvedPeriod
	}
	return startDate.Format("2006-01-02"), endDate.Format("2006-01-02"), cacheInterval
}

// * rangeIsTodayAt reports whether [start, end] is exactly the window ResolvePeriod("today")
// * gives the site at `at`. GetDashboardHandler uses it to give an explicit single-day range
// * for the site's CURRENT day the period a period=today request carries, so both share one
// * cache key, one singleflight key and the warmer registry. Measured 18-10-2026: one
// * dashboard sent start_date=end_date=<its local today> on every load and took ~0.48 s each
// * time, while the same view as period=today was answered warm in ~0.02 s. The comparison is
// * on instants (Equal), never on strings: parseDateRange's explicit branch and ResolvePeriod
// * both end a day with endOfLocalDay, so equality holds exactly when the date is the site's
// * today, DST days included.
func rangeIsTodayAt(start, end time.Time, timezone string, at time.Time) bool {
	ts, te, err := resolvePeriodAt("today", timezone, at)
	return err == nil && start.Equal(ts) && end.Equal(te)
}

// * canonicalDashboardPeriod is the period GetDashboardHandler keys a dashboard read under: the
// * resolved period, except that an explicit range (no period) equal to the site's current day
// * becomes "today" (rangeIsTodayAt). A pure function, so the mapping itself is table-tested
// * and not only the range comparison it relies on.
func canonicalDashboardPeriod(period string, start, end time.Time, timezone string, now time.Time) string {
	if period == "" && rangeIsTodayAt(start, end, timezone, now) {
		return "today"
	}
	return period
}

// * dashboardRangeIsClosed reports whether endDate falls strictly BEFORE the start of the
// * site's current day — "today" resolved in the SITE's own timezone, exactly the way
// * ResolvePeriod (period.go) and parseDateRange (utils_extra.go) resolve it for the request:
// * time.LoadLocation(timezone), falling back to time.UTC on an empty or invalid zone (the
// * same fallback database.SiteLocation applies). The server derives this from the range it
// * already computed for the request — never from anything the client could influence
// * directly — so a request cannot name itself "closed" to buy a longer TTL it should not get.
// *
// * A range ending exactly AT today's start (the boundary itself, 00:00:00 site-local) is NOT
// * closed: `.Before` is strict, so a range whose last microsecond is yesterday 23:59:59.999999
// * (period=yesterday's actual endDate — see ResolvePeriod) is closed, while today's own range
// * (which ends tomorrow minus a microsecond) is open, matching the "still touches today"
// * rule in DashboardRangeOpen's comment.
func dashboardRangeIsClosed(now, endDate time.Time, timezone string) bool {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	nowLocal := now.In(loc)
	todayStart := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)
	return endDate.In(loc).Before(todayStart)
}

// * dashboardTTLClass resolves the cache.DashboardTTLClass a dashboard write should use
// * (PULSE-232). A live window always wins — it ends at `now`, so it is never closed, and
// * checking isLive first means dashboardRangeIsClosed never has to special-case it. Otherwise
// * a range ending before the site's current day is closed; everything else (including a
// * range that starts in the past but reaches into today) stays open, unchanged from before
// * PULSE-232.
func dashboardTTLClass(isLive bool, now, endDate time.Time, timezone string) cache.DashboardTTLClass {
	if isLive {
		return cache.DashboardRangeLive
	}
	if dashboardRangeIsClosed(now, endDate, timezone) {
		return cache.DashboardRangeClosed
	}
	return cache.DashboardRangeOpen
}

// * todayDashboardInterval decides which Today VARIANT a live viewer's eventual switch
// * to Today will request, so the registry touch in GetDashboardHandler can register the
// * exact key the warmer must build (PULSE-225) — there is no live request to read an
// * `interval=` off: a live request's own interval is forced to "minute" for ITS OWN
// * rolling window (dashboardCacheKeyParts' isLive branch), which is not the Today
// * interval a switch will ask for.
// *
// * Mirrors pulse-frontend's isYoungSingleDay exactly (origin/main b825f86b,
// * app/sites/[id]/page.tsx): a day under 3 hours old in the SITE's own timezone cannot
// * draw an hourly line worth reading, so the dashboard asks for minute buckets instead;
// * past 3 hours it asks for hour buckets. The frontend computes this from the site's
// * local wall-clock "now" at request time; this is that same computation run
// * server-side, against the SAME boundary, because the server has no live-viewer
// * request to read it off.
// *
// * MUST be re-derived at touch time, never cached across a tick. The only time this can
// * disagree with what a genuine Today request sends a few seconds earlier or later is
// * the narrow window either side of the 3-hour mark itself, and the registry's own
// * 10-minute self-trim (ListTodayDashboards) heals a stale entry within one warmer tick
// * of a real Today reader re-touching it under the now-correct interval.
func todayDashboardInterval(timezone string, now time.Time) string {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	local := now.In(loc)
	if local.Hour()*60+local.Minute() < 3*60 {
		return "minute"
	}
	return "hour"
}

// * dashboardSFKey is the singleflight key GetDashboardHandler's own unfiltered build uses,
// * and (same shape, same helper, so the two can never drift apart textually) the Redis lock
// * NAME the background warmer (dashboard_warmer.go) takes before it builds. 🔴 PULSE-223
// * (02-10-2026 incident): until this fix the warmer ALSO ran its build through THIS SAME
// * key in the handler's own singleflight.Group, on purpose, so a user request landing
// * mid-warm would join that flight instead of building a second time — a win when the
// * warmer's build is healthy, and a defect the moment it fails: singleflight hands every
// * joiner the exact (nil, err) the FIRST caller got, so a real request inherited the
// * warmer's WithReplicaOnly refusal and its 40s budget (measured: three ~40s waits ending in
// * a 500 that was never the request's own). The warmer now builds directly — see warmOne —
// * so this key is purely a NAMING convention shared between the lock and the cache entry
// * it protects; the handler's dashboardSFGroup.Do calls below are the only singleflight use
// * of it. The filtered branch keeps its own inline key (it carries a filter hash the warmer
// * never touches).
func dashboardSFKey(siteID, startDate, endDate, cacheInterval string, limit int) string {
	return fmt.Sprintf("dashboard:%s:%s:%s:%s:l:%d", siteID, startDate, endDate, cacheInterval, limit)
}

// * dashboardBuildInput is the resolved request state buildDashboard needs — the
// * captured variables PULSE-201's extraction turned into parameters. GetDashboardHandler
// * builds one from the request it just parsed; the warmer builds one from a site it
// * loaded itself and the Today window it resolved for that site.
type dashboardBuildInput struct {
	site      *database.Site
	siteID    string
	startDate time.Time
	endDate   time.Time
	interval  string
	limit     int
	filters   []database.DimensionFilter
	// * events are the request's event conditions (database.PageFilters.Events; nil for none). Only
	// * the ClickHouse engines can answer them: buildDashboardOnce refuses a page with one before the
	// * per-card Postgres fan-out (errEventFilterOnPostgres), and treats it as filtered everywhere else
	// * (no Today single pass, no per-day state, no imported-history merge).
	events []database.EventCondition
	// * matchAny is the request's "Match any" (database.PageFilters.Any): the build's filters join with OR. It
	// * rides beside filters and events because the build rebuilds the page from them below.
	matchAny bool
	// * period is the request's own resolved period (resolvePublicScopedRange's return value,
	// * or "today" from the warmer, which always resolves Today) — PULSE-224's single-pass
	// * eligibility gate needs it, because the single pass's day-series derivation (spec §3.4
	// * row 3b) assumes the REQUEST was for Today, not an arbitrary one-day range. Since
	// * 19-10-2026 GetDashboardHandler also gives "today" to an explicit range whose window IS
	// * the site's current day (canonicalDashboardPeriod): the same instants, so the assumption
	// * holds by construction. On a deployment that still writes Postgres events this makes the
	// * single pass reachable for those reads too; production retired it with the ingest cut.
	period string
	// * background marks a build nobody is waiting for (the dashboard warmer). It takes only
	// * the warmer's own pod-wide query slots, never the per-site and global slots a person's
	// * request queues on (see buildDashboard).
	background bool
	// * live marks a ?minutes=N rolling-window build (PULSE-223). Like background, it takes
	// * only its own pod-wide pool (liveQuerySem) — never the per-site semaphore a Today (or
	// * any other period) build of the SAME site holds for up to its own ~13s build, and
	// * never the shared global semaphore either. Mutually exclusive with background in
	// * practice (the warmer never builds a live key — dashboard_warmer.go always resolves
	// * Today), but each is checked independently in buildDashboard so neither can mask the
	// * other if that ever changes.
	live bool
}

// * buildDashboard runs the dashboard build, owning the fallback decision when the replica
// * fails partway through (review follow-up, PULSE-223 major finding 3). The actual 21-query
// * fan-out is buildDashboardOnce, below; this wrapper is what decides whether — and how — to
// * retry it.
// *
// * The warmer's build (in.background) is untouched: it runs database.WithReplicaOnly, which
// * never falls back at any level (dashboard_warmer.go's own comment explains why — it must add
// * zero load to the primary), so there is nothing for this wrapper to decide there.
// *
// * A USER build (background == false) marks its context with database.WithBuildLevelFallback
// * before running buildDashboardOnce once. That mark does two things to every plain read the
// * build issues: a replica failure is recorded on the signal instead of being retried BY THE
// * QUERY ITSELF (the dbHandle-level per-query retry every OTHER replica-marked read still
// * gets — this is what "outside buildDashboard" in the finding means), and the FIRST such
// * failure cancels the rest of this attempt's in-flight queries immediately. If nothing
// * replica-related failed, the attempt's own result is returned as-is. If something did, the
// * WHOLE build — not just the query that happened to fail — is re-run exactly once, forced
// * entirely onto the primary (database.WithoutReadReplica), so the final response is always
// * answered by ONE server, never a splice of two. The pod-wide fallback budget
// * (TryAcquireReplicaFallbackBudget) is taken ONCE for that retry, not once per query that
// * failed on the replica — a full outage can fail many of the 21 at once, and this must still
// * cost the budget exactly 1.
func buildDashboard(ctx context.Context, db *database.Client, dashboardCache *cache.DashboardCache, in dashboardBuildInput) (*DashboardResponse, time.Time, error) {
	if in.background {
		return buildDashboardOnce(ctx, db, dashboardCache, in)
	}

	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	buildCtx, sig := database.WithBuildLevelFallback(attemptCtx, cancelAttempt)

	resp, snapshotAt, err := buildDashboardOnce(buildCtx, db, dashboardCache, in)
	if !sig.ReplicaFailed() {
		return resp, snapshotAt, err
	}

	if !db.TryAcquireReplicaFallbackBudget() {
		db.RecordReplicaFallbackRefused(sig.Reason())
		return nil, snapshotAt, err
	}
	defer db.ReleaseReplicaFallbackBudget()
	db.RecordReplicaFallback(sig.Reason(), err)
	slog.Warn("dashboard build: a replica failure mid-build is being retried once, entirely on the primary",
		"siteID", in.siteID, "reason", sig.Reason())
	return buildDashboardOnce(database.WithoutReadReplica(ctx), db, dashboardCache, in)
}

// * dashboardPerCardRead / dashboardWarmerPerCardRead name the dashboard's per-card Postgres
// * fan-out on pulse_analytics_read_ineligible_total (PUL-16 Phase 2): a request whose shape the
// * ClickHouse engine cannot answer yet, for a person or for the warmer.
const (
	dashboardPerCardRead       = "dashboard_per_card"
	dashboardWarmerPerCardRead = "dashboard_warmer_per_card"
)

// * buildDashboardOnce runs the dashboard's 21-query fan-out and returns the response, plus the
// * wall-clock instant it took its snapshot at (captured BEFORE the first query — see
// * cache.DashboardCachedData.SnapshotAt, PULSE-223 review major finding 1) — the caller
// * (buildDashboard above, or GetDashboardHandler/the warmer on the cache-write side) decides
// * what to do with either.
// *
// * Extracted from GetDashboardHandler's buildDashboardFromDB closure as a PURE MOVE
// * (PULSE-201): same queries, same order, same wg.Add(21), same semaphores
// * (getSiteQuerySem, globalQuerySem) on the request path, same error handling; only a
// * background (warmer) build swaps the semaphores for warmerQuerySem. It is called from both of
// * the handler's cache-miss paths (filtered and unfiltered), each under its OWN
// * dashboardSFGroup.Do call, and from the dashboard warmer (dashboard_warmer.go), which calls
// * it DIRECTLY — not through dashboardSFGroup — since PULSE-223 (02-10-2026): the two calls
// * used to share one singleflight key, so a user request landing mid-warm joined the
// * warmer's flight and inherited its failures (WithReplicaOnly's no-fallback refusal, its 40s
// * budget) instead of running its own build. See dashboardSFKey's comment for the incident.
func buildDashboardOnce(ctx context.Context, db *database.Client, dashboardCache *cache.DashboardCache, in dashboardBuildInput) (outResp *DashboardResponse, outSnapshotAt time.Time, outErr error) {
	snapshotAt := database.ReadSnapshotAt(ctx)
	site, siteID, startDate, endDate, interval, limit, filters :=
		in.site, in.siteID, in.startDate, in.endDate, in.interval, in.limit, in.filters

	// * pageviewFilters strips event_name so pageview-only queries are not silently
	// * zeroed out when the user has an event_name filter active. Goal queries use
	// * the original filters so event_name is still applied there.
	pageviewFilters := database.StripEventNameFilter(filters)
	// * pf is the page's filters with their event conditions, for every ClickHouse decision below. A
	// * condition counts as a filter everywhere a filter is asked about, and it filters the pageview
	// * cards too (it keeps whole visitor-days), which event_name never did.
	pf := database.PageFilters{Dimensions: filters, Events: in.events, Any: in.matchAny}
	pageviewFiltered := len(pageviewFilters) > 0 || pf.HasEvents()

	// * One imported-history snapshot for the whole fan-out (free without an import):
	// * every leaf read below merges against it, and the provenance is computed from
	// * it, so the `imported` field describes exactly the numbers it ships with.
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return nil, snapshotAt, fmt.Errorf("load imported history: %w", err)
	}
	ctx = database.WithImportScope(ctx, scope)
	// * Every breakdown card's own provenance. Campaigns read the unstripped filters, so an
	// * event_name-only filter leaves the other cards merged and the campaigns card not.
	cardFilters := cardsFiltered(pageviewFiltered,
		"page", "entry_page", "exit_page", "referrer", "channel", "country", "region", "city",
		"browser", "os", "device", "language", "screen_resolution")
	cardFilters["campaign"] = !pf.Empty()
	cards, err := importedCards(ctx, db, scope, startDate, endDate, cardFilters)
	if err != nil {
		return nil, snapshotAt, fmt.Errorf("load imported history: %w", err)
	}
	// * The goals card reads the unstripped filters, like campaigns (PULSE-120 M12-f).
	goals, err := db.EventsProvenance(ctx, scope, startDate, endDate, !pf.Empty())
	if err != nil {
		return nil, snapshotAt, fmt.Errorf("load imported history: %w", err)
	}
	response := &DashboardResponse{
		Site:          NewPublicSiteResponse(site),
		Imported:      scope.Provenance(startDate, endDate, pageviewFiltered),
		ImportedCards: cards,
		ImportedGoals: goals,
	}

	// * Which pod-wide query pool this WHOLE build uses — moved up here (it used to live just
	// * above runQuery's own definition) so the single-pass block below can gate ITS OWN queries
	// * (the realtime count, and the two slots GetTodayDashboard itself takes) through the exact
	// * same semaphores runQuery uses for the per-card fan-out, rather than through a second,
	// * independent selection that could drift from this one. See runQuery's own comment,
	// * unchanged, for why each case takes neither the per-site nor the global slot.
	siteSem, globalSem := getSiteQuerySem(siteID), globalQuerySem
	switch {
	case in.background:
		siteSem, globalSem = nil, warmerQuerySem
	case in.live:
		siteSem, globalSem = nil, liveQuerySem
	}

	// ─── PULSE-224: the Today single-pass build ──────────────────────────────────────────────
	//
	// Spec: an internal note §1. tspMode == "off"
	// (or any shape condition below failing) leaves everything from here on byte-for-byte what
	// it was before this change — the per-card fan-out, unchanged, is always what runs when
	// tspEligible is false.
	tspMode := database.TodaySinglePassMode()
	// * After the ingest cut the single pass is never run: it reads Postgres `events` (cut gate 8;
	// * cmd/server also refuses to boot the cut with TODAY_SINGLE_PASS on).
	tspEligible := tspMode != "off" && !database.PostgresEventsRetired() &&
		pf.Empty() &&
		in.period == "today" &&
		(interval == "hour" || interval == "day") &&
		scope.Span(startDate, endDate) == nil
	var tspIn database.TodaySinglePassInput
	if tspEligible {
		tz := "UTC"
		if database.SafeTimezoneLiteral(site.Timezone) {
			tz = site.Timezone
		}
		loc, locErr := time.LoadLocation(tz)
		if locErr != nil {
			loc, tz = time.UTC, "UTC"
		}
		seriesEnd := endDate
		if now := time.Now(); now.Before(seriesEnd) {
			seriesEnd = now
		}
		tspIn = database.TodaySinglePassInput{
			SiteID: siteID, StartDate: startDate, EndDate: endDate, Timezone: tz, Loc: loc,
			DataFloor: siteDataFloor(site, loc, time.Now()),
			SeriesEnd: seriesEnd, Interval: interval, Limit: limit,
			CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: site.HideUnknownLocations,
			// * Background/SiteSem/PoolSem (PULSE-224 review major 1): a background (warmer)
			// * build takes the SEPARATE pod-wide background single-pass pool plus warmerQuerySem
			// * alone; a user build takes the user pool plus the SAME per-site+global slots
			// * runQuery uses below — never the pool a person's request is waiting on.
			Background: in.background, SiteSem: siteSem, PoolSem: globalSem,
		}
	}

	if tspEligible && tspMode == "on" {
		// * Realtime keeps running exactly as today — its own query, concurrently — because a
		// * mode-on build still answers it the same way a per-card build would (spec §1.2).
		// * PULSE-224 review minor: this used to run ungated, bypassing the two-tier semaphore
		// * every other dashboard query (including every per-card fallback query below) goes
		// * through — routed here through the exact same siteSem/globalSem runQuery uses.
		var realtimeCount int
		var realtimeErr error
		var rtWg sync.WaitGroup
		rtWg.Add(1)
		go func() {
			defer rtWg.Done()
			release, err := acquireDashboardQuerySlots(ctx, siteSem, globalSem)
			if err != nil {
				realtimeErr = err
				return
			}
			defer release()
			realtimeCount, realtimeErr = realtimeVisitorsCount(ctx, db, siteID)
		}()

		dash, spErr := db.GetTodayDashboard(ctx, tspIn)
		rtWg.Wait()

		switch {
		case spErr == nil && realtimeErr == nil:
			fillFromTodayDashboard(response, dash)
			response.RealtimeVisitors = realtimeCount
			dashboardCache.SetRealtimeVisitors(ctx, siteID, realtimeCount)
			metrics.DashboardTodaySinglePassTotal.WithLabelValues("ok").Inc()
			return response, snapshotAt, nil
		case realtimeErr != nil:
			// * The realtime query failing is one of today's 21 failing — hasError's own
			// * contract (never a partial dashboard), preserved here even though this path
			// * never reaches wg/hasError itself.
			slog.Error("dashboard query failed", "error", realtimeErr, "siteID", siteID)
			return nil, snapshotAt, fmt.Errorf("one or more dashboard queries failed")
		case errors.Is(spErr, database.ErrTodaySinglePassIneligible):
			metrics.DashboardTodaySinglePassTotal.WithLabelValues("ineligible").Inc()
			// * Fall through to the per-card fan-out below.
		case ctx.Err() != nil || errors.Is(spErr, database.ErrReplicaUnavailable):
			return nil, snapshotAt, spErr
		default:
			outcome := "fallback_error"
			if errors.Is(spErr, context.DeadlineExceeded) {
				outcome = "fallback_timeout"
			}
			metrics.DashboardTodaySinglePassTotal.WithLabelValues(outcome).Inc()
			slog.Warn("today single pass failed; per-card fallback", "siteID", siteID, "error", spErr)
			// * Fall through to the per-card fan-out below.
		}
	}

	// ─── PULSE-260: the ClickHouse day-state read path ───────────────────────────────────────
	//
	// Design: an internal note §4.1/§4.9 Phase 3/4.
	// Tried BEFORE the raw ClickHouse engine below: it answers the multi-day (or Yesterday)
	// ranges the raw engine's own DASHBOARD_CH_MAX_RANGE (25h default) refuses outright, by
	// merging per-day state instead of re-sessionising every row in range. No filters (§4.7,
	// design ruling Q5, a later phase) and no imported history, the same preconditions the raw
	// engine's own eligibility states. DASHBOARD_CH_DAYSTATE defaults to "off", which makes
	// daystateShapeEligible false unconditionally and leaves every byte of this block dead.
	//
	// PUL-17: it is also the ONLY ClickHouse answer for "All time" on a site holding more than a
	// year, whose interval GetDashboardHandler raised to week or month (IntervalForSpan): the raw
	// engine has no week or month card (chDashboardEligible refuses both), so before this the whole
	// dashboard took the 21-query per-card Postgres path. The cards come from the same day-grain
	// shared build any other range uses and the chart from the long-range series that build merges
	// under the same pin; a day per-day state cannot serve keeps the counted per-card path below.
	dsEngineCfg := daystateEngineConfig()
	chEngineCfg := dashboardEngineConfig()

	// ─── PUL-17: imported history on ClickHouse (chread_imported.go) ─────────────────────────
	//
	// One decision for both ClickHouse engines below, from the scope the provenance above was
	// computed from: nothing merges (eligible as for a site that never imported), a ready copy
	// merges (imp.merge, on both engines' inputs and in the shared build's key), or the request
	// keeps the counted per-card path. Asked only when a ClickHouse engine could take the build,
	// so a deployment on Postgres counts nothing.
	imp := importDecision{ok: scope.Span(startDate, endDate) == nil}
	if daystateMode(dsEngineCfg) != "off" || (chEngineCfg.Mode != "" && chEngineCfg.Mode != "postgres") {
		imp = decideImportedRead(ctx, importGate{surface: "dashboard", canMerge: true, noMergeShape: in.live || interval == "minute"},
			scope, startDate, endDate, pf)
	}
	ctx = imp.attach(ctx)

	var dsIn database.TodaySinglePassInput
	dsShapeEligible := pf.Empty() && daystateShapeEligible(dsEngineCfg, pf,
		imp.ok, interval, startDate, endDate, database.SiteLocation(site))
	if dsShapeEligible {
		dsIn = buildTodaySinglePassInputForCH(site, siteID, startDate, endDate, interval, limit, site.HideUnknownLocations)
		dsIn.Imported = imp.merge
		// * The builder's view signal is recorded by DaystateViewMiddleware for every dashboard
		// * read of the site, not here (PULSE-350): this branch runs only for uncached,
		// * day-state-shaped ranges.
	}

	// * sharedFlightTriedRaw: the day-state branch's shared build (below) already ran the raw build
	// * itself after per-day state could not answer, so the raw engine block must not run the same
	// * build a second time on the way to Postgres.
	sharedFlightTriedRaw := false
	// * perCardReason: why this build reaches the per-card Postgres path, the label it is counted
	// * under (pulse_dashboard_engine_fallback_total): ineligible_shape unless a ClickHouse attempt
	// * below says otherwise. After the ingest cut it names the refusal (refused_<reason>).
	perCardReason := "ineligible_shape"
	// * perCardCause: the error that sent the build there, when a ClickHouse attempt below has one. After
	// * the cut a cause carrying database.ErrRangePreparing (per-day state the day-state builder has
	// * still to build: daystateUnservedError) makes the refusal "try again in a moment", not a 422.
	var perCardCause error
	// * daystateErr: the day-state direct path's own failure, returned when the raw engine cannot
	// * take the request either (PUL-16: never the Postgres per-card path for a failed build).
	var daystateErr error
	if dsShapeEligible && daystateMode(dsEngineCfg) == "on" && dashboardDaystateSharesBuild(dashboardEngineConfig(), siteID) &&
		dashboardDaystateShareRangeOK(ctx, db, siteID, startDate, endDate) {
		// * PULSE-338: join the per-pod shared build the card readers of this range use
		// * (sharedBuildOrDirect, sharedBuildDaystateFirst, the same key: site, range, no filters,
		// * not live), instead of a second, separate merge of the same days. Measured 06-10-2026 on
		// * the largest site's "yesterday": three full merges of one day ran at once (this route's
		// * own plus the cards' shared build on each of two pods), ~7 s each on ~3 ClickHouse cores;
		// * a cached reload was 0.007-0.10 s. Per-day state first, then the raw build inside the
		// * same flight, exactly as for the cards, so a joined reader never gets a different answer
		// * from the one that led.
		chCfg := dashboardEngineConfig()
		if err := dashboardCHAvailable(chCfg.Client); err != nil {
			return nil, snapshotAt, err
		}
		chCtx := ctx
		if in.background {
			chCtx = withBackgroundBuild(ctx)
		}
		sbResp, sbSnapshotAt, fromState, sbErr := buildDashboardViaClickHouse(chCtx, chCfg, db, dashboardCache, siteID, dsIn,
			snapshotAt, chCfg.CHTimeout, chCfg.WatermarkBudget, siteSem, globalSem, nil, pf, false, response, sharedBuildDaystateFirst)
		if sbErr == nil {
			if fromState {
				metrics.DaystateReadTotal.WithLabelValues("served_state").Inc()
			} else {
				metrics.DaystateReadTotal.WithLabelValues("served_raw_shared").Inc()
			}
			return sbResp, sbSnapshotAt, nil
		}
		if ctx.Err() != nil {
			return nil, snapshotAt, sbErr
		}
		if in.background && errors.Is(sbErr, errBackgroundYielded) {
			metrics.DaystateReadTotal.WithLabelValues("fallback_busy").Inc()
			metrics.DashboardEngineFallbackTotal.WithLabelValues("busy").Inc()
			return nil, snapshotAt, sbErr
		}
		if !errors.Is(sbErr, errSharedBuildOverRange) {
			// * PUL-16: a failed ClickHouse build is a failed request, never a Postgres one.
			return nil, snapshotAt, dashboardCHFailed(siteID, "day-state shared build", sbErr, "error")
		}
		// * A range over DASHBOARD_CH_MAX_RANGE that per-day state could not answer: ClickHouse
		// * has no answer for this shape yet, so the per-card Postgres path below remains its only
		// * implementation (Phase 2 of the design gives it one). Not a failure. After the ingest cut
		// * the per-card path refuses it instead (refusePerCardAfterCut), counted there.
		metrics.DaystateReadTotal.WithLabelValues("fallback_ineligible").Inc()
		perCardReason = "daystate_ineligible"
		perCardCause = sbErr
		if !database.PostgresEventsRetired() {
			metrics.DashboardEngineFallbackTotal.WithLabelValues("daystate_ineligible").Inc()
		}
		sharedFlightTriedRaw = true
	} else if dsShapeEligible && daystateMode(dsEngineCfg) == "on" {
		// * PUL-17: a failed generation lookup fails the ClickHouse build it would have merged into
		// * (importDecision.err); the shared-build paths read it off ctx in sharedBuildOrDirect.
		if imp.err != nil {
			return nil, snapshotAt, dashboardCHFailed(siteID, "imported history", imp.err, "error")
		}
		if err := dashboardCHAvailable(dsEngineCfg.Client); err != nil {
			return nil, snapshotAt, err
		}
		dsResp, dsResult, dsErr := buildDashboardViaDaystate(ctx, dsEngineCfg.Client, db, dashboardCache, siteID, dsIn,
			daystateOpenDayMode(dsEngineCfg), siteSem, globalSem, response)
		if dsErr == nil {
			if len(dsResult.BuiltOnDemand) == 0 {
				metrics.DaystateReadTotal.WithLabelValues("served_state").Inc()
			} else {
				metrics.DaystateReadTotal.WithLabelValues("served_with_build").Inc()
			}
			return dsResp, dsResult.SnapshotAt, nil
		}
		if ctx.Err() != nil {
			return nil, snapshotAt, dsErr
		}
		metrics.DaystateReadTotal.WithLabelValues(daystateOutcomeReason(dsErr)).Inc()
		slog.Warn("day-state read path failed; trying the raw ClickHouse engine", "siteID", siteID, "error", dsErr)
		// * Fall through to the raw ClickHouse engine below. If that engine cannot take this
		// * range either, the day-state error is the answer (PUL-16), unless day-state itself
		// * said the shape is ineligible.
		daystateErr = dsErr
		if errors.Is(dsErr, chdash.ErrDaystateIneligible) {
			// * When the raw engine cannot take the range either (over DASHBOARD_CH_MAX_RANGE, or a
			// * week/month chart), the per-card path below is reached because per-day state could
			// * not answer it: counted and refused as daystate_ineligible, the shared branch's
			// * reason, saying when the builder has still to build its days.
			perCardReason = "daystate_ineligible"
			perCardCause = daystateUnservedError(dsErr, dsIn)
		}
	}

	// ─── PULSE-236: the ClickHouse dashboard engine ──────────────────────────────────────────
	//
	// Plan: an internal note "Dashboard engine".
	// chDashboardEligible (dashboard_engine.go) admits ANY range, hour OR day (not only
	// period=today) and ANY filter set — compileDashboardFilter is wired, so a filtered request
	// is eligible exactly like an unfiltered one; the one requirement it shares with tspEligible
	// above is "no imported history in range", because the ClickHouse side has no visibility
	// into imported-history tables at all. chDashboardRangeEligible
	// (dashboard_engine_range.go, gate fixer) narrows that further, independently: the range
	// must fit DASHBOARD_CH_MAX_RANGE (default 25h — a site-local day, including a DST
	// fall-back day, and the rolling 24h period fit; 7d/30d do not). (Its former raw-only half,
	// DASHBOARD_CH_RAW_ONLY, went with the dashboard rollups: every Postgres per-card answer is
	// computed from raw rows now.)
	// DASHBOARD_ENGINE defaults to "postgres" (chEngineCfg.Mode == "" or "postgres"), which makes
	// chDashboardEligible false unconditionally (short-circuiting before chDashboardRangeEligible
	// ever runs a query) and leaves every byte of this block dead — identical to how
	// TODAY_SINGLE_PASS off leaves the block above dead.
	// * PUL-17 (ruling Q5, Stage 1): a FILTERED range over DASHBOARD_CH_MAX_RANGE is admitted too
	// * (chDashboardFilteredOverRangeEligible, dashboard_engine_filtered_range.go). Its build runs a
	// * scan guard and the filtered row guard first; a refusal is errFilteredOverBudget, answered
	// * below by the counted per-card path, as before.
	chEligible := !sharedFlightTriedRaw &&
		chDashboardEligible(chEngineCfg, siteID, interval, pf, imp.ok) &&
		(chDashboardRangeEligible(startDate, endDate) ||
			chDashboardFilteredOverRangeEligible(chEngineCfg, startDate, endDate, pf, interval))
	var chIn database.TodaySinglePassInput
	var chFilter *CompiledDashboardFilter
	if chEligible {
		if dsShapeEligible {
			chIn = dsIn // identical derivation (buildTodaySinglePassInputForCH); avoid recomputing
		} else {
			chIn = buildTodaySinglePassInputForCH(site, siteID, startDate, endDate, interval, limit, site.HideUnknownLocations)
			chIn.Imported = imp.merge
		}
		// * chEligible already proved this compiles (its own filter-compile check above) —
		// * re-compiling here, rather than threading the result through, costs one more pure
		// * string-building pass and keeps this call site's shape identical to every other
		// * eligibility-then-build pair in this file. nil for an unfiltered page; a page with only
		// * event conditions compiles to a filter carrying them (compilePageFilter).
		chFilter, _ = compilePageFilter(pf)
	}

	if dsShapeEligible && daystateMode(dsEngineCfg) == "shadow" {
		// * Shadow mode never changes what this request is served by — it runs OFF the response
		// * path, compared against whatever the rest of this function ends up serving. Deferred
		// * so it fires on EVERY return path below (the "on"/clickhouse branches, the per-card
		// * fan-out's success path, its error path), reading the function's own NAMED return
		// * values at the instant it actually returns — never the partially-filled `response`
		// * object a failed per-card fan-out leaves behind, which the real caller never received
		// * either (outErr != nil there) and comparing against it would be meaningless.
		defer func() {
			if outErr != nil || outResp == nil {
				return
			}
			want := outResp
			go shadowCompareDaystate(dsEngineCfg.Client, siteID, dsIn, daystateOpenDayMode(dsEngineCfg), want, outSnapshotAt)
		}()
	}

	if daystateErr != nil && !(chEligible && chEngineCfg.Mode == "clickhouse") && !errors.Is(daystateErr, chdash.ErrDaystateIneligible) {
		return nil, snapshotAt, dashboardCHFailed(siteID, "day-state read", daystateErr, "error")
	}

	if chEligible && chEngineCfg.Mode == "clickhouse" {
		if err := dashboardCHAvailable(chEngineCfg.Client); err != nil {
			return nil, snapshotAt, err
		}
		// * chSnapshotAt (PULSE-282 F4 review blocker) is the build actually SERVED's own
		// * chdash.SharedBuild.SnapshotAt, never this function's own outer `snapshotAt` (this
		// * request's arrival time) — a shared/joined build can be up to 5 minutes older, and the
		// * Redis compare-and-set below (cachedData.SnapshotAt, GetDashboardHandler) must see that
		// * real age or a stale, shared build can win the CAS over a genuinely fresher cached entry.
		chCtx := ctx
		if in.background {
			chCtx = withBackgroundBuild(ctx)
		}
		chResp, chSnapshotAt, _, chErr := buildDashboardViaClickHouse(chCtx, chEngineCfg, db, dashboardCache, siteID, chIn,
			snapshotAt, chEngineCfg.CHTimeout, chEngineCfg.WatermarkBudget, siteSem, globalSem, chFilter, pf, in.live, response, sharedBuildRawOnly)
		if chErr == nil {
			return chResp, chSnapshotAt, nil
		}
		if ctx.Err() != nil {
			return nil, snapshotAt, chErr
		}
		// * PULSE-313: a background build the live gate turned away is SKIPPED, never rebuilt on
		// * Postgres — the warmer retries it next pass, and the per-card fan-out below is exactly
		// * the load it must not add while live traffic holds the gate.
		if in.background && errors.Is(chErr, errBackgroundYielded) {
			metrics.DashboardEngineFallbackTotal.WithLabelValues("busy").Inc()
			return nil, snapshotAt, chErr
		}
		// * The live-concurrency gate's own "no free slot" signal is checked BEFORE
		// * chFallbackReason, which classifies ClickHouse's own errors by exception code.
		// * analytics.ErrShadowLiveBusy (PULSE-291 review finding 1) is matched here too, belt and
		// * suspenders: GetOrBuild's singleflight key now keeps a shadow attempt from ever being
		// * the leader a live caller joins, so this ctx should never actually carry it — but if it
		// * ever does, it is a gate-contention/headroom event, never an opaque ClickHouse failure
		// * ("ch_error"), and must be classified and logged as "busy" the same way.
		// *
		// * PUL-17 (ruling Q5, Stage 1): a filtered range over DASHBOARD_CH_MAX_RANGE whose scan or
		// * qualifying sessions are over the raw build's budget has no ClickHouse answer yet (the
		// * design doc's §4.3 is the open question for it): the per-card path below, counted, as
		// * before Stage 1 — never a failed request and never the 422 a shorter range gets.
		if errors.Is(chErr, errFilteredOverBudget) {
			perCardReason = "filtered_over_budget"
			perCardCause = chErr
			if !database.PostgresEventsRetired() {
				metrics.DashboardEngineFallbackTotal.WithLabelValues("filtered_over_budget").Inc()
			}
		} else {
			// * PUL-16: a failed ClickHouse build is a failed request, never the Postgres per-card path.
			return nil, snapshotAt, dashboardCHFailed(siteID, "clickhouse dashboard engine", chErr, "")
		}
	}

	// * Reaching the per-card Postgres path with the engine configured means the request SHAPE has
	// * no ClickHouse answer yet (filters that do not compile, imported history in range, a range
	// * over DASHBOARD_CH_MAX_RANGE per-day state could not serve — including "All time" past a
	// * year, whose week/month interval only per-day state answers since PUL-17, with a day not
	// * yet built or past the builder's DAYSTATE_BACKFILL_DAYS — a filter on such a range with a
	// * week or month interval, or a filtered range over that cap whose scan or qualifying sessions
	// * are over the raw build's budget). Counted so Phase 2 of the design can drive it to zero;
	// * never a failed build.
	// *
	// * 🔴 After the ingest cut (INGEST_TARGET=clickhouse) Postgres `events` receives nothing, so this
	// * path would answer from a table frozen at the cut, silently (cut gate 8). It is refused there,
	// * for every reason it is reached, a person's build and the warmer's alike.
	// *
	// * Event conditions have no Postgres form at all (design 15-11-2026-event-and-outbound-link-filter-
	// * design.md §6.3): a page with one that no ClickHouse engine above answered is a 422 here, in a test
	// * lane and on staging as in production, never the per-card fan-out with the conditions left out.
	if pf.HasEvents() {
		return nil, snapshotAt, errEventFilterOnPostgres
	}
	// * "Match any" likewise (design 16-11-2026-match-any-filter-design.md §4): the per-card fan-out's
	// * builders join every filter with AND, so it would answer "Match all" for the page.
	if pf.Any {
		return nil, snapshotAt, database.ErrMatchAnyNoPostgres
	}
	if database.PostgresEventsRetired() {
		return nil, snapshotAt, refusePerCardAfterCut(siteID, perCardReason, in.background, perCardCause)
	}
	if chEngineCfg.Mode == "clickhouse" && !in.background {
		metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape").Inc()
	}
	// * PUL-16 Phase 2: the same reads on the one counter every Postgres-only analytics read uses —
	// * including the warmer's (background) per-card builds, which the counter above has never
	// * counted.
	if chEngineCfg.Mode == "clickhouse" {
		if in.background {
			metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardWarmerPerCardRead).Inc()
		} else {
			metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead).Inc()
		}
	}

	var wg sync.WaitGroup
	var mtx sync.Mutex
	var hasError bool

	// * Two-tier concurrency limiting for every per-card query below: siteSem/globalSem were
	// * selected once, up near response's own construction, so the single-pass block above gates
	// * its own queries through the identical pair (see that block's comment). Respects request
	// * context cancellation so queries abort promptly on client disconnect.
	// *
	// * A background build (the PULSE-201 warmer) takes neither per-site nor global: it holds
	// * each slot for up to its relaxed 25 s deadline, and on those slots that would make the
	// * very person the warmer serves wait behind it for any other view of the same site. It
	// * takes only warmerQuerySem, a small pod-wide budget of its own.
	// *
	// * A live build (PULSE-223) takes neither for the same reason, from the other
	// * direction: it is cheap and frequent, and sharing the per-site semaphore with a
	// * Today build of the SAME site let that build's up-to-~13s hold on most/all of the
	// * site's 10 slots queue a live poll behind it (measured p95 7s / max 10.3s on a
	// * query that alone takes ~30ms). It takes only liveQuerySem, its own pod-wide budget.
	runQuery := func(fn func() error) {
		defer wg.Done()
		release, err := acquireDashboardQuerySlots(ctx, siteSem, globalSem)
		if err != nil {
			mtx.Lock()
			hasError = true
			mtx.Unlock()
			return
		}
		defer release()
		if err := fn(); err != nil {
			slog.Error("dashboard query failed", "error", err, "siteID", siteID)
			mtx.Lock()
			hasError = true
			mtx.Unlock()
		}
	}

	// * Count queries: must match the number of go runQuery(...) calls below
	wg.Add(21)

	go runQuery(func() error {
		var stats *database.Stats
		var err error
		if len(pageviewFilters) > 0 {
			stats, err = db.GetFilteredStatsForDateRange(ctx, siteID, startDate, endDate, pageviewFilters)
		} else {
			stats, err = db.GetStatsForDateRange(ctx, siteID, startDate, endDate, site.Timezone)
		}
		if err == nil {
			mtx.Lock()
			response.Stats = stats
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		count, err := realtimeVisitorsCount(ctx, db, siteID)
		if err == nil {
			mtx.Lock()
			response.RealtimeVisitors = count
			mtx.Unlock()
			dashboardCache.SetRealtimeVisitors(ctx, siteID, count)
		}
		return err
	})

	go runQuery(func() error {
		stats, err := db.GetTimeSeriesStats(ctx, siteID, startDate, endDate, interval, pageviewFilters, site.Timezone)
		if err == nil {
			mtx.Lock()
			response.DailyStats = stats
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		pages, err := db.GetTopPages(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.TopPages = pages
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		pages, err := db.GetEntryPages(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.EntryPages = pages
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		pages, err := db.GetExitPages(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.ExitPages = pages
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		referrers, err := db.GetTopReferrers(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.TopReferrers = referrers
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		channels, err := db.GetChannelStats(ctx, siteID, startDate, endDate, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.Channels = channels
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		languages, err := db.GetLanguageStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.Languages = languages
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		languageGroups, err := db.GetLanguageGroupStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.LanguageGroups = languageGroups
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		timezones, err := db.GetTimezoneStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.Timezones = timezones
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		// * Always fetch more countries for the map visualization
		countries, err := db.GetCountryStats(ctx, siteID, startDate, endDate, 250, pageviewFilters, site.HideUnknownLocations)
		if err == nil {
			mtx.Lock()
			response.Countries = countries
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		cities, err := db.GetCityStats(ctx, siteID, startDate, endDate, limit, pageviewFilters, site.HideUnknownLocations)
		if err == nil {
			mtx.Lock()
			response.Cities = cities
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		regions, err := db.GetRegionStats(ctx, siteID, startDate, endDate, limit, pageviewFilters, site.HideUnknownLocations)
		if err == nil {
			mtx.Lock()
			response.Regions = regions
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		browsers, err := db.GetBrowserStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.Browsers = browsers
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		oss, err := db.GetOSStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.OS = oss
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		devices, err := db.GetDeviceStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.Devices = devices
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		resolutions, err := db.GetScreenResolutionStats(ctx, siteID, startDate, endDate, limit, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.ScreenResolutions = resolutions
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		campaigns, err := db.GetCampaigns(ctx, siteID, startDate, endDate, limit, filters)
		if err == nil {
			mtx.Lock()
			response.Campaigns = campaigns
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		goalCounts, err := db.GetGoalCounts(ctx, siteID, startDate, endDate, 100, filters)
		if err == nil {
			mtx.Lock()
			response.GoalCounts = goalCounts
			mtx.Unlock()
		}
		return err
	})

	go runQuery(func() error {
		scrollDepth, err := db.GetScrollDepthDistribution(ctx, siteID, startDate, endDate, pageviewFilters)
		if err == nil {
			mtx.Lock()
			response.ScrollDepth = scrollDepth
			mtx.Unlock()
		}
		return err
	})

	wg.Wait()

	if hasError {
		return nil, snapshotAt, fmt.Errorf("one or more dashboard queries failed")
	}

	// * Shadow mode (spec §1.2): the per-card result above is what the caller gets,
	// * unchanged. For a sampled share of eligible builds, additionally run the single pass on
	// * a DETACHED context, off the response path, and compare — a monitoring signal ahead of
	// * flipping TODAY_SINGLE_PASS to "on", never a substitution. response is read-only from
	// * here on (every exit path above already returned); reading it from the spawned goroutine
	// * after this function returns is safe for the same reason the warmer's own comment gives
	// * for its own cached copy (dashboard_warmer.go): nothing mutates a built *DashboardResponse
	// * in place once it leaves this function.
	if tspEligible && tspMode == "shadow" && rand.Float64() < database.TodaySinglePassShadowSample() {
		go shadowCompareTodaySinglePass(db, tspIn, response, siteID)
	}

	// * PULSE-236 shadow mode: same shape as the block above, a DIFFERENT engine and sample
	// * rate. response is read-only from here on for the identical reason that block's own
	// * comment gives.
	if chEligible && chEngineCfg.Mode == "shadow" && rand.Float64() < chEngineCfg.ShadowSample {
		go shadowCompareDashboardEngine(chEngineCfg.Client, siteID, chIn, snapshotAt, chEngineCfg.WatermarkBudget, response, chFilter, pf)
	}

	return response, snapshotAt, nil
}

func GetDashboardHandler(db *database.Client, dashboardCache *cache.DashboardCache) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify access (owner or public)
		site := verifySiteAccess(c, db, siteID)
		if site == nil {
			return
		}

		// * Parse date range (period is read + defaulted inside resolvePublicScopedRange)
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}
		interval, ok := AllowlistQuery(c, "interval", "day", AllowedStatsInterval)
		if !ok {
			return
		}

		// * Public-scoped reads (anonymous share OR authenticated non-member on a public
		// * site) are constrained to the closed set of request shapes the share page sends:
		// *   F1 — fixed allowlisted period, no arbitrary date range;
		// *   F2 — day interval only (sub-day buckets are one visitor's arrival timeline);
		// *   F19 — fixed row limit (the ten rows the share page draws).
		// * (Until D8, 21-10-2026, F1 and F19 also closed range-differencing and row-count
		// * probes against the five-visitor floor.) Member reads are unaffected and keep full fidelity.
		interval = clampPublicScopedInterval(c, interval)
		if isPublicScopedRead(c) {
			limit = publicShareRowLimit
		}

		// * REALTIME MODE (?minutes=N). One fan-out already feeds the chart, the KPI rail
		// * and every block below, so a rolling window belongs here rather than in a
		// * parallel set of live endpoints — realtime then renders through exactly the
		// * same path as every other period, and a block cannot be live in one place and
		// * stale in another.
		liveMinutes, isLive, ok := parseLiveWindow(c)
		if !ok {
			return
		}

		var startDate, endDate time.Time
		var resolvedPeriod string
		if isLive {
			// * The window ends NOW, not at the end of a calendar day, and its buckets are
			// * minutes. Interval is forced rather than accepted: a live window rendered at
			// * day granularity is one bar, which is not a chart.
			interval = "minute"
			startDate, endDate = liveWindowBounds(liveMinutes, time.Now())
		} else {
			// * resolvePublicScopedRange returns the period it actually resolved (it applies the
			// * public default itself), so the cache key below keys on the same value the range
			// * came from — one default, no drift between the range and the key.
			startDate, endDate, resolvedPeriod, ok = resolvePublicScopedRange(c, db, site)
			if !ok {
				return
			}
			// * "All time" is the one range that may run past a year: the server picks the
			// * bucket (week, then month) so it answers instead of 400ing on the caps below.
			// * Every other range keeps the interval it asked for.
			if resolvedPeriod == PeriodAll {
				interval = database.IntervalForSpan(interval, startDate, endDate)
			}
			// * An explicit single-day range equal to the site's CURRENT day IS Today: give it
			// * Today's period, so it shares Today's cache key, singleflight key and warmer
			// * registry entry (rangeIsTodayAt). Only a member's custom range arrives here with
			// * resolvedPeriod == "": a public-scoped read is refused explicit dates and always
			// * resolves an allowlisted period, so this cannot widen the share surface. The
			// * response does not change: the range, the interval and the filters are the same,
			// * and date_range and interval are derived from them, not from the period.
			resolvedPeriod = canonicalDashboardPeriod(resolvedPeriod, startDate, endDate, site.Timezone, time.Now())
		}

		// * The interval and the range are parsed independently, so the combination has
		// * to be checked explicitly — otherwise interval=minute over a year expands to
		// * 527,040 series rows. The query builder enforces this too; this call is here
		// * so the caller gets a 400 explaining the limit rather than a 500.
		if err := database.ValidateIntervalSpan(interval, startDate, endDate); err != nil {
			BadRequest(c, err.Error())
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

		// * Format cache key components
		startDateFormatted, endDateFormatted, cacheInterval := dashboardCacheKeyParts(
			startDate, endDate, interval, resolvedPeriod, isLive, liveMinutes)

		// * PULSE-232: resolved ONCE, from the range the server already computed above (never
		// * from anything the client sends), and reused for both the unfiltered and filtered
		// * write below — see dashboardTTLClass for what decides it.
		ttlClass := dashboardTTLClass(isLive, time.Now(), endDate, site.Timezone)

		// * Try to get cached data first (works for both unfiltered and filtered requests)
		cacheFilterHash := cache.PageFilterHash(pf)

		// * isDefaultTodayRead names the ONE Today variant a live-to-Today switch lands
		// * on — unfiltered, non-live, period=today — computed once so the registry
		// * touch below and the cache-hit metric after the lookup can never name a
		// * different set of requests from each other.
		isDefaultTodayRead := pf.Empty() && !isLive && resolvedPeriod == "today"

		// * Registry touch for the dashboard warmer (PULSE-201, widened PULSE-225):
		// * record that this site's Today dashboard is being watched, regardless of
		// * whether this call hits or misses the cache below — the warmer needs to know
		// * a dashboard is open BEFORE its entry goes stale, not only after someone's
		// * request already paid the rebuild cost. Scoped tight on purpose: a FILTERED
		// * read still churns constantly and is not what the warmer exists to protect —
		// * never register one.
		// *
		// * Two triggers reach the SAME registry, because they are the same promise seen
		// * from two different viewers:
		// *  - a direct Today reader touches under its OWN interval/limit — PULSE-201.
		// *  - PULSE-225: a LIVE (realtime) viewer touches too. The one thing known about
		// *    every live viewer is that switching back to Today is the next click a
		// *    person on this page can make, and until now that switch was ALWAYS a cold
		// *    21-query build — the gate the 02-10 incident traced to
		// *    (TouchTodayDashboard was `!isLive`-gated, so a viewer who never left live
		// *    mode never had a warm Today). The live request's own `interval` is
		// *    "minute" for ITS OWN rolling window, not the Today interval a switch will
		// *    ask for, so it is recomputed with todayDashboardInterval — never read off
		// *    this request.
		// *
		// * `limit` is shared as-is: the frontend sends the SAME hardcoded row limit (10)
		// * on every dashboard fetch, live or not (lib/swr/dashboard.ts's one
		// * `fetchers.dashboard`), so a live request's own limit already equals what the
		// * eventual Today request will send.
		if pf.Empty() {
			switch {
			case isDefaultTodayRead:
				dashboardCache.TouchTodayDashboard(c.Request.Context(), siteID, interval, limit)
			case isLive:
				dashboardCache.TouchTodayDashboard(c.Request.Context(), siteID, todayDashboardInterval(site.Timezone, time.Now()), limit)
			}
		}

		cached, found := dashboardCache.GetDashboard(c.Request.Context(), siteID, startDateFormatted, endDateFormatted, cacheInterval, limit, cacheFilterHash)

		// * PULSE-225: production's way to verify "a switch to Today was a cache hit"
		// * without a trace per request. The exact variant the registry touch above
		// * protects — unfiltered, non-live, period=today — gets its OWN cache_type
		// * label on the SAME CacheHits/CacheMisses vec dashboardCache.GetDashboard
		// * already increments under cache_type="dashboard" (every period, every
		// * filter) — reused, not a new metric family. Watch
		// * `rate(pulse_cache_hits_total{cache_type="dashboard_today"}[5m])` against
		// * the misses of the same label.
		if isDefaultTodayRead {
			if found {
				metrics.CacheHits.WithLabelValues("dashboard_today").Inc()
			} else {
				metrics.CacheMisses.WithLabelValues("dashboard_today").Inc()
			}
		}

		if found {
			// * Always get fresh real-time count (cached separately with 5s TTL)
			if realtimeCount, found := dashboardCache.GetRealtimeVisitors(c.Request.Context(), siteID); found {
				cached.RealtimeVisitors = realtimeCount
			} else {
				// * Fallback to database if cache miss
				count, err := realtimeVisitorsCount(c.Request.Context(), db, siteID)
				if err == nil {
					cached.RealtimeVisitors = count
					dashboardCache.SetRealtimeVisitors(c.Request.Context(), siteID, count)
				}
			}

			// * Return cached data with site info — through the ONE hydrate
			// * helper. 🔴 This exact spot was the THIRD hand-copied field
			// * list (the fast path every warm-cache request takes), and the
			// * one that kept serving stripped campaigns after the two
			// * singleflight copies were fixed — the miss that turned a
			// * one-line field addition into a day of flapping. The parity
			// * test's source scan now refuses any hydrate outside the helper.
			response := responseFromCached(site, cached)
			response.DateRange = DateRange{
				Start: FormatDateInTimezone(startDate, site.Timezone),
				End:   FormatDateInTimezone(endDate, site.Timezone),
			}
			response.Interval = interval

			respondDashboard(c, response)
			return
		}

		var response *DashboardResponse

		if pf.Empty() {
			// * Singleflight: deduplicate concurrent cache rebuilds for the same dashboard key.
			// * When the cache expires, many requests may arrive at once. Only one goroutine
			// * runs the expensive DB queries; the rest wait and share the result.
			// * limit is part of the payload shape (it bounds every dimension list), so it
			// * MUST be in the singleflight key too — the Redis key already carries it. Without
			// * it, a member's limit=100 flight and a public-scoped limit=10 flight collapse
			// * onto one build and the winner's row count is served to both, which both
			// * over-serves the public caller (past the fixed public row limit) and mis-serves the member.
			sfKey := dashboardSFKey(siteID, startDateFormatted, endDateFormatted, cacheInterval, limit)
			result, sfErr, _ := dashboardSFGroup.Do(sfKey, func() (interface{}, error) {
				// * Double-check cache inside singleflight (another request may have just populated it)
				if cached, found := dashboardCache.GetDashboard(c.Request.Context(), siteID, startDateFormatted, endDateFormatted, cacheInterval, limit, ""); found {
					resp := responseFromCached(site, cached)
					return resp, nil
				}

				// * buildStart times ONLY this call, inside the closure the singleflight LEADER
				// * alone executes (PULSE-235) — a follower blocked on dashboardSFGroup.Do never
				// * runs this body at all, so this is always the leader's own build time, never a
				// * follower's wait for it, by construction rather than by excluding anything.
				buildStart := time.Now()
				resp, snapshotAt, err := buildDashboard(c.Request.Context(), db, dashboardCache, dashboardBuildInput{
					site: site, siteID: siteID, startDate: startDate, endDate: endDate,
					interval: interval, limit: limit, filters: filters, events: pf.Events, matchAny: pf.Any, live: isLive, period: resolvedPeriod,
				})
				if err != nil {
					return nil, err
				}
				buildDuration := time.Since(buildStart)

				// * Cache the result for future requests. SnapshotAt (not CachedAt, set inside
				// * SetDashboard) is what the compare-and-set arbitrates on — see its comment.
				cachedData := cachedFromResponse(resp)
				cachedData.SnapshotAt = snapshotAt
				// * BuildDuration (PULSE-235): feeds cache.ResolveDashboardTTL's cost-proportional
				// * open-range TTL — see DashboardCachedData.BuildDuration's own comment.
				cachedData.BuildDuration = buildDuration
				dashboardCache.SetDashboard(c.Request.Context(), siteID, startDateFormatted, endDateFormatted, cacheInterval, limit, "", cachedData, ttlClass)

				return resp, nil
			})

			if sfErr != nil {
				respondDashboardBuildError(c, sfErr)
				return
			}
			response = result.(*DashboardResponse)
		} else {
			// * Filtered requests: cache with a shorter TTL (30s) and use singleflight
			// * to deduplicate identical filter combos requested concurrently.
			fHash := cache.PageFilterHash(pf)
			sfKey := fmt.Sprintf("dashboard:%s:%s:%s:%s:l:%d:f:%s", siteID, startDateFormatted, endDateFormatted, cacheInterval, limit, fHash)

			result, sfErr, _ := dashboardSFGroup.Do(sfKey, func() (interface{}, error) {
				// * Check filtered cache first
				if cached, found := dashboardCache.GetDashboard(c.Request.Context(), siteID, startDateFormatted, endDateFormatted, cacheInterval, limit, fHash); found {
					resp := responseFromCached(site, cached)
					return resp, nil
				}

				// * See the unfiltered branch above: timing only wraps this leader-only call.
				buildStart := time.Now()
				resp, snapshotAt, err := buildDashboard(c.Request.Context(), db, dashboardCache, dashboardBuildInput{
					site: site, siteID: siteID, startDate: startDate, endDate: endDate,
					interval: interval, limit: limit, filters: filters, events: pf.Events, matchAny: pf.Any, live: isLive, period: resolvedPeriod,
				})
				if err != nil {
					return nil, err
				}
				buildDuration := time.Since(buildStart)

				// * Cache the filtered result (shorter TTL). SnapshotAt, as above.
				cachedData := cachedFromResponse(resp)
				cachedData.SnapshotAt = snapshotAt
				// * BuildDuration (PULSE-235) — see the unfiltered branch above. A filtered entry's
				// * classMinimum (filteredCacheTTL) is resolved inside SetDashboard from filterHash,
				// * not here.
				cachedData.BuildDuration = buildDuration
				dashboardCache.SetDashboard(c.Request.Context(), siteID, startDateFormatted, endDateFormatted, cacheInterval, limit, fHash, cachedData, ttlClass)

				return resp, nil
			})

			if sfErr != nil {
				respondDashboardBuildError(c, sfErr)
				return
			}
			response = result.(*DashboardResponse)
		}

		response.DateRange = DateRange{
			Start: FormatDateInTimezone(startDate, site.Timezone),
			End:   FormatDateInTimezone(endDate, site.Timezone),
		}
		response.Interval = interval
		respondDashboard(c, response)
	}
}

// respondDashboard is the SINGLE exit for the dashboard payload: the handler answers
// from cache on one path and from fresh queries on the other, and both end here.
//
// Every caller gets the same payload for the same cache key. Until 21-10-2026 a
// public-scoped read (a share link, or a signed-in non-member on a public site) was
// floored here: every breakdown row under five visitors withheld and reported as
// `suppression`. D8 removed that floor from every surface ("all data needs to be
// accurate"), so a share link now shows the rows its owner's team sees. What still
// differs on a public-scoped read is decided upstream, before the queries run: filters
// refused, the fixed windows, and the public row limit.
//
// 🔴 The response is shared: dashboardSFGroup is a package-level singleflight, so
// concurrent callers with the same key receive the SAME *response pointer, and a cached
// payload is served to every caller class. Never edit it per caller here; a future
// per-caller difference must copy first.
func respondDashboard(c *gin.Context, response *DashboardResponse) {
	c.JSON(http.StatusOK, response)
}

// * GetLanguagesHandler gets language statistics for a site
func GetLanguagesHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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

		// * PULSE-173: the card's "view all" modal asks for the SAME grouped shape the
		// * bundled dashboard carries (language_groups) via ?group=language, instead of a
		// * second endpoint. Any other or absent value keeps today's per-locale response —
		// * an older frontend build (no ?group= param at all) sees no change.
		if c.Query("group") == "language" {
			groups, err := routeReadForPage(ctx, pf,
				func(ctx context.Context) ([]*database.LanguageGroupStat, error) {
					return db.GetLanguageGroupStats(ctx, siteID, startDate, endDate, limit, filters)
				},
				chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.LanguageGroupStat { return d.LanguageGroups }))
			if err != nil {
				slog.Error("failed to get language group stats", "error", err, "siteID", siteID)
				respondAnalyticsReadError(c, err, "Failed to get language stats")
				return
			}
			imported, ok := cardImported(c, ctx, db, scope, "language", startDate, endDate, !pf.Empty())
			if !ok {
				return
			}
			c.JSON(http.StatusOK, gin.H{"language_groups": groups, "imported": imported})
			return
		}

		languages, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.LanguageStat, error) {
				return db.GetLanguageStats(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.LanguageStat { return d.Languages }))
		if err != nil {
			slog.Error("failed to get language stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get language stats")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "language", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"languages": languages, "imported": imported})
	}
}

// * GetTimezonesHandler gets timezone statistics for a site
func GetTimezonesHandler(db *database.Client) gin.HandlerFunc {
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
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 10, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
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
		ctx := chListSurfaceCtx(c.Request.Context(), db, site, siteID, startDate, endDate, pf, limit)

		timezones, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.TimezoneStat, error) {
				return db.GetTimezoneStats(ctx, siteID, startDate, endDate, limit, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, limit, requestIsLiveWindow(c), func(d *database.TodayDashboard) []*database.TimezoneStat { return d.Timezones }))
		if err != nil {
			slog.Error("failed to get timezone stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get timezone stats")
			return
		}

		c.JSON(http.StatusOK, gin.H{"timezones": timezones})
	}
}

// * GetChannelsHandler returns channel classification stats
func GetChannelsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		period := c.DefaultQuery("period", "")

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, period)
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

		// Routed (PULSE-236 A11) under CH_READ_LISTS, the same "lists" surface as the other full-list
		// card routes (chread_lists.go): the dashboard statement's channels card. Channels are a
		// small fixed set of classes and this route takes no limit, so the arm reads them at the
		// shared build's own list size, which also lets it reuse a build the dashboard already made.
		ctx = chListSurfaceCtx(ctx, db, site, siteID, startDate, endDate, pf, chdash.SharedBuildListLimit)
		channels, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.ChannelStat, error) {
				return db.GetChannelStats(ctx, siteID, startDate, endDate, filters)
			},
			chListArm(chReadRouter(), site, siteID, startDate, endDate, pf, chdash.SharedBuildListLimit, requestIsLiveWindow(c),
				func(d *database.TodayDashboard) []*database.ChannelStat { return d.Channels }))
		if err != nil {
			slog.Error("failed to get channel data", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get channel data")
			return
		}

		imported, ok := cardImported(c, ctx, db, scope, "channel", startDate, endDate, !pf.Empty())
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"channels": channels, "imported": imported})
	}
}

// eventPropertyFilters reads the page's filters for the two event-property reads below.
//
// Until 15-11-2026 neither read took a filter. The dashboard's goals card does (its rows are the
// event rows that match the page's filters), so under a filter the card listed an event with its
// filtered count while the event's properties, opened under it, were the whole site's: on the
// demo site, with "device is mobile" on, one event read 1,217 and its property values added up
// to 2,019. Both reads now apply the same filters to the same rows, so a property carried by
// every event of a name adds up to that event's count on the card, with or without a filter.
//
// Any event_name filter is dropped: the path names the event. A page filter on another event
// has nothing to say about this one, and applying it would return nothing for an event the card
// itself would not list. ParseFilters has already written the 400 when ok is false (a malformed
// filter, or any filter on a public-scoped read).
//
// The page's event conditions stay (ParsePageFilters): an opened event's properties are counted among
// the same visitors as its row on the Events list, which the conditions narrow.
func eventPropertyFilters(c *gin.Context) (database.PageFilters, bool) {
	pf, ok := ParsePageFilters(c)
	if !ok || c.IsAborted() {
		return database.PageFilters{}, false
	}
	pf.Dimensions = database.StripEventNameFilter(pf.Dimensions)
	return pf, true
}

// * GetEventPropertyKeysHandler returns the distinct property keys for a given event name
func GetEventPropertyKeysHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		eventName := c.Param("eventName")
		if eventName == "" {
			BadRequest(c, "Event name is required")
			return
		}

		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := eventPropertyFilters(c)
		if !ok {
			return
		}

		// * PULSE-236 Track C: tag ctx with surface "event_properties" only when this request is
		// * eligible (chEventPropertiesEligible — no imported history in range, plan §2 F1's
		// * NON-NEGOTIABLE); an ineligible request stays untagged, which is invisible to the
		// * router by construction (analytics.WithSurface's own doc comment) — it runs the
		// * Postgres leaf below exactly as it always has, with no router involvement at all.
		ctx := c.Request.Context()
		if chEventPropertiesEligible(ctx, db, site, startDate, endDate, pf) {
			ctx = analytics.WithSurface(ctx, CHEventPropertiesSurface)
		} else {
			ctx = analytics.WithIneligible(ctx, CHEventPropertiesSurface)
		}
		keys, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.EventPropertyKey, error) {
				return db.GetEventPropertyKeys(ctx, siteID, eventName, startDate, endDate, pf.Dimensions)
			},
			chEventPropertyKeysArm(chReadRouter(), siteID, eventName, startDate, endDate, pf))
		if err != nil {
			slog.Error("failed to get event property keys", "error", err, "siteID", siteID, "eventName", eventName)
			respondAnalyticsReadError(c, err, "Failed to get event property keys")
			return
		}

		c.JSON(http.StatusOK, gin.H{"keys": keys})
	}
}

// * GetEventPropertyValuesHandler returns value breakdown for a given event name + property key
func GetEventPropertyValuesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		eventName := c.Param("eventName")
		if eventName == "" {
			BadRequest(c, "Event name is required")
			return
		}

		propName := c.Param("propName")
		if propName == "" {
			BadRequest(c, "Property name is required")
			return
		}

		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		limit, ok := ParseLimit(c, "limit", 20, LimitMin, LimitMaxPages)
		if !ok {
			return
		}

		startDate, endDate, ok := dashboardRange(c, db, site, startDateStr, endDateStr, c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := eventPropertyFilters(c)
		if !ok {
			return
		}

		// * PULSE-236 Track C: same eligibility/tagging shape as GetEventPropertyKeysHandler above.
		ctx := c.Request.Context()
		if chEventPropertiesEligible(ctx, db, site, startDate, endDate, pf) {
			ctx = analytics.WithSurface(ctx, CHEventPropertiesSurface)
		} else {
			ctx = analytics.WithIneligible(ctx, CHEventPropertiesSurface)
		}
		values, err := routeReadForPage(ctx, pf,
			func(ctx context.Context) ([]*database.EventPropertyValue, error) {
				return db.GetEventPropertyValues(ctx, siteID, eventName, propName, startDate, endDate, limit, pf.Dimensions)
			},
			chEventPropertyValuesArm(chReadRouter(), siteID, eventName, propName, startDate, endDate, limit, pf))
		if err != nil {
			slog.Error("failed to get event property values", "error", err, "siteID", siteID, "eventName", eventName, "propName", propName)
			respondAnalyticsReadError(c, err, "Failed to get event property values")
			return
		}

		c.JSON(http.StatusOK, gin.H{"values": values})
	}
}
