package api

import (
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
)

// * The Visitors surface — four authenticated, member-strict, per-site read endpoints.
// * Design: an internal note §4 (wire), §9a (UI).
// *
// * ⚠️ THESE HANDLERS MUST NEVER JOIN THE ANONYMOUS SHARE SURFACE.
// * PublicShareRoutes (internal/api/routes.go) is a four-field struct and
// * TestPublicShareSurfaceIsExactlyFiveRoutes pins what is mounted on it. Pulse runs a
// * LIVE PUBLIC DEMO through that group, so anything registered there is readable by
// * anybody with the link. A surface whose thinnest row is one person is not an
// * aggregate. TestVisitorsAreNotOnThePublicShareSurface states this as a test rather
// * than as this comment.
// *
// * They use verifySiteOwnership, never verifySiteAccess: the latter falls through to
// * is_public, which would hand a public site's visitor trails to any authenticated
// * stranger. TestOnlyShareHandlersUseVerifySiteAccess enforces that by parsing this
// * file's AST.

const (
	// visitorsDefaultPageSize / visitorsMaxPageSize bound the roster page (§4.1).
	visitorsDefaultPageSize = 50
	visitorsMaxPageSize     = 100

	// visitsDefaultPageSize / visitsMaxPageSize bound the visits list (§4.3).
	visitsDefaultPageSize = 20
	visitsMaxPageSize     = 100

	// visitEventsPageSize is the trail's page (§4.4). A visit longer than this shows a
	// "load more" rather than a truncated trail that looks complete — the same refusal
	// the CDN and uptime surfaces make about partial data.
	visitEventsPageSize = 200

	// minutesMin / minutesMax bound the rolling live window (§4.1, D5). The floor of 5
	// matches the realtime tracker's own window; the ceiling of 1440 is one day, past
	// which the date range is the right tool.
	minutesMin = 5
	minutesMax = 1440
)

// visitorsDisabledBody is the exact 403 the four endpoints return when the site's
// toggle is off. It is a 403 with a machine-readable code and never an empty 200:
// an empty list would tell the client "this site has no visitors", which is a
// different — and false — statement from "you have not turned this on".
var visitorsDisabledBody = gin.H{"error": "visitor_views_disabled"}

// VisitorRealtimeReader is the slice of the realtime tracker this surface needs.
// An interface rather than *realtime.Tracker so a test can drive active-now without a
// Redis, and so a nil tracker (Redis unavailable at boot) cannot become a non-nil
// interface (the typed-nil footgun NewLivePresence also guards against).
type VisitorRealtimeReader interface {
	GetActiveSessionIDs(siteID string) ([]string, error)
}

// VisitorRealtimeOrNil converts a possibly-nil *realtime.Tracker into an interface that
// is GENUINELY nil when the tracker is. Assigning a nil pointer straight in produces a
// non-nil interface carrying a nil pointer, so the `tracker == nil` guard reads false
// and the next call panics, the same hazard NewLivePresence guards against.
func VisitorRealtimeOrNil(t *realtime.Tracker) VisitorRealtimeReader {
	if t == nil {
		return nil
	}
	return t
}

// visitorScope is everything the four handlers resolve identically: the site, the
// clamped range, and the floor to echo back on the wire.
type visitorScope struct {
	site  *database.Site
	start time.Time
	end   time.Time
	floor time.Time
	// empty is true when the whole requested range sits before the floor. The handler
	// answers with a well-formed empty page rather than an error — asking about last
	// December is a legitimate question whose true answer is "nothing here yet".
	empty bool
}

// resolveVisitorScope runs the shared front half of every visitors endpoint: UUID param,
// member-strict site access, the toggle gate, and range resolution with the floor
// applied. It writes its own error responses; ok == false means the response is already
// sent and the handler must return.
func resolveVisitorScope(c *gin.Context, db *database.Client) (visitorScope, bool) {
	var s visitorScope

	siteID, ok := RequireUUIDParam(c, "id")
	if !ok {
		return s, false
	}

	site := verifySiteOwnership(c, db, siteID)
	if site == nil {
		return s, false
	}
	s.site = site

	if !site.VisitorViewsEnabled {
		c.JSON(http.StatusForbidden, visitorsDisabledBody)
		return s, false
	}

	now := time.Now()
	s.floor = database.VisitorRangeFloor(site, now)

	minutesStr := strings.TrimSpace(c.Query("minutes"))
	startStr := strings.TrimSpace(c.Query("start_date"))
	endStr := strings.TrimSpace(c.Query("end_date"))
	period := strings.TrimSpace(c.Query("period"))

	if minutesStr != "" {
		// * Mutually exclusive, and said so rather than silently preferring one. Two
		// * range specifications in one request mean the caller believes something about
		// * the window that at least one of them contradicts.
		if startStr != "" || endStr != "" || period != "" {
			BadRequest(c, "minutes cannot be combined with start_date, end_date or period")
			return s, false
		}
		minutes, err := strconv.Atoi(minutesStr)
		if err != nil || minutes < minutesMin || minutes > minutesMax {
			BadRequest(c, "minutes must be an integer between "+strconv.Itoa(minutesMin)+" and "+strconv.Itoa(minutesMax))
			return s, false
		}
		s.end = now
		s.start = now.Add(-time.Duration(minutes) * time.Minute)
	} else {
		start, end, ok := memberRange(c, db, site, database.SurfaceVisitors, startStr, endStr, period)
		if !ok {
			return s, false
		}
		s.start, s.end = start, end
	}

	// * Clamp, never reject. A picker that has just been floored still submits whatever
	// * was in the URL, and a 400 there would strand a bookmarked link; the honest
	// * behaviour is to answer for the part of the range that has real identities in it
	// * and to say on the wire where that part begins (range_floor).
	if s.start.Before(s.floor) {
		s.start = s.floor
	}
	if s.start.After(s.end) {
		s.empty = true
	}
	return s, true
}

// activeVisitorKeys resolves the site's currently-active SESSIONS into visitor keys.
//
// Failure here is soft on purpose: a Redis blip must not take the roster down. The dots
// go dark and the rows still render, which is a visibly incomplete answer rather than a
// wrong one — and it is logged so the blip is not silent.
func activeVisitorKeys(c *gin.Context, db *database.Client, tracker VisitorRealtimeReader, siteID string) map[string]bool {
	if tracker == nil {
		return map[string]bool{}
	}
	sessions, err := tracker.GetActiveSessionIDs(siteID)
	if err != nil {
		slog.Warn("visitors: active sessions lookup failed", "error", err, "siteID", siteID)
		return map[string]bool{}
	}
	if len(sessions) == 0 {
		return map[string]bool{}
	}
	keys, err := db.ActiveVisitorKeys(chVisitorsSurfaceCtx(c.Request.Context(), siteID), siteID, sessions, time.Now())
	if err != nil {
		slog.Warn("visitors: active key resolution failed", "error", err, "siteID", siteID)
		return map[string]bool{}
	}
	return keys
}

// GetVisitorsHandler serves GET /sites/:id/visitors (§4.1).
func GetVisitorsHandler(db *database.Client, tracker VisitorRealtimeReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := resolveVisitorScope(c, db)
		if !ok {
			return
		}

		sortKey, ok := AllowlistQuery(c, "sort", "last_seen", visitorSortKeys())
		if !ok {
			return
		}
		order, ok := AllowlistQuery(c, "order", "desc", []string{"asc", "desc"})
		if !ok {
			return
		}
		page, ok := ParseLimit(c, "page", 1, 1, 10000)
		if !ok {
			return
		}
		pageSize, ok := ParseLimit(c, "page_size", visitorsDefaultPageSize, 1, visitorsMaxPageSize)
		if !ok {
			return
		}
		// * The Visitors page in beta (PUL-85): the dashboard's filter, a quick tab and each row's day
		// * for the marks. A request without them is the roster as it was, byte for byte.
		filters, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		only, ok := parseVisitorOnly(c)
		if !ok {
			return
		}
		includeDay, ok := parseVisitorsInclude(c, visitorsIncludeDay)
		if !ok {
			return
		}

		// * The live count is a property of NOW, not of the selected range: the chip says
		// * "2 on the site now" whether the picker is showing today or last week.
		active := activeVisitorKeys(c, db, tracker, scope.site.ID)

		if scope.empty {
			c.JSON(http.StatusOK, gin.H{
				"visitors": []database.VisitorListRow{}, "total": 0,
				"page": page, "page_size": pageSize,
				"range_floor":   scope.floor.UTC().Format(time.RFC3339),
				"site_timezone": scope.site.Timezone,
				"active_now":    len(active),
			})
			return
		}

		// * The Converted tab counts the site's NAMED events (R114): read only when the tab asks.
		var named []string
		if only == database.VisitorOnlyConverted {
			var nerr error
			if named, nerr = db.NamedEventNames(c.Request.Context(), scope.site.ID); nerr != nil {
				slog.Error("visitors: named events failed", "error", nerr, "siteID", scope.site.ID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load visitors"})
				return
			}
		}

		rows, total, err := db.ListVisitors(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), database.VisitorListParams{
			SiteID: scope.site.ID, Timezone: scope.site.Timezone,
			Start: scope.start, End: scope.end,
			Sort: sortKey, Order: order, Page: page, PageSize: pageSize,
			Filters: filters, Only: only, Named: named,
		})
		if err != nil {
			slog.Error("visitors: list failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load visitors")
			return
		}

		keys := make([]string, 0, len(rows))
		for _, r := range rows {
			keys = append(keys, r.VisitorKey)
		}
		attrs, err := db.VisitorAttributes(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), scope.site.ID, scope.site.Timezone, scope.start, scope.end, keys)
		if err != nil {
			slog.Error("visitors: attribute fetch failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load visitors")
			return
		}

		for i := range rows {
			applyVisitorAttributes(&rows[i], attrs[rows[i].VisitorKey], scope.site)
			rows[i].ActiveNow = active[rows[i].VisitorKey]
		}

		if includeDay {
			if err := attachVisitorDays(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), db, scope.site, rows, keys); err != nil {
				slog.Error("visitors: days failed", "error", err, "siteID", scope.site.ID)
				respondAnalyticsReadError(c, err, "Failed to load visitors")
				return
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"visitors": rows, "total": total,
			"page": page, "page_size": pageSize,
			"range_floor":   scope.floor.UTC().Format(time.RFC3339),
			"site_timezone": scope.site.Timezone,
			"active_now":    len(active),
		})
	}
}

// GetVisitorProfileHandler serves GET /sites/:id/visitors/:key (§4.2).
func GetVisitorProfileHandler(db *database.Client, tracker VisitorRealtimeReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := resolveVisitorScope(c, db)
		if !ok {
			return
		}
		key, ok := requireVisitorKey(c)
		if !ok {
			return
		}

		if scope.empty {
			c.JSON(http.StatusNotFound, gin.H{"error": "Visitor not found"})
			return
		}

		profile, err := db.GetVisitorProfile(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), scope.site.ID, scope.site.Timezone, key, scope.start, scope.end)
		if err != nil {
			slog.Error("visitors: profile failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load visitor")
			return
		}
		if profile == nil {
			// * Same 404 for "never existed", "outside the range" and "every session
			// * convicted". Distinguishing them would make this endpoint an oracle for
			// * whether a given hash is a real visitor of this site.
			c.JSON(http.StatusNotFound, gin.H{"error": "Visitor not found"})
			return
		}

		attrs, err := db.VisitorAttributes(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), scope.site.ID, scope.site.Timezone, scope.start, scope.end, []string{key})
		if err != nil {
			slog.Error("visitors: profile attributes failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load visitor")
			return
		}
		applyProfileAttributes(profile, attrs[key], scope.site)

		// * The instant the identity ends is the SERVER's. The client used to derive it from the
		// * YYYY-MM string in the READER's zone, which put one visitor's reset on two different
		// * dates for two colleagues and left an expired identity captioned in the present tense.
		// * visitor_id is NULL on every row, so a profile's key is a session_id, which rotates at
		// * the site's local midnight: a profile covers up to one site day and ends at the next
		// * local midnight after its last visit. A profile with no last visit leaves the field
		// * null and the page silent about the reset, never a fabricated date. The key name
		// * month_resets_at is historical.
		if !profile.LastSeen.IsZero() {
			resetsAt := database.ProfileDayEndInstant(profile.LastSeen, scope.site.Timezone)
			profile.MonthResetsAt = &resetsAt
		}

		active := activeVisitorKeys(c, db, tracker, scope.site.ID)
		profile.ActiveNow = active[key]

		c.JSON(http.StatusOK, gin.H{
			"visitor":       profile,
			"range_floor":   scope.floor.UTC().Format(time.RFC3339),
			"site_timezone": scope.site.Timezone,
		})
	}
}

// GetVisitorVisitsHandler serves GET /sites/:id/visitors/:key/visits (§4.3).
func GetVisitorVisitsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := resolveVisitorScope(c, db)
		if !ok {
			return
		}
		key, ok := requireVisitorKey(c)
		if !ok {
			return
		}
		page, ok := ParseLimit(c, "page", 1, 1, 10000)
		if !ok {
			return
		}
		pageSize, ok := ParseLimit(c, "page_size", visitsDefaultPageSize, 1, visitsMaxPageSize)
		if !ok {
			return
		}
		includeCampaign, ok := parseVisitorsInclude(c, visitorsIncludeCampaign)
		if !ok {
			return
		}

		if scope.empty {
			c.JSON(http.StatusOK, gin.H{"visits": []database.VisitRow{}, "total": 0, "page": page, "page_size": pageSize,
				"site_timezone": scope.site.Timezone})
			return
		}

		visits, total, err := db.ListVisitorVisits(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), scope.site.ID, scope.site.Timezone, key, scope.start, scope.end, page, pageSize)
		if err != nil {
			slog.Error("visitors: visits failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load visits")
			return
		}
		applyVisitSettings(visits, scope.site)

		// * Each visit's campaign (the Visitors page in beta, R112): its first pageview's tags. Numbered
		// * over the whole range, as the visits above are, so the keys match.
		if includeCampaign && len(visits) > 0 {
			campaigns, err := db.VisitCampaigns(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), scope.site.ID, key, scope.start, scope.end)
			if err != nil {
				slog.Error("visitors: visit campaigns failed", "error", err, "siteID", scope.site.ID)
				respondAnalyticsReadError(c, err, "Failed to load visits")
				return
			}
			for i := range visits {
				if v, ok := campaigns[visits[i].VisitKey]; ok {
					campaign := v
					visits[i].Campaign = &campaign
				}
			}
		}

		c.JSON(http.StatusOK, gin.H{"visits": visits, "total": total, "page": page, "page_size": pageSize,
			"site_timezone": scope.site.Timezone})
	}
}

// GetVisitEventsHandler serves GET /sites/:id/visitors/:key/visits/:visitKey/events (§4.4).
func GetVisitEventsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := resolveVisitorScope(c, db)
		if !ok {
			return
		}
		key, ok := requireVisitorKey(c)
		if !ok {
			return
		}

		sessionID, visitNo, ok := parseVisitKey(c)
		if !ok {
			return
		}
		page, ok := ParseLimit(c, "page", 1, 1, 10000)
		if !ok {
			return
		}

		if scope.empty {
			c.JSON(http.StatusOK, gin.H{"events": []database.VisitEvent{}, "total": 0, "page": page, "page_size": visitEventsPageSize,
				"site_timezone": scope.site.Timezone})
			return
		}

		events, total, err := db.ListVisitEvents(chVisitorsSurfaceCtx(c.Request.Context(), scope.site.ID), scope.site.ID, key, sessionID, visitNo,
			scope.start, scope.end, visitEventsPageSize, (page-1)*visitEventsPageSize)
		if err != nil {
			slog.Error("visitors: visit events failed", "error", err, "siteID", scope.site.ID)
			respondAnalyticsReadError(c, err, "Failed to load visit")
			return
		}

		applyTrailSettings(events, scope.site)

		c.JSON(http.StatusOK, gin.H{"events": events, "total": total, "page": page, "page_size": visitEventsPageSize,
			"site_timezone": scope.site.Timezone})
	}
}

// * autoInjectedPathProps are the property keys the tracking script attaches to
// * every custom event by itself. They are not the site's own payload: they are
// * the page's URL and path under another name, and a site that has switched
// * collect_page_paths off has said it does not want that. D6 ("show every
// * property") is about the OWNER'S OWN keys.
// *
// * ⚠️ Ingest stores req.Props verbatim (events.go:947) with no collect_page_paths
// * gate, so these keys are PRESENT in the column for sites that collect no paths.
// * That is an ingest defect and is recorded in the audit; suppressing them on the
// * way out is the read-side half, and it is the half that matters here, because
// * this trail is the only surface that renders them per person.
var autoInjectedPathProps = []string{"url", "page_path"}

// * applyVisitSettings and applyTrailSettings put the visits list and the trail
// * under the SAME collection-settings rule the roster already obeys
// * (applyVisitorAttributes).
// *
// * 🔴 They exist as named helpers rather than as two inline loops because the
// * inline loop is what went wrong: the visits handler filtered `referrer` and
// * not `entry_path`, and the trail filtered nothing at all, while the roster one
// * screen up filtered both. One rule, three spellings, and the two thin ones
// * were on the endpoints nobody had a fixture for.
// *
// * The rule itself is in applyVisitorAttributes' comment and is worth restating:
// * the columns can hold values a site collected BEFORE its owner narrowed the
// * setting, so the read path — not the write path — is what has to enforce the
// * setting as it stands today.
func applyVisitSettings(visits []database.VisitRow, site *database.Site) {
	for i := range visits {
		if !site.CollectReferrers {
			visits[i].Referrer = nil
		}
		if !site.CollectPagePaths {
			visits[i].EntryPath = nil
			visits[i].ExitPath = nil
		}
	}
}

func applyTrailSettings(events []database.VisitEvent, site *database.Site) {
	if site.CollectPagePaths {
		return
	}
	for i := range events {
		// nil, not "/" and not "": an em dash says "not collected", whereas a
		// slash asserts a page the visitor may never have been on.
		events[i].Path = nil
		for _, k := range autoInjectedPathProps {
			delete(events[i].Properties, k)
		}
		if len(events[i].Properties) == 0 {
			events[i].Properties = nil
		}
	}
}

// requireVisitorKey validates the :key path segment.
//
// A visitor key is 32 lowercase hex characters (identityHash truncates SHA-256 to 32).
// Validating the SHAPE keeps a malformed key from reaching the query as a wildcard-ish
// string and keeps the 404 path cheap; it reveals nothing, because a well-formed key
// that does not exist gets the same 404 as one that does but is out of range.
func requireVisitorKey(c *gin.Context) (string, bool) {
	key, ok := RequireParam(c, "key")
	if !ok {
		return "", false
	}
	if len(key) != 32 || !isLowerHex(key) {
		BadRequest(c, "invalid path parameter: key must be a 32-character hex visitor key")
		return "", false
	}
	return key, true
}

// parseVisitKey splits the opaque `{session_id}:{visit_no}` token.
//
// It is validated, not trusted: the session half is re-checked against the visitor key
// inside the query (ListVisitEvents), so the worst a hand-edited token achieves is an
// empty trail.
func parseVisitKey(c *gin.Context) (string, int, bool) {
	raw, ok := RequireParam(c, "visitKey")
	if !ok {
		return "", 0, false
	}
	idx := strings.LastIndex(raw, ":")
	if idx <= 0 || idx == len(raw)-1 {
		BadRequest(c, "invalid path parameter: visitKey")
		return "", 0, false
	}
	sessionID, noStr := raw[:idx], raw[idx+1:]
	if len(sessionID) != 32 || !isLowerHex(sessionID) {
		BadRequest(c, "invalid path parameter: visitKey")
		return "", 0, false
	}
	visitNo, err := strconv.Atoi(noStr)
	if err != nil || visitNo < 1 {
		BadRequest(c, "invalid path parameter: visitKey")
		return "", 0, false
	}
	return sessionID, visitNo, true
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
			continue
		}
		return false
	}
	return true
}

// visitorSortKeys returns the sort allowlist as a stable, sorted slice so the 400
// message ("sort must be one of: …") reads the same every time.
func visitorSortKeys() []string {
	// * The scoped list's keys: the roster's, plus own_events (the Visitors page's Events column), which the
	// * scoped read answers (database.VisitorListParams.Scoped).
	keys := make([]string, 0, len(database.VisitorScopedSortColumns))
	for k := range database.VisitorScopedSortColumns {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// applyVisitorAttributes copies the fetched dimensions onto a roster row, THROUGH the
// site's own collection settings (D7).
//
// The settings filter is applied here rather than in SQL on purpose: the columns can
// hold values a site collected before its owner narrowed the setting, and this surface
// must never show more than the setting currently allows. Suppressed fields become nil —
// the em dash — never an empty string, which the client cannot tell from "collected, and
// blank".
func applyVisitorAttributes(r *database.VisitorListRow, a database.VisitorAttrs, site *database.Site) {
	r.Country, r.Region, r.City = geoFor(site, a.Country, a.Region, a.City)
	if site.CollectDeviceInfo {
		r.DeviceType, r.Browser, r.OS = a.DeviceType, a.Browser, a.OS
	}
	if site.CollectScreenResolution {
		r.ScreenResolution = a.ScreenResolution
	}
	if site.CollectAudienceData {
		r.Language = a.Language
	}
	if site.CollectReferrers {
		r.Referrer = a.Referrer
	}
	if site.CollectPagePaths {
		r.EntryPath = a.EntryPath
	}
}

func applyProfileAttributes(p *database.VisitorProfile, a database.VisitorAttrs, site *database.Site) {
	p.Country, p.Region, p.City = geoFor(site, a.Country, a.Region, a.City)
	if site.CollectDeviceInfo {
		p.DeviceType, p.Browser, p.OS = a.DeviceType, a.Browser, a.OS
	}
	if site.CollectScreenResolution {
		p.ScreenResolution = a.ScreenResolution
	}
	if site.CollectAudienceData {
		p.Language, p.Timezone = a.Language, a.Timezone
	}
	if site.CollectReferrers {
		p.Referrer = a.Referrer
	}
	if site.CollectPagePaths {
		p.EntryPath = a.EntryPath
	}
}

// geoFor applies collect_geo_data, which is a THREE-VALUED string ("full" | "country" |
// "none") and not a boolean — the single most likely place to write a plausible bug.
// "country" must not leak region or city.
func geoFor(site *database.Site, country, region, city *string) (*string, *string, *string) {
	switch site.CollectGeoData {
	case "full":
		return country, region, city
	case "country":
		return country, nil, nil
	default:
		return nil, nil, nil
	}
}
