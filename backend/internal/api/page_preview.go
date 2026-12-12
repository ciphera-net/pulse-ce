package api

import (
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// The site's page picture (the scroll-depth card's capture), split from performance.go on 07-12-2026: the page speed
// checks are part of the paid editions (Community Edition plan, D12), the picture is not (D15), so it is served by
// every build, under both of the performance prefixes the dashboard calls.

// * PerformanceRoutePrefixes are the URL prefixes the performance endpoints are
// * served under.
// *
// * 🔴 THERE ARE TWO, DELIBERATELY AND TEMPORARILY. "PageSpeed" was renamed to
// * "Performance" (the old name was Google's — PageSpeed Insights — and this
// * instrument stopped calling Google's API at the 14-08-2026 cutover). The
// * frontend and the backend deploy separately, so serving only the new prefix
// * would 404 every check for anyone still holding the old bundle, and serving
// * only the old one would 404 the new bundle. Expand, then contract.
// *
// * ⚠️ THE OLD PREFIX MAY ONLY BE REMOVED once the frontend release that calls
// * /performance is in production. TestPerformanceRoutesStillServeTheOldPrefix
// * exists to make that removal a deliberate act rather than a tidy-up.
var PerformanceRoutePrefixes = []string{
	"/sites/:id/performance",
	"/sites/:id/pagespeed",
}

// * GetPagePreviewHandler returns the newest full-page capture for a site —
// * the dashboard's scroll-depth card renders it as stacked depth sheets.
// * Member-strict (verifySiteOwnership) on the authenticated surface.
func GetPagePreviewHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		servePagePreview(c, db, siteID)
	}
}

// PublicPagePreviewHandler is the anonymous twin, added 02-09-2026 so the
// share surface's scroll-depth card matches the authed one (the /demo
// catch-up, an internal note).
//
// The disclosure question was asked and answered: the capture is a screenshot
// of the SITE'S OWN public page — the thing anybody can see by visiting the
// domain — taken by our runner. It contains zero visitor data; the caller class check is the same
// is_public gate as /dashboard (verifySiteAccess 404s private sites without
// confirming they exist). Performance imagery beyond this one capture — runs,
// scores, screenshots history — stays member-only.
func PublicPagePreviewHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteAccess(c, db, siteID) == nil {
			return
		}
		servePagePreview(c, db, siteID)
	}
}

func servePagePreview(c *gin.Context, db *database.Client, siteID string) {
	preview, err := db.GetLatestPagePreview(c.Request.Context(), siteID)
	if err != nil {
		slog.Error("failed to get page preview", "error", err, "siteID", siteID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get page preview"})
		return
	}
	if preview == nil {
		// * Absence is a state (no ok check carries a capture yet — e.g.
		// * Performance disabled, or no check since this shipped). The card
		// * renders its fallback; 404 keeps that distinct from an outage.
		c.JSON(http.StatusNotFound, gin.H{"error": "no page preview available"})
		return
	}
	c.JSON(http.StatusOK, preview)
}
