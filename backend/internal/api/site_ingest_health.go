package api

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
)

// GET /sites/:id/ingest-health — the CUSTOMER's view of why events they expected
// to be counted were not.
//
// Design + the ruling that made it possible:
// an internal note §11b (Phase 2), §13 Q4
// ("may a site owner see why events were rejected?" — yes, three causes, in
// customer words).
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 THIS IS THE REDACTED SIBLING OF AN OPERATOR-ONLY SURFACE. READ THIS BEFORE
//    ADDING A FIELD.
// ══════════════════════════════════════════════════════════════════════════
// internal/api/admin_ingest_drops.go serves the same underlying table to
// Warden, and its header states the boundary: the `reason` slugs ARE the
// internal drop taxonomy, `quarantined` names a Cerberus outcome, and
// publishing them to a site owner is the disclosure the per-site quarantine
// STATS endpoint was found leaking on 28-08-2026. That ruling is unchanged.
// What was authorised on 14-09-2026 is narrower than the taxonomy: THREE
// causes, in words a customer already understands, and nothing else — no slug,
// no count, no day series, no reason the customer cannot act on.
//
// So this handler is not "the admin endpoint with permissions". It shares one
// database call and diverges immediately: the eight-reason vocabulary is
// collapsed through customerCauses into at most three published strings, and
// the five reasons that are the product WORKING CORRECTLY never appear at all.
//
// ⚠️ The guard that pins the admin handler off customer routes
// (TestAdminIngestDrops_IsMountedOnlyOnTheInternalAdminSurface) greps
// cmd/server/main.go for the string "AdminSiteIngestDropsHandler" and would
// pass unchanged if a customer handler called db.GetSiteIngestDrops directly —
// which is exactly what this file does. The guard that covers THIS file is
// TestIngestHealth_NeverLeaksTheInternalTaxonomy, which marshals a response
// built from all eight reasons and asserts no slug survives.
//
// 🔑 `rejected` IS NOT "any drop". Five of the eight reasons are Pulse doing
// its job: a page-rule exclusion the customer configured, traffic they marked
// as a test, a de-duplicated session, a per-session rate limit, a Cerberus
// quarantine. If those fed the boolean, every healthy site would report
// "rejected events" forever, and a row that is always on is a row people learn
// to skip. Only the three causes below mean something the customer can fix.

const ingestHealthWindowDays = 7

// 🔑 THE MAPPING ITSELF LIVES IN internal/ingestdrops, NOT HERE. This handler is
// one of two surfaces that publish it — the other is the Phase 2c producer that
// announces the same fact as a notification — and a second copy would let a
// card saying "your events were rejected" appear beside a tab saying nothing
// was. One definition, in the package that owns the reason vocabulary:
// ingestdrops.CustomerCauses.

// GetSiteIngestHealthHandler answers "were events of yours refused in the last
// seven days, and for which of three reasons".
//
// The window is the SITE's last seven calendar days, resolved server-side —
// GetSiteIngestDrops takes the site's timezone and cuts local midnights, so a
// DST day is 23 or 25 hours and the answer matches what the customer's own
// dashboard shows. The client is never asked to compute a range.
func GetSiteIngestHealthHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		days, err := db.GetSiteIngestDrops(c.Request.Context(), siteID, EffectiveSiteTimezone(site), ingestHealthWindowDays)
		if err != nil {
			// The slug taxonomy is operator vocabulary, so it must not reach the
			// customer even in an error string. The log carries the detail.
			slog.Error("failed to read ingest health", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read ingest health"})
			return
		}

		causes := ingestdrops.CustomerCauses(days)
		c.JSON(http.StatusOK, gin.H{
			"rejected_last_7d": len(causes) > 0,
			"causes":           causes,
		})
	}
}
