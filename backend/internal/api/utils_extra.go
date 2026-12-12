package api

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
)

// * Maximum queryable date range (366 days covers any full calendar year).
// * Aliased to the database-layer constant so the range cap and the per-interval
// * granularity caps cannot drift apart — they bound the same query.
const maxDateRangeDays = database.MaxDateRangeDays

// * Helper to parse date range with site timezone and optional period shortcut.
// * When period is non-empty it takes precedence and delegates to ResolvePeriod;
// * otherwise the existing start_date/end_date parsing logic runs.
// * Date boundaries are calculated in the site's timezone so "today" means
// * the user's local today.
// *
// * period is a REQUIRED parameter, deliberately. It used to be variadic, and
// * fifteen handlers omitted it without a compile error — so `period=` on the
// * wire was silently ignored and those endpoints answered for the 30-day
// * default regardless of the preset (the export's campaigns sheet measured
// * 4.6x too high on a 7-day view). A call site that truly has no period
// * concept passes "" and says so where the decision is visible.
func parseDateRange(startStr, endStr, timezone, period string) (time.Time, time.Time, error) {
	var startDate, endDate time.Time
	var err error

	tz := timezone
	if tz == "" {
		tz = "UTC"
	}
	if period != "" {
		return ResolvePeriod(period, tz)
	}

	// * Resolve timezone location (default UTC for backwards compatibility)
	loc := time.UTC
	if timezone != "" {
		loc, err = time.LoadLocation(timezone)
		if err != nil {
			loc = time.UTC
		}
	}

	if startStr != "" {
		startDate, err = time.ParseInLocation("2006-01-02", startStr, loc)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("Invalid start_date format (use YYYY-MM-DD)")
		}
	} else {
		// * Local midnight must be CONSTRUCTED, never Truncate(24h): Go's Truncate
		// * rounds the absolute instant to a 24h multiple since the UTC zero time,
		// * which lands on 02:00 local for Europe/Brussels in summer — the default
		// * window started two hours late and lost every event before 02:00 on its
		// * first day. Same construction ResolvePeriod already uses.
		nowLocal := time.Now().In(loc)
		startDate = time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -30)
	}

	if endStr != "" {
		endDate, err = time.ParseInLocation("2006-01-02", endStr, loc)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("Invalid end_date format (use YYYY-MM-DD)")
		}
		// * Set to the end of that local day: its next local midnight, never +24h (a DST
		// * day is 23 or 25 hours long; see endOfLocalDay).
		endDate = endOfLocalDay(endDate)
	} else {
		endDate = time.Now()
	}

	// * Compare on calendar-day basis (in site timezone). Constructed local
	// * midnights, not Truncate(24h) — see the comment above.
	sl := startDate.In(loc)
	startDay := time.Date(sl.Year(), sl.Month(), sl.Day(), 0, 0, 0, 0, loc)
	el := endDate.In(loc)
	endDay := time.Date(el.Year(), el.Month(), el.Day(), 0, 0, 0, 0, loc)
	if startDay.After(endDay) {
		return time.Time{}, time.Time{}, fmt.Errorf("start_date must be before end_date")
	}
	// * Round absorbs the ±1h a DST transition inside the range adds or removes.
	daysDiff := int(endDay.Sub(startDay).Round(24*time.Hour).Hours() / 24)
	if daysDiff > maxDateRangeDays {
		return time.Time{}, time.Time{}, fmt.Errorf("date range cannot exceed %d days", maxDateRangeDays)
	}

	return startDate, endDate, nil
}

// * liveWindowMin / liveWindowMax bound the rolling live window served by ?minutes=N on
// * the dashboard fan-out. The floor matches the realtime tracker's own five-minute
// * presence window (internal/realtime.realtimeWindow) so the headline count and the
// * window below it describe the same span at the shortest setting; the ceiling is a day,
// * matching the Visitors surface's own minutes= bound rather than inventing a second one.
const (
	liveWindowMin = 5
	liveWindowMax = 1440
)

// * parseLiveWindow reads ?minutes=N, the rolling-now window that puts the dashboard in
// * realtime mode. Returns (minutes, isLive, ok); ok=false means a response has already
// * been written.
// *
// * Two rules, both deliberate:
// *
// *  1. minutes is MUTUALLY EXCLUSIVE with start_date/end_date/period, and says so rather
// *     than silently preferring one. Two range specifications in one request mean the
// *     caller believes something about the window that at least one of them contradicts.
// *     Same rule the Visitors surface already applies (resolveVisitorScope).
// *
// *  2. 🔴 It is REFUSED on a public-scoped read. The share surface is deliberately
// *     constrained to fixed allowlisted periods at day granularity (F1/F2) because a
// *     short window on a low-traffic site is one visitor's arrival time. Realtime on
// *     both surfaces has been asked for; opening it there is a separate, deliberate
// *     step behind the privacy pass in the design doc (§7), not a side effect of adding
// *     the parameter here.
func parseLiveWindow(c *gin.Context) (int, bool, bool) {
	raw := strings.TrimSpace(c.Query("minutes"))
	if raw == "" {
		return 0, false, true
	}
	if strings.TrimSpace(c.Query("start_date")) != "" ||
		strings.TrimSpace(c.Query("end_date")) != "" ||
		strings.TrimSpace(c.Query("period")) != "" {
		BadRequest(c, "minutes cannot be combined with start_date, end_date or period")
		return 0, false, false
	}
	if isPublicScopedRead(c) {
		BadRequest(c, "a shared dashboard serves fixed periods only; minutes is not available here")
		return 0, false, false
	}
	minutes, err := strconv.Atoi(raw)
	if err != nil || minutes < liveWindowMin || minutes > liveWindowMax {
		BadRequest(c, "minutes must be an integer between "+strconv.Itoa(liveWindowMin)+" and "+strconv.Itoa(liveWindowMax))
		return 0, false, false
	}
	return minutes, true, true
}

// * liveWindowBounds is THE rolling window a ?minutes=N request answers for: it ends at now
// * floored to cache.LiveWindowCacheTTL (5 s) and starts N minutes earlier, as instants (not
// * calendar days). The dashboard fan-out and every per-card endpoint (dashboardRange) resolve
// * it here, so a card's full list can never describe a different window from the KPI rail
// * above it.
// *
// * 🔑 The floor is what lets one poll build once (PULSE-341): the live view's dashboard and its
// * list cards arrive within milliseconds, and with the raw `now` each one keyed its shared
// * build (chdash.NewSharedBuildKey) on its own window, so every card ran its own full build —
// * measured 06-10-2026, ~60 builds a minute for one viewer, four per poll contending for the
// * pod's 2-slot live gate. Floored, every request in the same 5-second bucket names the
// * identical window and joins one build. The dashboard's live cache key was already quantized
// * to the same step (dashboardCacheKeyParts), so the window now ends where its cache entry's
// * bucket does; it trails now by at most 5 s, inside the 5 s the live cache already serves.
func liveWindowBounds(minutes int, now time.Time) (time.Time, time.Time) {
	end := now.Truncate(cache.LiveWindowCacheTTL)
	return end.Add(-time.Duration(minutes) * time.Minute), end
}

// requestIsLiveWindow reports whether this request carries ?minutes= — parseLiveWindow's own
// recognition rule (its first line), re-read here rather than threaded through dashboardRange's
// return value. Every call site is reached only AFTER dashboardRange has already resolved (or
// rejected and aborted) the request's range, so this is a pure, side-effect-free classification of
// the SAME already-accepted query string, never a second validation pass and never a second
// BadRequest risk. Used to pass the Track A card arms (chListArm and its siblings) the SAME
// liveness the dashboard route itself passes into sharedBuildOrDirect — see chListArm's own doc
// comment for why the two must agree.
func requestIsLiveWindow(c *gin.Context) bool {
	return strings.TrimSpace(c.Query("minutes")) != ""
}
