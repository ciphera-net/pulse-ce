package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * Fleet overview: the batched read behind the "Your Sites" deck. One request
// * returns, for every site the caller can see, today's visitors (in the SITE's
// * timezone), a 7-day daily series, the visitors of those 7 days and of the 7
// * before them, install status and uptime status — replacing the frontend's
// * former per-site stats fan-out.

const overviewDays = 7

// overviewFetchDays is how many site-local days the read covers: the overview's own 7 and the 7 before them, for the
// cards' change against the previous 7 days (24-11-2026). Only the last overviewDays are returned as Daily.
const overviewFetchDays = overviewDays * 2

// * SiteOverviewDay is one site-local calendar day of the overview series.
type SiteOverviewDay struct {
	Date     string `json:"date"`
	Visitors int    `json:"visitors"`
}

// * SiteOverview is one site's entry in GET /sites/overview.
// * Today is the resolved current date in the site's timezone — the server owns
// * timezone resolution; clients print it and never compute their own range.
// * UptimeStatus is nil when the site has no enabled monitor.
// *
// * Visitors7d is the visitors of the 7 days in Daily, today included, and VisitorsPrev7d the same count for the 7
// * days before them. Each is the sum of its days: since 27-10-2026 a visitor is identified for ONE site-local day
// * (PUL-37, no visitor_id), so a person on two days is two visitors, and the sum IS the multi-day count the
// * dashboard shows for the same 7 days (measured equal on four sites, 23 and 24-11-2026). If an identity that spans
// * days ever returns, these two must become range counts, not sums.
type SiteOverview struct {
	SiteID         string            `json:"site_id"`
	Today          string            `json:"today"`
	VisitorsToday  int               `json:"visitors_today"`
	Daily          []SiteOverviewDay `json:"daily"`
	Visitors7d     int               `json:"visitors_7d"`
	VisitorsPrev7d int               `json:"visitors_prev_7d"`
	InstallStatus  string            `json:"install_status"`
	LastEventAt    *time.Time        `json:"last_event_at"`
	UptimeStatus   *string           `json:"uptime_status"`
}

// * siteLocation resolves a site's timezone with the same UTC fallback
// * ResolvePeriod uses — an unloadable zone must degrade, not error.
func siteLocation(tz string) *time.Location {
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		return time.UTC
	}
	return loc
}

// * buildSiteOverview assembles one site's entry. Pure — now is injected so
// * tests can pin date-line behavior. daily is keyed by YYYY-MM-DD and may hold
// * the fetch window's earlier days (overviewFetchDays); absent days zero-fill (a
// * day with no pageview is a genuine zero; transport failures never reach this
// * function).
func buildSiteOverview(site *database.Site, daily map[string]int, uptimeStatus *string, now time.Time) SiteOverview {
	local := now.In(siteLocation(site.Timezone))
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	days := make([]SiteOverviewDay, 0, overviewDays)
	week := 0
	for i := overviewDays - 1; i >= 0; i-- {
		key := today.AddDate(0, 0, -i).Format("2006-01-02")
		days = append(days, SiteOverviewDay{Date: key, Visitors: daily[key]})
		week += daily[key]
	}
	prev := 0
	for i := overviewFetchDays - 1; i >= overviewDays; i-- {
		prev += daily[today.AddDate(0, 0, -i).Format("2006-01-02")]
	}
	return SiteOverview{
		SiteID:         site.ID,
		Today:          today.Format("2006-01-02"),
		VisitorsToday:  days[overviewDays-1].Visitors,
		Daily:          days,
		Visitors7d:     week,
		VisitorsPrev7d: prev,
		InstallStatus:  site.DeriveInstallStatus(now),
		LastEventAt:    site.LastEventAt,
		UptimeStatus:   uptimeStatus,
	}
}

// * GetSitesOverviewHandler serves GET /sites/overview. Access is exactly the
// * set GET /sites returns (accessibleSitesForCaller — site-scoped roles
// * included); every batched query below is keyed on that ID set only, so this
// * endpoint can never widen access beyond the list itself.
func GetSitesOverviewHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		sites, ok := accessibleSitesForCaller(c, db)
		if !ok {
			return
		}

		overviews := make([]SiteOverview, 0, len(sites))
		if len(sites) == 0 {
			c.JSON(http.StatusOK, gin.H{"sites": overviews})
			return
		}

		// * Sites in different timezones legitimately disagree about "today":
		// * the fetch window spans min(local today)-13d … max(local today), and
		// * per-site assembly filters to each site's own 14 local days (its 7, and
		// * the 7 before them).
		now := time.Now()
		siteIDs := make([]string, 0, len(sites))
		var minDay, maxDay time.Time
		for _, s := range sites {
			siteIDs = append(siteIDs, s.ID)
			local := now.In(siteLocation(s.Timezone))
			day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
			if minDay.IsZero() || day.Before(minDay) {
				minDay = day
			}
			if maxDay.IsZero() || day.After(maxDay) {
				maxDay = day
			}
		}
		from := minDay.AddDate(0, 0, -(overviewFetchDays - 1)).Format("2006-01-02")
		to := maxDay.Format("2006-01-02")

		// PULSE-236 B5: the read router (chread_site_list.go) — each day the dashboard's exact
		// single-day count from ClickHouse when CH_READ_SITE_LIST is on (a ClickHouse error fails the
		// read; no Postgres fallback), raw Postgres events when it is off or the request is ineligible.
		ctx := chSiteListSurfaceCtx(c.Request.Context(), sites)
		dailyBySite, err := database.RouteRead(ctx,
			func(ctx context.Context) (map[string]map[string]int, error) {
				return db.GetDailyVisitorsBatch(ctx, siteIDs, from, to)
			},
			chSiteListArm(chReadRouter(), sites, now))
		if err != nil {
			slog.Error("failed to load overview daily stats", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load sites overview"})
			return
		}
		uptimeBySite, err := db.GetUptimeStatusBatch(c.Request.Context(), siteIDs)
		if err != nil {
			slog.Error("failed to load overview uptime status", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load sites overview"})
			return
		}

		for _, s := range sites {
			var uptime *string
			if status, found := uptimeBySite[s.ID]; found {
				statusCopy := status
				uptime = &statusCopy
			}
			overviews = append(overviews, buildSiteOverview(s, dailyBySite[s.ID], uptime, now))
		}
		c.JSON(http.StatusOK, gin.H{"sites": overviews})
	}
}
