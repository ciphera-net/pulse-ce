//go:build !community

package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billingoverview"
	"github.com/ciphera/pulse-backend/internal/config"
)

// AdminBillingHandler answers GET /internal/admin/billing: Pulse's billing as the operator sees it on Warden's Billing
// page (30-11-2026). How much came in this UTC month and last (payments without VAT, less refunds and chargebacks),
// every paying team with its plan, size, interval, price and next charge, the teams whose payment failed or whose
// renewal is overdue, the cancellations and plan changes on their way, every grant with its end, and the money going
// back this month. Every rule is billing's own, applied by billingoverview.BuildOverview, so the page cannot disagree
// with billing. Warden is the only caller.
//
// Read-only, and operator-only like everything under /internal/admin: team ids and names, plan ids, amounts, days and
// Mollie payment ids, never an address or a VAT number. Nothing is recorded, as for the team list.
func AdminBillingHandler(src billingoverview.Source, cfg *config.Config) gin.HandlerFunc {
	rules := billingoverview.Rules{DunningDays: cfg.BillingDunningDays, OSSDestinationRates: cfg.VATOSSDestinationRates}
	return func(c *gin.Context) {
		o, err := billingoverview.BuildOverview(c.Request.Context(), src, rules, time.Now())
		if err != nil {
			slog.Error("billing overview: could not read billing", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the billing overview could not be read"})
			return
		}
		c.JSON(http.StatusOK, o)
	}
}
