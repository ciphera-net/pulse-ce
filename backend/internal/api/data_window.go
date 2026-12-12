package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The view switcher's data window and "All time" (PULSE-20, 25-09-2026) ───
//
// GET /sites/:id/data-window tells the switcher, before anything is fetched, which
// days each page can answer for — so it can grey a row with no data and say "since"
// or "through" on a row that runs past the data. period=all ("All time") resolves to
// that same window, HERE, per request: the client never computes it (the server
// owns data- and timezone-sensitive computation), and the menu and the fetch read
// one answer, so they cannot disagree.

// PeriodAll is the view switcher's "All time". It is a MEMBER-only period: the share
// surface's allowlist (publicSharePeriods) and the public API's (publicPeriods) are
// closed sets that do not contain it. The share set stays fixed until the Sharing round
// (PUL-34 Phase 5) rules on what a customer's link may ask for; until D8 (21-10-2026) an
// unbounded, growing window was also what its range-differencing defence ruled out.
const PeriodAll = "all"

// DataWindowReader is the one query the data window needs; *database.Client has it.
type DataWindowReader interface {
	GetSiteDataWindows(ctx context.Context, site *database.Site, now time.Time) (database.SiteDataWindows, error)
}

// DataWindowCache is the Redis side (cache.DashboardCache implements it).
type DataWindowCache interface {
	GetDataWindows(ctx context.Context, key string) (database.SiteDataWindows, bool)
	SetDataWindows(ctx context.Context, key string, w database.SiteDataWindows)
}

var dataWindowCache DataWindowCache

// SetDataWindowCache wires the per-site cache at boot. Left unset (tests, a boot with
// no Redis) every lookup computes fresh — correct, only slower.
// ⚠️ Pass nothing rather than a nil *cache.DashboardCache: a typed nil wrapped in the
// interface is non-nil and would panic on the first call.
func SetDataWindowCache(c DataWindowCache) { dataWindowCache = c }

// dataWindowCacheKey keys on everything the window depends on: the site, its zone and
// retention (either change moves the floor), its visible import (a completed, failed or
// deleted import moves the dashboard's floor — sites.import_through changes in the same
// transaction), and the site-local and UTC day (either rolling over moves `through`), so an
// edit, an import or a midnight is never served stale.
func dataWindowCacheKey(site *database.Site, now time.Time) string {
	loc := database.SiteLocation(site)
	imported := "none"
	if site.ImportThrough != nil {
		imported = site.ImportThrough.Format("2006-01-02")
	}
	return fmt.Sprintf("%s:%s:%d:%s:%s:%s", site.ID, site.Timezone, site.DataRetentionMonths, imported,
		now.In(loc).Format("2006-01-02"), now.UTC().Format("2006-01-02"))
}

// siteDataWindows returns the site's data windows, from the cache when it has them.
func siteDataWindows(ctx context.Context, db DataWindowReader, site *database.Site, now time.Time) (database.SiteDataWindows, error) {
	key := dataWindowCacheKey(site, now)
	if dataWindowCache != nil {
		if w, ok := dataWindowCache.GetDataWindows(ctx, key); ok {
			return w, nil
		}
	}
	w, err := db.GetSiteDataWindows(ctx, site, now)
	if err != nil {
		return nil, err
	}
	if dataWindowCache != nil {
		dataWindowCache.SetDataWindows(ctx, key, w)
	}
	return w, nil
}

// allTimeBounds turns a surface's window into query instants in `loc`: the first day's
// midnight to the last day's final microsecond (see period.go on why a microsecond).
// A surface with NO data answers for today — a well-formed question whose true answer
// is "nothing here yet" — rather than refusing, so a new site's All time is an empty
// page, never an error.
func allTimeBounds(w *database.DayWindow, loc *time.Location, now time.Time) (time.Time, time.Time) {
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	start, end := today, today
	if w != nil {
		if s, err := time.ParseInLocation("2006-01-02", w.From, loc); err == nil {
			start = s
		}
		if t, err := time.ParseInLocation("2006-01-02", w.Through, loc); err == nil {
			end = t
		}
	}
	// AddDate, never Add(24h): a DST day is 23 or 25 hours long.
	return start, end.AddDate(0, 0, 1).Add(-time.Microsecond)
}

// memberRange resolves the window a MEMBER read answers for, and writes the error
// response itself (ok=false means the handler must return).
//
// Every member read goes through here, naming its surface, so period=all resolves to
// THAT page's data window and nothing else: the dashboard's All time starts at the
// events floor, Journeys' ends yesterday. Any other period, or explicit dates, is
// exactly parseDateRange — including its 366-day cap on explicit dates. All time is
// exempt from that cap by construction (it never passes through the explicit-dates
// branch), which is what keeps a site holding more than a year answerable from
// 30-03-2027 on.
//
// A failure to read the window is a 500, not a 400: the request was well-formed.
func memberRange(c *gin.Context, db DataWindowReader, site *database.Site, surface database.Surface, startStr, endStr, period string) (time.Time, time.Time, bool) {
	if period != PeriodAll {
		start, end, err := parseDateRange(startStr, endStr, site.Timezone, period)
		if err != nil {
			BadRequest(c, err.Error())
			return time.Time{}, time.Time{}, false
		}
		return start, end, true
	}
	now := time.Now()
	w, err := siteDataWindows(c.Request.Context(), db, site, now)
	if err != nil {
		slog.Error("failed to resolve the data window for period=all", "error", err, "siteID", site.ID, "surface", surface)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resolve the date range"})
		return time.Time{}, time.Time{}, false
	}
	start, end := allTimeBounds(w[surface], surfaceLocation(site, surface), now)
	return start, end, true
}

// dashboardRange is memberRange for the dashboard's per-card endpoints (the lists behind
// every card's pagination, Outbound's two lists, Campaigns, the filter suggestions): it
// also answers realtime mode's rolling window, ?minutes=N, with exactly the dashboard
// fan-out's rules (parseLiveWindow: 5..1440, never combined with dates or a period,
// refused on a public-scoped read) and exactly its bounds (liveWindowBounds).
//
// 🔴 Before 01-10-2026 (PULSE-192) these endpoints accepted only dates, so in realtime
// mode a card whose list overflowed one page fetched it for the CALENDAR DAY the live
// window falls in: a customer saw 510 visitors in the five-minute KPI rail and one
// referrer with 9,640 in the card below it. Invisible on small sites, where a
// five-minute list rarely overflows a page.
//
// Only the dashboard's card endpoints opt in. The export and the public surface also
// read SurfaceDashboard but answer calendar ranges only, so they keep memberRange.
func dashboardRange(c *gin.Context, db DataWindowReader, site *database.Site, startStr, endStr, period string) (time.Time, time.Time, bool) {
	minutes, isLive, ok := parseLiveWindow(c)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if isLive {
		start, end := liveWindowBounds(minutes, time.Now())
		return start, end, true
	}
	return memberRange(c, db, site, database.SurfaceDashboard, startStr, endStr, period)
}

// surfaceLocation is the calendar a surface's DAYS are in: Bunny's are UTC days, and
// Search Console's and Bing's are stored verbatim from the provider and parsed as UTC
// dates by gscDateRange; everything else is the site's own day.
func surfaceLocation(site *database.Site, surface database.Surface) *time.Location {
	switch surface {
	case database.SurfaceCDN, database.SurfaceSearch, database.SurfaceSearchBing:
		return time.UTC
	}
	return database.SiteLocation(site)
}

// GetSiteDataWindowHandler serves GET /sites/:id/data-window — members only
// (verifySiteOwnership: the share page greys by its fixed allowlist and needs none of
// this, and a site's history span is not public information).
func GetSiteDataWindowHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}
		w, err := siteDataWindows(c.Request.Context(), db, site, time.Now())
		if err != nil {
			slog.Error("failed to get site data window", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get the site's data window"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"surfaces": w})
	}
}
