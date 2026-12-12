//go:build !community

package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	billingpkg "github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Offers on the internal admin surface (Warden only): make, preview, list and withdraw a price agreed with one team
// (internal/billing/offer.go; plan an internal note).
//
// The two writes require X-Operator-Id, resolved BEFORE anything is written (GrantPlanHandler's rule): the org audit
// row is best-effort, so an actor that cannot be resolved would otherwise leave an offer with no author.
//
// 🔑 An offer is accepted through the normal checkout, so it is only made for a team WITHOUT a live subscription (free,
// on a grant, or canceled). A team that already pays at the list price is changed by a plan change, not an offer.

// OfferView is an offer as Warden and the team read it: each price with Belgian VAT (what a buyer who pays VAT pays)
// and without it (what a company with a valid EU VAT number, or a buyer outside the EU, pays).
type OfferView struct {
	ID         string                   `json:"id"`
	PlanID     string                   `json:"plan_id"`
	EventLimit int64                    `json:"event_limit"`
	Interval   string                   `json:"billing_interval"`
	First      billingpkg.CatalogPrice  `json:"first"`
	Renewal    billingpkg.CatalogPrice  `json:"renewal"`
	List       *billingpkg.CatalogPrice `json:"list"`
	// SiteLimit is the team's own site limit while it pays at this offer; null keeps the plan's (ruling D12).
	SiteLimit *int   `json:"site_limit"`
	AcceptBy  string `json:"accept_by"`
	Status    string `json:"status"`
	// Expired is an open offer whose last day to accept has passed: the team no longer sees it.
	Expired    bool       `json:"expired"`
	CreatedAt  time.Time  `json:"created_at"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
}

// AdminOfferView adds what only an operator reads: who made or withdrew it, and the payment that accepted it.
type AdminOfferView struct {
	OfferView
	CreatedBy         string     `json:"created_by"`
	WithdrawnBy       string     `json:"withdrawn_by,omitempty"`
	WithdrawnAt       *time.Time `json:"withdrawn_at,omitempty"`
	AcceptedPaymentID string     `json:"accepted_payment_id,omitempty"`
}

func catalogPrice(cents int64) billingpkg.CatalogPrice {
	return billingpkg.CatalogPrice{Price: cents, BusinessPrice: billingpkg.BusinessPriceCents(cents)}
}

func offerView(o *database.BillingOffer, now time.Time) OfferView {
	v := OfferView{
		ID:         o.ID,
		PlanID:     o.PlanID,
		EventLimit: o.EventLimit,
		Interval:   o.Interval,
		First:      catalogPrice(o.FirstPriceCents),
		Renewal:    catalogPrice(o.RenewalPriceCents),
		SiteLimit:  o.SiteLimit,
		AcceptBy:   o.AcceptBy.String(),
		Status:     o.Status,
		Expired:    o.Status == billingpkg.OfferStatusOpen && billingpkg.IsOfferExpired(o.AcceptBy, now),
		CreatedAt:  o.CreatedAt,
		AcceptedAt: o.AcceptedAt,
	}
	if o.ListPriceCents != nil {
		lp := catalogPrice(*o.ListPriceCents)
		v.List = &lp
	}
	return v
}

func adminOfferView(o *database.BillingOffer, now time.Time) AdminOfferView {
	return AdminOfferView{
		OfferView:         offerView(o, now),
		CreatedBy:         o.CreatedBy,
		WithdrawnBy:       o.WithdrawnBy,
		WithdrawnAt:       o.WithdrawnAt,
		AcceptedPaymentID: o.AcceptedPaymentID,
	}
}

// MakeOfferRequest is the body of POST /internal/admin/orgs/:id/offers and its preview. Prices are EUR cents with
// Belgian VAT included, the way the price list holds them.
type MakeOfferRequest struct {
	PlanID          string `json:"plan_id" binding:"required"`
	EventLimit      int64  `json:"event_limit" binding:"required"`
	Interval        string `json:"billing_interval" binding:"required"`
	FirstPriceCents int64  `json:"first_price_cents" binding:"required"`
	// RenewalPriceCents left out (0) is the list price: the offer lowers the first period only. A custom offer (a size
	// the price list does not hold, or a site limit) has no list price, so it must carry one.
	RenewalPriceCents int64 `json:"renewal_price_cents"`
	// SiteLimit left out keeps the plan's limit; a number above it is the team's own while it pays at this offer (D12).
	SiteLimit *int `json:"site_limit"`
	// AcceptBy is the last day the team can accept, inclusive, "YYYY-MM-DD".
	AcceptBy billingstate.ChargeDate `json:"accept_by" binding:"required"`
}

// InvoicePreview is the invoice a buyer who pays VAT would get for one price: the list line and the discount line, net
// of VAT, with the VAT and the total Odoo would compute. Nil where the price is the list price (an ordinary line).
type InvoicePreview struct {
	ListNetCents     int64 `json:"list_net_cents"`
	DiscountNetCents int64 `json:"discount_net_cents"`
	VATCents         int64 `json:"vat_cents"`
	TotalCents       int64 `json:"total_cents"`
}

// validateOffer checks a request against the price list and the team's state, and returns the offer to store. A
// refusal has already been answered on c.
func validateOffer(c *gin.Context, db *database.Client, cfg *config.Config, orgID string, req MakeOfferRequest, now time.Time) (*database.BillingOffer, bool) {
	if _, ok := AllowlistString(req.PlanID, "plan_id", AllowedBillingPlanID); !ok {
		BadRequest(c, "plan_id is not a plan Pulse knows")
		return nil, false
	}
	if _, ok := AllowlistString(req.Interval, "billing_interval", AllowedBillingInterval); !ok {
		BadRequest(c, "billing_interval must be one of: month, year")
		return nil, false
	}
	if !billingpkg.IsPricedPlan(req.PlanID) {
		BadRequest(c, "an offer is made on a plan the price list sells: business")
		return nil, false
	}
	if req.EventLimit < 1 || req.EventLimit > billingpkg.OfferEventLimitMax {
		BadRequest(c, fmt.Sprintf("event_limit must be between 1 and %d events a month", billingpkg.OfferEventLimitMax))
		return nil, false
	}
	var siteLimit *int
	if req.SiteLimit != nil {
		planSites := plans.SiteLimit(req.PlanID)
		if *req.SiteLimit <= planSites || *req.SiteLimit > billingpkg.OfferSiteLimitMax {
			BadRequest(c, fmt.Sprintf("site_limit must be more than the plan's %d sites and at most %d; leave it out to keep the plan's",
				planSites, billingpkg.OfferSiteLimitMax))
			return nil, false
		}
		v := *req.SiteLimit
		siteLimit = &v
	}
	oss := cfg != nil && cfg.VATOSSDestinationRates
	// A custom offer is a size the price list does not hold, or a site limit above the plan's (step 7; rulings D11 and
	// D12, 03-12-2026). No list price describes it, so its renewal price stands in for one: typed, one exact invoice line
	// (each renewal is invoiced as one), and the first price the same or lower, drawn as the renewal price minus a
	// discount. Any other offer lowers a list price, as before.
	list, onList := billingpkg.GetPriceCentsOK(req.PlanID, req.EventLimit, req.Interval)
	var listPtr *int64
	if !onList || siteLimit != nil {
		if req.RenewalPriceCents <= 0 {
			BadRequest(c, "the renewal price is needed: no list price describes this offer (a size the price list does not hold, or more sites than the plan)")
			return nil, false
		}
		if err := billingpkg.CheckOneLinePrice(req.RenewalPriceCents, oss); err != nil {
			BadRequest(c, "the renewal price: "+err.Error())
			return nil, false
		}
		if req.FirstPriceCents > req.RenewalPriceCents {
			BadRequest(c, "the first price is more than the renewal price; the first period can only cost the same or less")
			return nil, false
		}
		if err := billingpkg.CheckOfferPrice(req.RenewalPriceCents, req.FirstPriceCents, oss); err != nil {
			BadRequest(c, "the first price: "+err.Error())
			return nil, false
		}
	} else {
		if req.RenewalPriceCents == 0 {
			req.RenewalPriceCents = list
		}
		for _, p := range []struct {
			name  string
			cents int64
		}{{"first price", req.FirstPriceCents}, {"renewal price", req.RenewalPriceCents}} {
			if err := billingpkg.CheckOfferPrice(list, p.cents, oss); err != nil {
				BadRequest(c, "the "+p.name+": "+err.Error())
				return nil, false
			}
		}
		if req.FirstPriceCents == list && req.RenewalPriceCents == list {
			BadRequest(c, "both prices are the list price; an offer must lower at least one of them")
			return nil, false
		}
		listCopy := list
		listPtr = &listCopy
	}
	if req.AcceptBy.IsZero() {
		BadRequest(c, "accept_by must be a calendar date, YYYY-MM-DD")
		return nil, false
	}
	if billingpkg.IsOfferExpired(req.AcceptBy, now) {
		BadRequest(c, "accept_by has already passed")
		return nil, false
	}
	latest := billingpkg.ChargeDateFromTime(now.UTC().AddDate(0, 0, billingpkg.OfferAcceptMaxDays))
	if req.AcceptBy.StartOfDayUTC().After(latest.StartOfDayUTC()) {
		BadRequest(c, "accept_by may be at most a year ahead")
		return nil, false
	}

	ob, err := db.GetOrganizationBilling(c.Request.Context(), orgID)
	if err != nil {
		slog.Error("offer: read billing failed", "error", err, "orgID", orgID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the team's billing"})
		return nil, false
	}
	if ob != nil && ob.BillingSubscriptionID != "" && billingpkg.IsSubscribed(ob.SubscriptionStatus) {
		c.JSON(http.StatusConflict, gin.H{
			"error": "This team pays through a live subscription. An offer is accepted at checkout, which needs that subscription ended first.",
			"code":  "team_subscribed",
		})
		return nil, false
	}
	return &database.BillingOffer{
		OrganizationID:    orgID,
		PlanID:            req.PlanID,
		EventLimit:        req.EventLimit,
		Interval:          req.Interval,
		FirstPriceCents:   req.FirstPriceCents,
		RenewalPriceCents: req.RenewalPriceCents,
		ListPriceCents:    listPtr,
		SiteLimit:         siteLimit,
		AcceptBy:          req.AcceptBy,
	}, true
}

// invoicePreview draws one price's invoice for a buyer who pays Belgian VAT, against the offer's reference price (the
// list price, or a custom offer's renewal price: database.BillingOffer.InvoiceReferenceCents).
func invoicePreview(reference, price int64) *InvoicePreview {
	s, ok := billingpkg.DiscountLines(reference, price, billingpkg.VATDomestic, "BE", false)
	if !ok {
		return nil
	}
	return &InvoicePreview{ListNetCents: s.ListNetCents, DiscountNetCents: s.DiscountNetCents, VATCents: s.VATCents,
		TotalCents: s.NetCents + s.VATCents}
}

// AdminPreviewOfferHandler answers POST /internal/admin/orgs/:id/offers/preview: the same checks as making the offer,
// and what it would cost each VAT case and invoice, without storing anything.
func AdminPreviewOfferHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		var req MakeOfferRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		now := time.Now()
		o, ok := validateOffer(c, db, cfg, orgID, req, now)
		if !ok {
			return
		}
		o.Status = billingpkg.OfferStatusOpen
		o.CreatedAt = now
		c.JSON(http.StatusOK, gin.H{
			"offer":           offerView(o, now),
			"invoice_first":   invoicePreview(o.InvoiceReferenceCents(), o.FirstPriceCents),
			"invoice_renewal": invoicePreview(o.InvoiceReferenceCents(), o.RenewalPriceCents),
		})
	}
}

// AdminMakeOfferHandler answers POST /internal/admin/orgs/:id/offers: store an open offer for the team.
func AdminMakeOfferHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		var req MakeOfferRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		actorID, ok := adminActor(c)
		if !ok {
			return
		}
		now := time.Now()
		o, ok := validateOffer(c, db, cfg, orgID, req, now)
		if !ok {
			return
		}
		o.CreatedBy = actorID
		stored, err := db.CreateBillingOffer(c.Request.Context(), *o)
		if errors.Is(err, database.ErrOfferAlreadyOpen) {
			c.JSON(http.StatusConflict, gin.H{"error": "This team already has an open offer. Withdraw it first.", "code": "offer_open"})
			return
		}
		if err != nil {
			slog.Error("offer: create failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to make the offer"})
			return
		}
		payload := map[string]interface{}{
			"offer_id":            stored.ID,
			"plan_id":             stored.PlanID,
			"event_limit":         stored.EventLimit,
			"billing_interval":    stored.Interval,
			"first_price_cents":   stored.FirstPriceCents,
			"renewal_price_cents": stored.RenewalPriceCents,
			"list_price_cents":    stored.ListPriceCents,
			"site_limit":          stored.SiteLimit,
			"accept_by":           stored.AcceptBy,
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgID, &actorID, nil, "admin_offer_made", "billing_offer", payload); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "admin_offer_made", "orgID", orgID)
		}
		announceOfferMade(c.Request.Context(), db, stored)
		c.JSON(http.StatusCreated, gin.H{"offer": adminOfferView(stored, now)})
	}
}

// AdminListOffersHandler answers GET /internal/admin/orgs/:id/offers: every offer made to the team, newest first, and
// the one its current subscription was created at, if any.
func AdminListOffersHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		offers, err := db.ListBillingOffers(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("offer: list failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list offers"})
			return
		}
		ob, err := db.GetOrganizationBilling(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("offer: read billing failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the team's billing"})
			return
		}
		now := time.Now()
		views := make([]AdminOfferView, 0, len(offers))
		for i := range offers {
			views = append(views, adminOfferView(&offers[i], now))
		}
		var agreed interface{}
		if ob != nil && ob.AgreedOfferID != "" {
			agreed = ob.AgreedOfferID
		}
		c.JSON(http.StatusOK, gin.H{"offers": views, "agreed_offer_id": agreed})
	}
}

// AdminWithdrawOfferHandler answers POST /internal/admin/orgs/:id/offers/:offerId/withdraw.
func AdminWithdrawOfferHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		offerID := strings.TrimSpace(c.Param("offerId"))
		if _, err := uuid.Parse(offerID); err != nil {
			BadRequest(c, "offerId must be a valid UUID")
			return
		}
		actorID, ok := adminActor(c)
		if !ok {
			return
		}
		done, err := db.WithdrawBillingOffer(c.Request.Context(), orgID, offerID, actorID)
		if err != nil {
			slog.Error("offer: withdraw failed", "error", err, "orgID", orgID, "offerID", offerID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to withdraw the offer"})
			return
		}
		if !done {
			c.JSON(http.StatusConflict, gin.H{"error": "This offer is not open: it was accepted or withdrawn already, or is not this team's.", "code": "offer_not_open"})
			return
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgID, &actorID, nil, "admin_offer_withdrawn", "billing_offer",
			map[string]interface{}{"offer_id": offerID}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "admin_offer_withdrawn", "orgID", orgID)
		}
		c.JSON(http.StatusOK, gin.H{"status": "withdrawn"})
	}
}

// GetBillingOfferHandler answers GET /api/billing/offer: the team's open offer while it can still be accepted, else
// null. The billing page shows it and starts the checkout from it.
func GetBillingOfferHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		o, err := db.GetOpenBillingOffer(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("offer: read open offer failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the offer"})
			return
		}
		now := time.Now()
		if o == nil || billingpkg.IsOfferExpired(o.AcceptBy, now) {
			c.JSON(http.StatusOK, gin.H{"offer": nil})
			return
		}
		c.JSON(http.StatusOK, gin.H{"offer": offerView(o, now)})
	}
}
