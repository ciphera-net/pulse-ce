//go:build !community

package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/inactivedeletion"
)

// AdminInactivityHandler answers GET /internal/admin/inactivity: the inactive-workspace rule (Terms 14.3) as the
// operator sees it on Warden's Inactivity page. Every workspace with its quiet, the days its warnings and deletion fall
// on (the ledger's once a warning has gone, else the days the job would use), its members' last use of Pulse and whose
// Ciphera ID account would go with it, the headline counts, and whether a kill switch stops the job now. Every date is
// computed by package inactivedeletion's own functions (inactivedeletion.BuildOverview), so the page cannot disagree
// with the job. Warden is the only caller.
//
// Read-only, and operator-only like everything under /internal/admin: workspace ids and names, account ids and times,
// never an address or a site's domain. Nothing is recorded, as for the team list.
func AdminInactivityHandler(src inactivedeletion.OverviewSource, flags features.Flags) gin.HandlerFunc {
	return func(c *gin.Context) {
		o, err := inactivedeletion.BuildOverview(c.Request.Context(), src, flags, time.Now())
		if err != nil {
			slog.Error("inactivity overview: could not read the rule's facts", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the inactivity overview could not be read"})
			return
		}
		c.JSON(http.StatusOK, o)
	}
}
