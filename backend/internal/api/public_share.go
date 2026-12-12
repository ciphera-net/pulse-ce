package api

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The public share surface serves the real dashboard's pages, page by page (PUL-34).
//
// Design: an internal note Rulings, in
// an internal note §2: D5 (every aggregate page may be
// shared), D6 (the demo is a site with synthetic data), D9 (the demo behaves exactly like the product),
// D10 (each share link serves the pages its owner picked; existing links keep the dashboard).
//
// What did not change, and must not: the caller class is a property of the GROUP
// (NewPublicShareGroup marks it), and a route only reaches a site through the gate below. A route
// registered on the public group without the gate finds no admitted site, and verifySiteOwnership and
// verifySiteAccess refuse it (fail closed). See public_surface.go for the 16-08-2026 measurement that
// made the surface a group: one filter on an anonymous route reconstructed one visitor's session.

// Share pages: the names a site's share_pages column holds and a public route declares.
const (
	SharePageDashboard   = "dashboard"
	SharePagePages       = "pages"
	SharePageJourneys    = "journeys"
	SharePageFunnels     = "funnels"
	SharePagePerformance = "performance"
	SharePageUptime      = "uptime"
	SharePageSearch      = "search"
	SharePageCDN         = "cdn"
	// SharePageAny is for the reads every shared page needs (the site record, its data window). A public
	// site admits it whichever pages it shares.
	SharePageAny = "*"
)

// AllSharePages is every page a share link may serve. Visitors (one row per person) and every settings,
// team, billing, import, export or report surface are absent on purpose: no route names them.
var AllSharePages = []string{
	SharePageDashboard, SharePagePages, SharePageJourneys, SharePageFunnels,
	SharePagePerformance, SharePageUptime, SharePageSearch, SharePageCDN,
}

// PublicShareRoute is one GET route of the public share surface, the page it belongs to, and who may be
// served it.
//
// DemoOnly routes serve the demo site and nothing else. Every route a customer's share link has never
// served is DemoOnly in Phase 1 (design §4): a customer's link keeps serving exactly the five endpoints it
// always did, with the public-scoped rules, until the Sharing options round (D10) decides each page's
// behaviour on real visitors' data. The 16-08-2026 leak came through exactly such endpoints (journeys,
// cities, screen resolutions), so widening a customer's link is a deliberate edit to this flag, per page.
type PublicShareRoute struct {
	Path     string
	Page     string
	DemoOnly bool
	Handler  gin.HandlerFunc
}

// ShareRoute builds a route a customer's share link may be served, for the pages its owner shares.
func ShareRoute(path, page string, handler gin.HandlerFunc) PublicShareRoute {
	return PublicShareRoute{Path: path, Page: page, Handler: handler}
}

// DemoRoute builds a route only the demo site is served.
func DemoRoute(path, page string, handler gin.HandlerFunc) PublicShareRoute {
	return PublicShareRoute{Path: path, Page: page, DemoOnly: true, Handler: handler}
}

const (
	publicShareSiteKey       = "pulse.public_share_site"
	publicFullFidelityKey    = "pulse.public_full_fidelity"
	publicSharePageNotShared = "This page is not shared"
)

// PublicShareGate admits a request on the public share surface to one site and one page, or answers it.
//
// It loads the site named by :id and requires, in order: the site exists (404); it is public or the demo
// site (403, as the share surface always answered a private site); a password-protected site carries a
// valid share-session cookie (401, is_protected); the route is served to the site (a DemoOnly route to the
// demo site only) and its page is one the site shares, unless the site is the demo (404: a page its owner
// did not share does not exist to the public). It then records the
// admitted site for the access helpers, and whether the read is full-fidelity:
//
//   - the demo site: yes. Its data is synthetic (D6), so it is served exactly as a member sees it (D9):
//     filters, any range, every interval, any row limit. 🔴 Which is why is_demo must never be set on a site
//     with real visitors.
//   - every other public site: no. The public-scoped rules in public_surface.go apply
//     as they always have.
func PublicShareGate(db SiteAccessStore, page string, demoOnly bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			c.Abort()
			return
		}
		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("public share gate: failed to get site", "error", err, "siteID", siteID)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil || site.DeletedAt != nil {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}
		if !site.IsPublic && !site.IsDemo {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}
		if site.HasPassword && !(jwtSecretForAccess != "" && validateShareSessionCookie(c, jwtSecretForAccess, siteID)) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "Invalid or missing password", "is_protected": true})
			return
		}
		if !site.IsDemo && (demoOnly || (page != SharePageAny && !slices.Contains(site.SharePages, page))) {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": publicSharePageNotShared})
			return
		}
		c.Set(publicShareSiteKey, site)
		c.Set(publicFullFidelityKey, site.IsDemo)
		// Membership stays false for every public read: the full-fidelity decision is its own key, so no
		// code that asks "was this caller a member" is ever told yes for an anonymous request.
		markSiteMember(c, false)
		c.Next()
	}
}

// publicShareSite returns the site the gate admitted for this request, if it is the site the handler asks
// for. On the public surface the access helpers call it INSTEAD of their member checks; on any other
// request it is never consulted. A public route that skipped the gate gets 403 here (fail closed).
func publicShareSite(c *gin.Context, siteID string) *database.Site {
	v, ok := c.Get(publicShareSiteKey)
	site, _ := v.(*database.Site)
	if !ok || site == nil || site.ID != siteID {
		c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
		return nil
	}
	return site
}

// isPublicFullFidelity reports whether the gate admitted this request to the demo site, whose public
// reads are served exactly as a member's.
func isPublicFullFidelity(c *gin.Context) bool {
	if !IsPublicSurface(c) {
		return false
	}
	v, ok := c.Get(publicFullFidelityKey)
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

// PublicSiteView is the site record a public page reads: what the dashboard needs to draw a site
// (name, domain, timezone, which data the site collects), and nothing that configures it (excluded paths,
// page rules, query-parameter allowlist, password, honeypot, retention and identity settings).
type PublicSiteView struct {
	ID                      string     `json:"id"`
	Domain                  string     `json:"domain"`
	DisplayDomain           string     `json:"display_domain"`
	Name                    string     `json:"name"`
	Timezone                string     `json:"timezone"`
	IsPublic                bool       `json:"is_public"`
	IsDemo                  bool       `json:"is_demo"`
	SharePages              []string   `json:"share_pages"`
	CollectPagePaths        bool       `json:"collect_page_paths"`
	CollectReferrers        bool       `json:"collect_referrers"`
	CollectDeviceInfo       bool       `json:"collect_device_info"`
	CollectGeoData          string     `json:"collect_geo_data"`
	CollectScreenResolution bool       `json:"collect_screen_resolution"`
	CollectAudienceData     bool       `json:"collect_audience_data"`
	HideUnknownLocations    bool       `json:"hide_unknown_locations"`
	ShowReferrerDomains     bool       `json:"show_referrer_domains"`
	UptimeEnabled           bool       `json:"uptime_enabled"`
	FirstEventAt            *time.Time `json:"first_event_at"`
	LastEventAt             *time.Time `json:"last_event_at"`
	CreatedAt               time.Time  `json:"created_at"`
}

// NewPublicSiteView builds the public view of a site. A demo site lists every page as shared.
func NewPublicSiteView(s *database.Site) PublicSiteView {
	pages := s.SharePages
	if s.IsDemo {
		pages = AllSharePages
	}
	return PublicSiteView{
		ID: s.ID, Domain: s.Domain, DisplayDomain: s.DisplayDomain, Name: s.Name, Timezone: s.Timezone,
		IsPublic: s.IsPublic, IsDemo: s.IsDemo, SharePages: pages,
		CollectPagePaths: s.CollectPagePaths, CollectReferrers: s.CollectReferrers,
		CollectDeviceInfo: s.CollectDeviceInfo, CollectGeoData: s.CollectGeoData,
		CollectScreenResolution: s.CollectScreenResolution, CollectAudienceData: s.CollectAudienceData,
		HideUnknownLocations: s.HideUnknownLocations, ShowReferrerDomains: s.ShowReferrerDomains,
		UptimeEnabled: s.UptimeEnabled, FirstEventAt: s.FirstEventAt, LastEventAt: s.LastEventAt,
		CreatedAt: s.CreatedAt,
	}
}

// PublicSiteHandler answers GET /public/sites/:id with the admitted site's public view.
func PublicSiteHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID := c.Param("id")
		site := publicShareSite(c, siteID)
		if site == nil {
			return
		}
		c.JSON(http.StatusOK, NewPublicSiteView(site))
	}
}

// PublicDemoSiteStore is the one read the demo endpoint needs; *database.Client has it. (DemoSiteStore, in
// demo_site_readonly.go, is the write fence's question, not this one.)
type PublicDemoSiteStore interface {
	GetDemoSite(ctx context.Context) (*database.Site, error)
}

// PublicDemoSiteHandler answers GET /demo on the public group with the demo site's public view (PUL-34 E12), so a
// page learns which site is the demo, and what to draw from it, from the server instead of carrying the id in its
// bundle. The body is exactly what GET /public/sites/:id answers for that site (NewPublicSiteView), id included.
//
// It is registered directly on the public group (cmd/server/main.go), not through the route list: the gate that
// fronts every listed route reads a :id, and this route has none. So the gate's checks are made here, for the one site
// this route can name, and the answer to every one of them is the same 404, "No demo site":
//
//   - there is no demo site (none provisioned, or soft-deleted: GetDemoSite does not return one);
//   - the row the store returned is not the demo site, or is soft-deleted (a store that returns anything else must not
//     turn this route into a way to read another site's view);
//   - the demo site has a password. The gate would ask for the share cookie (401); this route has no way to take one,
//     and a demo that asks for a password is not one an anonymous visitor can be shown.
//
// A store error is a 500 whose body does not carry the error.
func PublicDemoSiteHandler(store PublicDemoSiteStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		site, err := store.GetDemoSite(c.Request.Context())
		if err != nil {
			slog.Error("public demo: failed to get the demo site", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get demo site"})
			return
		}
		if site == nil || !site.IsDemo || site.DeletedAt != nil || site.HasPassword {
			c.JSON(http.StatusNotFound, gin.H{"error": "No demo site"})
			return
		}
		c.JSON(http.StatusOK, NewPublicSiteView(site))
	}
}
