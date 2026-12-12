//go:build !community

package api

import (
	"log/slog"
	"net/http"
	"strconv"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * maxIngestDropDays bounds the window a single call can ask for. 90 matches
// * INGEST_DROP_RETENTION_DAYS, so the largest answerable question is exactly
// * the largest question the data can answer — asking for 365 would silently
// * return 90 days of rows and read as "nothing happened before that".
const maxIngestDropDays = 90

// * defaultIngestDropDays is what a support person almost always wants: "has
// * this been happening, and since when", over the recent past.
const defaultIngestDropDays = 14

// AdminSiteIngestDropsHandler reports per-day counts of events refused at
// ingestion for one site.
//
// 🔑 THIS IS THE ANSWER TO THE MOST COMMON SUPPORT QUESTION THAT HAD NO
// INSTRUMENT. A site's `install_status` cannot distinguish "the script was
// never installed" from "events are arriving and being rejected" — both read as
// absence. This distinguishes them, per site, per reason, per day.
//
// 🔴 OPERATOR-ONLY, AND THAT IS A SECURITY BOUNDARY, NOT A CONVENIENCE. The
// `reason` slugs are the internal drop taxonomy; `quarantined` names a Cerberus
// outcome. Publishing them to a site owner is precisely the disclosure the
// per-site quarantine STATS endpoint was found leaking on 28-08-2026 while its
// sibling EVENTS endpoint correctly redacted the same fields. This handler is
// mounted ONLY under /internal/admin (Warden, behind INTERNAL_SECRET), and
// TestAdminIngestDrops_IsMountedOnlyOnTheInternalAdminSurface pins that.
//
// ⚠️ This sentence named TestAdminIngestDrops_IsNotMountedOnAnyCustomerRoute
// until 14-09-2026. No such test has ever existed — the name appeared only
// inside this comment, so anything that went looking for the guarantee found a
// phantom. Corrected to the test that is really there, and worth saying what
// that test does and does not do: it reads cmd/server/main.go as TEXT, asserts
// the string "AdminSiteIngestDropsHandler" appears on exactly one line, and
// checks that line starts with `internalAdmin.GET(`. It proves this handler has
// not moved. It cannot see a DIFFERENT handler reading the same table — and
// since 14-09-2026 one does: GetSiteIngestHealthHandler serves three redacted
// causes to a site owner (design §13 Q4). What guards THAT is a response-body
// test, TestIngestHealth_NeverLeaksTheInternalTaxonomy, because a
// route-registration check cannot see a disclosure.
//
// It is a READ, so it needs no step-up and writes no audit row — consistent
// with every other GET on that surface.
func AdminSiteIngestDropsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		days := defaultIngestDropDays
		if raw := c.Query("days"); raw != "" {
			n, err := strconv.Atoi(raw)
			// * Refuse an out-of-range window rather than clamping it. A clamp
			// * would answer a different question than the one asked and label
			// * the answer as if it were the one asked — the same class of
			// * quiet substitution as a silent top-N truncation.
			if err != nil || n < 1 || n > maxIngestDropDays {
				BadRequest(c, "days must be an integer between 1 and "+strconv.Itoa(maxIngestDropDays))
				return
			}
			days = n
		}

		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to load site for ingest drops", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}

		// * The SERVER resolves the timezone and the range, and the resolved
		// * days are echoed back as labels. A client computing its own range
		// * would disagree with the dashboard the customer is looking at — the
		// * same rule the public read API follows for `period=`.
		tz := EffectiveSiteTimezone(site)

		drops, err := db.GetSiteIngestDrops(c.Request.Context(), siteID, tz, days)
		if err != nil {
			slog.Error("failed to read site ingest drops", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read ingest drops"})
			return
		}

		// * `days` is absent, not zero-filled, for a day with no drops.
		// * "nothing was refused" and "we have no record for that day" are
		// * different answers to a support question and the caller must be able
		// * to tell them apart — the opposite choice from the dashboard charts,
		// * whose missingAsZero exists so a customer never sees a hole.
		var total int64
		for _, d := range drops {
			total += d.Total
		}

		c.JSON(http.StatusOK, gin.H{
			"site_id":  siteID,
			"timezone": tz,
			"days":     days,
			"total":    total,
			"buckets":  drops,
		})
	}
}
