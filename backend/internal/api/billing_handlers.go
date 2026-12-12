//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/odoosync"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/storage"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// errHandled is a sentinel returned from inside a WithBillingLock callback to
// signal that the callback already wrote the HTTP response (with its own status
// code) and the outer handler must not write a generic 500. It is never surfaced
// to the client.
var errHandled = fmt.Errorf("billing: response already written")

// freePlanID is the plan an org falls back to once its subscription ends. It is
// the entitlement source read by the usage checker and site-limit logic. Aliased
// to the shared billing constant so the handlers and the lifecycle worker agree.
const freePlanID = billing.FreePlanID

// isMollieAlreadyCanceled reports whether a Mollie CancelSubscription error means
// the subscription was already gone (canceled/completed/not found) — in which
// case the local cancel should proceed rather than abort. Delegates to the shared
// billing helper so the tolerance rule lives in one place.
func isMollieAlreadyCanceled(err error) bool {
	return billing.IsAlreadyCanceled(err)
}

// isMollieNotFound reports whether a Mollie GetPayment error means the payment
// does not exist (a 404 — test residue or not ours). Such webhooks are acked 200;
// any other error is treated as transient and asks Mollie to retry.
func isMollieNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") || strings.Contains(msg, "not found") || strings.Contains(msg, "no payment exists")
}

// ---------- Checkout ----------

// CheckoutRequest is the body for POST /api/billing/checkout.
//
// It has no billing email field (rulings R138, R141, 07-12-2026): the billing email is removed, and the invoice, the
// credit note and the failed-payment email go to the team's owner by user id. A dashboard loaded before the change
// still sends the key; the JSON decoder drops a key the struct does not name, so it is ignored, never refused.
type CheckoutRequest struct {
	PlanID       string `json:"plan_id" binding:"required"`
	Interval     string `json:"interval" binding:"required"`
	Limit        int64  `json:"limit" binding:"required"`
	Country      string `json:"country" binding:"required"`
	VatID        string `json:"vat_id"`
	Method       string `json:"method"`
	BusinessName string `json:"business_name" binding:"required"`
	Address      string `json:"address" binding:"required"`
	City         string `json:"city" binding:"required"`
	PostalCode   string `json:"postal_code" binding:"required"`
	// ReturnTo names WHICH surface started this checkout, so Mollie sends the
	// customer back where they came from (ruled E1, 25-08-2026): a returning
	// customer changing plans through /switch must never be funneled through
	// the first-run onboarding completion screen. An ENUM, never a URL — the
	// server owns the redirect targets, so an open redirect is unrepresentable.
	// "" and "setup" mean the onboarding wizard (the historical behaviour);
	// "switch" returns to /switch's own confirmation step; "billing" to Settings → Billing, where an offer is accepted.
	ReturnTo string `json:"return_to"`
	// OfferID accepts an offer made to this team (billing_offers, migration 286): the first payment charges the offer's
	// first price instead of the list price, and the subscription is created at its renewal price. plan_id, interval
	// and limit must be the offer's.
	OfferID string `json:"offer_id"`
}

// checkoutReturnURLs maps a CheckoutRequest.ReturnTo surface to its redirect
// and cancel URLs. Unknown values fall back to the wizard rather than erroring:
// the field is a presentation concern and must never block a payment.
//
// 🔑 THE CANCEL URL CARRIES THE CHOICE BACK. Going to Mollie is a full document
// navigation, so the React app unmounts and every unsaved answer dies with it;
// the cancel URL used to be a bare "?canceled=true", so somebody who thought
// better of it at the payment screen came back to an empty form and had to pick
// their plan, interval and traffic tier again (finding #18).
//
// Only the plan choice needs to travel. The six billing fields are already
// persisted by UpdateBillingProfile BEFORE this is called, so the page reads
// them back from the subscription rather than round-tripping them through a
// URL — which is also why none of them appears here.
//
// ⚠️ Safe to echo: plan and interval are closed enums already validated by
// AllowlistString, and limit is already range-checked, so nothing here can
// introduce a host or a path. Only the query string changes.
func checkoutReturnURLs(frontendURL, returnTo, planID, interval string, limit int64) (redirectURL, cancelURL string) {
	choice := url.Values{
		"plan":     {planID},
		"interval": {interval},
		"limit":    {strconv.FormatInt(limit, 10)},
	}
	cancelParams := url.Values{
		"canceled": {"true"},
		"plan":     choice["plan"],
		"interval": choice["interval"],
		"limit":    choice["limit"],
	}.Encode()
	if returnTo == "switch" {
		return frontendURL + "/switch?from=checkout", frontendURL + "/switch?" + cancelParams
	}
	if returnTo == "billing" {
		return frontendURL + "/settings/organization/billing?from=checkout", frontendURL + "/settings/organization/billing?canceled=true"
	}
	// from=checkout lets the destination distinguish "returned from a payment
	// attempt" (must confirm before celebrating) from an ordinary visit. The
	// setup's return carries the plan choice too (07-12-2026, the setup's payment
	// return, R132): the page names the plan while the payment confirms, and its
	// "Try again" reopens the plan sheet with the same plan, interval and tier.
	return frontendURL + "/setup/done?from=checkout&" + choice.Encode(), frontendURL + "/setup/plan?" + cancelParams
}

// validateCheckoutInput enforces the input length caps on a checkout or
// settings-style billing payload. Returns an error message for BadRequest, or "".
func validateCheckoutInput(businessName, address, city, postalCode, vatID string) string {
	if msg := MaxLength(businessName, MaxBusinessNameLen, "business_name"); msg != "" {
		return msg
	}
	if msg := MaxLength(address, MaxAddressLen, "address"); msg != "" {
		return msg
	}
	if msg := MaxLength(city, MaxCityLen, "city"); msg != "" {
		return msg
	}
	if msg := MaxLength(postalCode, MaxPostalCodeLen, "postal_code"); msg != "" {
		return msg
	}
	if msg := MaxLength(vatID, MaxVatIDLen, "vat_id"); msg != "" {
		return msg
	}
	return ""
}

// validateSettingsCaps enforces the input length caps on a partial settings PATCH
// (only the fields the caller actually provided). Returns a BadRequest message or "".
func validateSettingsCaps(req *UpdateBillingSettingsRequest) string {
	if req.BusinessName != nil {
		if msg := MaxLength(strings.TrimSpace(*req.BusinessName), MaxBusinessNameLen, "business_name"); msg != "" {
			return msg
		}
	}
	if req.Address != nil {
		if msg := MaxLength(strings.TrimSpace(*req.Address), MaxAddressLen, "address"); msg != "" {
			return msg
		}
	}
	if req.City != nil {
		if msg := MaxLength(strings.TrimSpace(*req.City), MaxCityLen, "city"); msg != "" {
			return msg
		}
	}
	if req.PostalCode != nil {
		if msg := MaxLength(strings.TrimSpace(*req.PostalCode), MaxPostalCodeLen, "postal_code"); msg != "" {
			return msg
		}
	}
	if req.VatID != nil {
		if msg := MaxLength(strings.TrimSpace(*req.VatID), MaxVatIDLen, "vat_id"); msg != "" {
			return msg
		}
	}
	return ""
}

// CreateCheckoutHandler creates a Mollie first-payment checkout for a new subscription.
func CreateCheckoutHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req CheckoutRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if _, ok := AllowlistString(req.PlanID, "plan_id", AllowedBillingPlanID); !ok {
			BadRequest(c, "plan_id must be one of: free, business")
			return
		}
		if _, ok := AllowlistString(req.Interval, "interval", AllowedBillingInterval); !ok {
			BadRequest(c, "interval must be one of: month, year")
			return
		}
		if maxLimit := checkoutLimitMax(req.OfferID); req.Limit < PageviewLimitMin || req.Limit > maxLimit {
			BadRequest(c, "limit must be between "+strconv.FormatInt(PageviewLimitMin, 10)+" and "+strconv.FormatInt(maxLimit, 10))
			return
		}
		if len(req.Country) != 2 {
			BadRequest(c, "country must be a 2-character ISO country code")
			return
		}
		if msg := validateCheckoutInput(req.BusinessName, req.Address, req.City, req.PostalCode, req.VatID); msg != "" {
			BadRequest(c, msg)
			return
		}
		// Closed enum, strictly rejected: a typo'd surface would otherwise
		// silently send the customer back to the wrong page after paying.
		if req.ReturnTo != "" && req.ReturnTo != "setup" && req.ReturnTo != "switch" && req.ReturnTo != "billing" {
			BadRequest(c, "return_to must be one of: setup, switch, billing")
			return
		}
		if req.OfferID != "" {
			if _, err := uuid.Parse(req.OfferID); err != nil {
				BadRequest(c, "offer_id must be a valid UUID")
				return
			}
		}

		if cfg == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "billing is not configured"})
			return
		}

		// Look up price up front (no I/O). Money path: unknown combos are 400s,
		// never a €0 charge (P2/GetPriceCentsOK). An offer's price is read inside the
		// billing lock below, where the offer is checked against the team.
		var priceCents int64
		if req.OfferID == "" {
			list, ok := billing.GetPriceCentsOK(req.PlanID, req.Limit, req.Interval)
			if !ok {
				BadRequest(c, "no price found for this plan/limit/interval combination")
				return
			}
			priceCents = list
		}

		orgID := c.GetString("organizationID")

		// Serialize per-org so concurrent duplicate checkouts re-read state and the
		// second no-ops rather than creating two Mollie customers/payments.
		var checkoutURL string
		lockErr := db.WithBillingLock(c.Request.Context(), orgID, func(ctx context.Context) error {
			orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil {
				slog.Error("failed to get billing info", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get billing info"})
				return errHandled
			}

			// An offer is checked first, before an earlier checkout's session can be
			// handed back: a withdrawn or expired offer must not be payable through a
			// session minted while it was open.
			if req.OfferID != "" {
				offer, err := db.GetBillingOffer(ctx, req.OfferID)
				if err != nil {
					slog.Error("checkout: failed to read offer", "error", err, "orgID", orgID, "offerID", req.OfferID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
					return errHandled
				}
				if offer == nil || offer.OrganizationID != orgID {
					c.JSON(http.StatusNotFound, gin.H{"error": "This offer was not found.", "code": "offer_not_found"})
					return errHandled
				}
				if offer.Status != billing.OfferStatusOpen || billing.IsOfferExpired(offer.AcceptBy, time.Now()) {
					c.JSON(http.StatusConflict, gin.H{"error": "This offer can no longer be accepted.", "code": "offer_closed"})
					return errHandled
				}
				if offer.PlanID != req.PlanID || offer.EventLimit != req.Limit || offer.Interval != req.Interval {
					BadRequest(c, "plan_id, interval and limit must be the offer's")
					return errHandled
				}
				priceCents = offer.FirstPriceCents
			}

			// Guard: reject only while a subscription is live (active / legacy
			// trialing / past_due). Canceled and never-subscribed orgs may
			// (re)subscribe (P1-3).
			if orgBilling != nil && orgBilling.BillingSubscriptionID != "" &&
				billing.IsSubscribed(orgBilling.SubscriptionStatus) {
				c.JSON(http.StatusConflict, gin.H{"error": "There is already an active subscription."})
				return errHandled
			}

			// Ruled B1 (§3.12): a first payment already in flight must not be
			// answered with a second live checkout. Between "clicked pay" and the
			// first-payment webhook the row still reads never-subscribed, so the
			// guard above is blind to exactly the double-charge window. The marker
			// (migration 159) records the pending payment; MOLLIE'S record of it
			// adjudicates what it still means — never a local clock.
			pendingID, _, err := db.GetCheckoutPending(ctx, orgID)
			if err != nil {
				slog.Error("checkout: failed to read pending marker", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
				return errHandled
			}
			if pendingID != "" {
				pending, err := billing.GlobalMollieClient().GetPayment(ctx, pendingID)
				switch {
				case err != nil && billing.IsMollieNotFound(err):
					// The payment no longer exists at Mollie — nothing is pending.
					if err := db.ClearCheckoutPending(ctx, orgID); err != nil {
						slog.Error("checkout: failed to clear stale pending marker", "error", err, "orgID", orgID)
						c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
						return errHandled
					}
				case err != nil:
					// Fail closed, like the VIES check below: without Mollie's
					// answer we cannot rule out a payment mid-settlement, and
					// guessing wrong here is a double charge.
					slog.Error("checkout: cannot verify pending payment", "error", err, "orgID", orgID, "paymentID", pendingID)
					c.JSON(http.StatusServiceUnavailable, gin.H{
						"error": "We can't verify your previous checkout right now. Please try again in a few minutes.",
					})
					return errHandled
				default:
					switch pending.Status {
					case "paid", "pending", "authorized":
						// Money moved or is moving; the webhook will land. This is
						// the double-charge case the guard exists for.
						c.JSON(http.StatusConflict, gin.H{
							"error": "A payment is already being confirmed. If you completed it, your plan starts automatically and you will not be charged twice.",
							"code":  "checkout_in_flight",
						})
						return errHandled
					case "open":
						// Still payable. The SAME intent gets the SAME session back
						// (the customer who backed out and returned); a different
						// intent must revoke the old session first, or two live
						// checkouts could both be paid.
						if pendingCheckoutMatches(pending, req) && pending.Links.Checkout != nil && pending.Links.Checkout.Href != "" {
							checkoutURL = pending.Links.Checkout.Href
							auditCheckout(c, ctx, db, orgID, req)
							return nil
						}
						if err := billing.GlobalMollieClient().CancelPayment(ctx, pendingID); err != nil {
							slog.Warn("checkout: pending open payment not cancelable", "error", err, "orgID", orgID, "paymentID", pendingID)
							c.JSON(http.StatusConflict, gin.H{
								"error": "An earlier checkout is still open. Finish or close it, or try again in a few minutes.",
								"code":  "checkout_in_flight",
							})
							return errHandled
						}
						if err := db.ClearCheckoutPending(ctx, orgID); err != nil {
							slog.Error("checkout: failed to clear canceled pending marker", "error", err, "orgID", orgID)
							c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
							return errHandled
						}
					default:
						// failed / canceled / expired — the previous attempt is
						// resolved; nothing is pending any more.
						if err := db.ClearCheckoutPending(ctx, orgID); err != nil {
							slog.Error("checkout: failed to clear resolved pending marker", "error", err, "orgID", orgID)
							c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
							return errHandled
						}
					}
				}
			}

			// Ensure a Mollie customer record exists for this org. It carries no email address (R143, 07-12-2026):
			// Pulse sends Mollie none, and a customer created before keeps what it holds.
			customerID := ""
			if orgBilling != nil && orgBilling.BillingCustomerID != "" {
				customerID = orgBilling.BillingCustomerID
			} else {
				newID, err := billing.GlobalMollieClient().CreateCustomer(
					ctx, "", map[string]string{"org_id": orgID})
				if err != nil {
					slog.Error("mollie create customer failed", "error", err, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
					return errHandled
				}
				// Persist the customer id with a surfaced error — losing it would
				// orphan the Mollie customer and break the webhook org lookup.
				if err := db.UpdateBillingCustomerID(ctx, orgID, newID); err != nil {
					slog.Error("failed to save billing customer id", "error", err, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
					return errHandled
				}
				customerID = newID
			}

			// Validate VAT BEFORE anything persists (F-A33): the old order wrote
			// the VAT id first and validated second, so an id that failed VIES —
			// or arrived during an outage — was stored anyway, and both refund
			// paths treat any non-empty STORED id as "validated at checkout".
			// Fail-closed on a VIES outage; a definitively INVALID id refuses
			// too, so a stored VAT id is exactly a validated one.
			vatValid := false
			if req.VatID != "" {
				var vatErr error
				vatValid, _, vatErr = billing.ValidateVATNumber(req.Country, req.VatID)
				if !vatValid && vatErr != nil {
					c.JSON(http.StatusServiceUnavailable, gin.H{
						"error": "VAT verification service is temporarily unavailable. Please try again in a few minutes, or remove the VAT ID to continue.",
					})
					return errHandled
				}
				if !vatValid {
					c.JSON(http.StatusBadRequest, gin.H{
						"error": "The VAT ID failed verification. Correct it, or remove it to continue without one.",
					})
					return errHandled
				}
			}

			// Persist billing details in one short transaction, surfacing failures
			// (previously four silently-discarded writes).
			if err := db.UpdateBillingProfile(ctx, orgID, req.Country, req.VatID,
				req.BusinessName, req.Address, req.City, req.PostalCode); err != nil {
				slog.Error("failed to persist billing details", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save billing details"})
				return errHandled
			}
			scenario := billing.DetermineVATScenario(req.Country, req.VatID, vatValid)
			_, _, totalCents := billing.ChargeForListPrice(priceCents, scenario, req.Country, cfg.VATOSSDestinationRates)

			description := fmt.Sprintf("Pulse Analytics %s %s", req.PlanID, req.Interval)
			// Per-caller return URLs (ruled E1): the surface that started the
			// checkout is where Mollie sends the customer back.
			redirectURL, cancelURL := checkoutReturnURLs(cfg.FrontendURL, req.ReturnTo, req.PlanID, req.Interval, req.Limit)
			webhookURL := cfg.MollieWebhookURL()
			method := req.Method
			if method == "" {
				method = "creditcard"
			}

			metadata := map[string]string{
				"org_id":   orgID,
				"plan_id":  req.PlanID,
				"interval": req.Interval,
				"limit":    fmt.Sprintf("%d", req.Limit),
				"country":  req.Country,
				"vat_id":   req.VatID,
				// Not read by the webhook — recorded so the duplicate-checkout
				// guard's same-intent reuse can require the same RETURN SURFACE:
				// a reused session must send the customer back where they are
				// standing now, not where the abandoned attempt started.
				"return_to": req.ReturnTo,
			}
			if req.OfferID != "" {
				// Read by the first-payment webhook: the subscription is created at the
				// offer's renewal price, and the offer is marked accepted.
				metadata["offer_id"] = req.OfferID
			}

			url, paymentID, err := billing.GlobalMollieClient().CreateFirstPayment(
				ctx, customerID, totalCents, "EUR",
				description, method, redirectURL, cancelURL, webhookURL, metadata)
			if err != nil {
				slog.Error("mollie create first payment failed", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
				return errHandled
			}
			// Arm the duplicate-checkout guard (migration 159). Best-effort by
			// design: the payment already exists at Mollie, and refusing the
			// customer their checkout URL over a failed marker write would trade
			// a protective record for a broken checkout. The failure is loud.
			if err := db.SetCheckoutPending(ctx, orgID, paymentID); err != nil {
				slog.Error("checkout: failed to arm pending-checkout marker",
					"error", err, "orgID", orgID, "paymentID", paymentID)
			}
			checkoutURL = url
			auditCheckout(c, ctx, db, orgID, req)
			return nil
		})
		if lockErr != nil {
			// errHandled means a response was already written inside the lock.
			if lockErr != errHandled {
				slog.Error("checkout: billing lock failed", "error", lockErr, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start checkout"})
			}
			return
		}
		c.JSON(http.StatusOK, gin.H{"url": checkoutURL})
	}
}

// pendingCheckoutMatches reports whether an OPEN pending payment was minted
// for the same plan/interval/limit, the same VAT case (country and VAT id) AND
// the same return surface the customer is asking from now — the only case where
// handing back the existing checkout URL is honest. The VAT case must match
// because it decides the amount: a payment minted for a Belgian consumer
// charges the price with VAT, while the same plan from outside the EU or with a
// validated EU VAT id charges the price without it, and a reused session keeps
// the amount it was minted with (the reuse also returns before the billing
// details are saved). Both compare exactly: a different spelling only costs a
// fresh payment. The surface must match because the reused session's redirect
// URL was baked in at creation: a /switch caller reusing a wizard-minted session
// would be sent back into onboarding. Metadata is the map the checkout handler
// itself attached; anything else fails the match. Payments minted before
// return_to existed carry no such key, which reads as "" — the wizard — so
// they only ever match wizard callers, exactly where their redirect goes.
func pendingCheckoutMatches(p *billing.MolliePaymentAccessor, req CheckoutRequest) bool {
	md, ok := p.Metadata.(map[string]interface{})
	if !ok {
		return false
	}
	str := func(k string) string {
		s, _ := md[k].(string)
		return s
	}
	return str("plan_id") == req.PlanID &&
		str("interval") == req.Interval &&
		str("limit") == fmt.Sprintf("%d", req.Limit) &&
		str("country") == req.Country &&
		str("vat_id") == req.VatID &&
		str("return_to") == req.ReturnTo &&
		// An offer decides the amount too: a session minted for an offer is never handed to a list-price checkout,
		// and the other way round. A payment minted before offers existed carries no key, which reads as "" (none).
		str("offer_id") == req.OfferID
}

func auditCheckout(c *gin.Context, ctx context.Context, db *database.Client, orgID string, req CheckoutRequest) {
	auditBillingAction(c, ctx, db, orgID, "billing_checkout_started", "subscription",
		map[string]interface{}{"plan_id": req.PlanID, "interval": req.Interval, "limit": req.Limit, "offer_id": req.OfferID})
}

// billingAuditWriter is the audit-log write auditBillingAction makes (*database.Client).
type billingAuditWriter interface {
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// auditBillingAction writes a billing audit-log entry attributed to the request's
// user (if present). Errors are logged, never fatal.
func auditBillingAction(c *gin.Context, ctx context.Context, db billingAuditWriter, orgID, action, target string, details map[string]interface{}) {
	if userID, ok := c.Get("userID"); ok && userID != nil {
		if actorID, ok := userID.(string); ok {
			if err := db.InsertAuditLog(ctx, orgID, &actorID, nil, action, target, details); err != nil {
				slog.Error("audit log write failed", "error", err, "action", action, "orgID", orgID)
			}
		}
	}
}

// ---------- VAT / Prices ----------

// CalculateVATRequest is the body for POST /api/billing/calculate-vat.
type CalculateVATRequest struct {
	PlanID   string `json:"plan_id" binding:"required"`
	Interval string `json:"interval" binding:"required"`
	Limit    int64  `json:"limit" binding:"required"`
	Country  string `json:"country" binding:"required"`
	VatID    string `json:"vat_id"`
	// OfferID prices the estimate at an open offer made to this team (billing_offers, migration 286): its first price
	// instead of the price list's, split exactly as the checkout charges it. plan_id, interval and limit must be the
	// offer's, as at checkout.
	OfferID string `json:"offer_id"`
}

// offerReader is the one read CalculateVATHandler needs to price an offer.
type offerReader interface {
	GetBillingOffer(ctx context.Context, offerID string) (*database.BillingOffer, error)
}

// CalculateVATHandler returns a price estimate (including tax) for a plan+country+VAT ID combination, at the price list
// or, with offer_id, at an open offer made to the team.
func CalculateVATHandler(db offerReader, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req CalculateVATRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if _, ok := AllowlistString(req.PlanID, "plan_id", AllowedBillingPlanID); !ok {
			BadRequest(c, "plan_id must be one of: free, business")
			return
		}
		if _, ok := AllowlistString(req.Interval, "interval", AllowedBillingInterval); !ok {
			BadRequest(c, "interval must be one of: month, year")
			return
		}
		if maxLimit := checkoutLimitMax(req.OfferID); req.Limit < PageviewLimitMin || req.Limit > maxLimit {
			BadRequest(c, "limit must be between "+strconv.FormatInt(PageviewLimitMin, 10)+" and "+strconv.FormatInt(maxLimit, 10))
			return
		}
		if len(req.Country) != 2 {
			BadRequest(c, "country must be a 2-character ISO country code")
			return
		}
		if msg := MaxLength(req.VatID, MaxVatIDLen, "vat_id"); msg != "" {
			BadRequest(c, msg)
			return
		}

		var priceCents int64
		if req.OfferID == "" {
			list, ok := billing.GetPriceCentsOK(req.PlanID, req.Limit, req.Interval)
			if !ok {
				BadRequest(c, "no price found")
				return
			}
			priceCents = list
		} else {
			// The same checks the checkout makes before it charges an offer's first price, so the estimate and the
			// charge cannot disagree.
			if _, err := uuid.Parse(req.OfferID); err != nil {
				BadRequest(c, "offer_id must be a valid UUID")
				return
			}
			orgID := c.GetString("organizationID")
			offer, err := db.GetBillingOffer(c.Request.Context(), req.OfferID)
			if err != nil {
				slog.Error("calculate vat: failed to read offer", "error", err, "orgID", orgID, "offerID", req.OfferID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the offer"})
				return
			}
			if offer == nil || orgID == "" || offer.OrganizationID != orgID {
				c.JSON(http.StatusNotFound, gin.H{"error": "This offer was not found.", "code": "offer_not_found"})
				return
			}
			if offer.Status != billing.OfferStatusOpen || billing.IsOfferExpired(offer.AcceptBy, time.Now()) {
				c.JSON(http.StatusConflict, gin.H{"error": "This offer can no longer be accepted.", "code": "offer_closed"})
				return
			}
			if offer.PlanID != req.PlanID || offer.EventLimit != req.Limit || offer.Interval != req.Interval {
				BadRequest(c, "plan_id, interval and limit must be the offer's")
				return
			}
			priceCents = offer.FirstPriceCents
		}
		vatValid := false
		var companyName string
		var vatErr error
		if req.VatID != "" {
			vatValid, companyName, vatErr = billing.ValidateVATNumber(req.Country, req.VatID)
		}
		scenario := billing.DetermineVATScenario(req.Country, req.VatID, vatValid)
		ossEnabled := cfg != nil && cfg.VATOSSDestinationRates
		netCents, vatCents, totalCents := billing.ChargeForListPrice(priceCents, scenario, req.Country, ossEnabled)
		vatRate := 0
		if scenario == billing.VATDomestic {
			vatRate = billing.BelgianVATRate
			if ossEnabled {
				if p, known := billing.DestinationVATPermille(req.Country); known {
					vatRate = p / 10
				}
			}
		}

		resp := gin.H{
			"currency":     "EUR",
			"base_amount":  fmt.Sprintf("%.2f", float64(netCents)/100),
			"vat_rate":     vatRate,
			"vat_amount":   fmt.Sprintf("%.2f", float64(vatCents)/100),
			"total_amount": fmt.Sprintf("%.2f", float64(totalCents)/100),
			"vat_exempt":   scenario != billing.VATDomestic,
			"vat_reason":   billing.VATReasonString(scenario),
		}
		if vatValid && companyName != "" && companyName != "---" {
			resp["company_name"] = companyName
		}
		if req.VatID != "" && vatErr != nil {
			resp["vat_error"] = "service_unavailable"
		} else if req.VatID != "" && !vatValid {
			resp["vat_error"] = "invalid"
		}
		c.JSON(http.StatusOK, resp)
	}
}

// GetPricesHandler is the legacy price list: { "business": { "10000": 744, "50000": 1240, ... } }, monthly only, in
// cents WITHOUT VAT (the business price), the meaning its clients print ("excl. VAT"). Kept until both frontends read
// GetCatalogHandler; new code must not read it, because yearly is not in it and a client that multiplies drifts.
func GetPricesHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, billing.GetAllPrices())
	}
}

// GetCatalogHandler returns the full price catalog (billing.Catalog): per plan, every event limit with its monthly
// and yearly price including Belgian VAT and its business price without VAT, in cents. No auth: it is the public
// price list the pricing page and the plan pickers show.
func GetCatalogHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, billing.GetCatalog())
	}
}

// ---------- Invoices ----------

// GetInvoicesHandler returns a list of invoices for the organization from the local mirror table.
func GetInvoicesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		if orgID == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "missing org"})
			return
		}

		mirrors, err := db.GetInvoiceMirrors(c.Request.Context(), orgID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list invoices"})
			return
		}

		type invoiceResponse struct {
			ID                string  `json:"id"`
			ProviderPaymentID string  `json:"provider_payment_id"`
			InvoiceNumber     *string `json:"invoice_number"`
			AmountCents       int     `json:"amount_cents"`
			VATCents          int     `json:"vat_cents"`
			TotalCents        int     `json:"total_cents"`
			Currency          string  `json:"currency"`
			Status            string  `json:"status"`
			DocumentType      string  `json:"document_type"`
			CreatedAt         string  `json:"created_at"`
		}

		results := make([]invoiceResponse, 0, len(mirrors))
		for _, m := range mirrors {
			results = append(results, invoiceResponse{
				ID:                m.ID,
				ProviderPaymentID: m.ProviderPaymentID,
				InvoiceNumber:     m.InvoiceNumber,
				AmountCents:       m.AmountCents,
				VATCents:          m.VATCents,
				TotalCents:        m.TotalCents,
				Currency:          m.Currency,
				Status:            m.Status,
				DocumentType:      m.DocumentType,
				CreatedAt:         m.CreatedAt.Format(time.RFC3339),
			})
		}

		c.JSON(http.StatusOK, gin.H{"invoices": results})
	}
}

// GetInvoicePDFHandler serves an invoice PDF. On first request the PDF is fetched
// from Odoo and cached in SOS; subsequent requests are served FROM that cache.
//
// 🔴 It used to answer a cached invoice with a 302 to a presigned SOS URL, and
// that is why downloading an invoice returned 401 for nine days (05-09 →
// 14-09-2026). Neither half of the redirect can work from this app's browser:
//   - a cross-origin fetch that follows the redirect cannot read the body,
//     because the `pulse-invoices` bucket has NO CORS configuration (verified:
//     GetBucketCors answers NoSuchCORSConfiguration); and
//   - the client's fallback, a top-level navigation to this endpoint, carries no
//     Authorization header — the credential has been an in-memory Bearer since
//     the per-app-sessions migration — so it 401s.
//
// The bytes are served through the API instead. At invoice scale (tens of KB, a
// handful of downloads per organisation per year) that costs nothing, and it
// makes the contract uniform: this endpoint always answers `application/pdf`.
func GetInvoicePDFHandler(db *database.Client, odooClient *billing.OdooClient, sosClient *storage.SOSClient) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		invoiceID, ok := RequireUUIDParam(c, "invoiceId")
		if !ok {
			return
		}

		mirror, err := db.GetInvoiceMirror(c.Request.Context(), orgID, invoiceID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get invoice"})
			return
		}
		if mirror == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "invoice not found"})
			return
		}

		// Serve from the SOS cache if it holds this invoice. A failure here is not
		// fatal — fall through to Odoo, which is the source of truth.
		if mirror.PDFKey != "" && sosClient != nil {
			cached, err := sosClient.Download(c.Request.Context(), mirror.PDFKey)
			if err == nil && len(cached) > 0 {
				servePDF(c, mirror.InvoiceNumber, cached)
				return
			}
			slog.Warn("sos download failed, falling back to Odoo fetch", "error", err, "key", mirror.PDFKey)
		}

		// Fetch from Odoo.
		if mirror.OdooInvoiceID == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "invoice PDF not available yet — Odoo sync pending"})
			return
		}
		if odooClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Odoo is not configured"})
			return
		}

		pdfBytes, err := odooClient.FetchInvoicePDF(mirror.OdooInvoiceID)
		if err != nil {
			slog.Error("failed to fetch invoice PDF from Odoo", "error", err, "odooInvoiceID", mirror.OdooInvoiceID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate PDF"})
			return
		}

		// Cache in SOS asynchronously.
		if sosClient != nil {
			pdfKey := fmt.Sprintf("invoices/%s/%s.pdf", orgID, invoiceID)
			go func() {
				if err := sosClient.Upload(context.Background(), pdfKey, pdfBytes, "application/pdf"); err != nil {
					slog.Error("failed to cache PDF in SOS", "error", err, "key", pdfKey)
					return
				}
				_ = db.UpdateInvoicePDFKey(context.Background(), invoiceID, pdfKey)
			}()
		}

		servePDF(c, mirror.InvoiceNumber, pdfBytes)
	}
}

// servePDF writes the PDF with a filename the browser will actually use.
//
// Without Content-Disposition every invoice downloads as the same name, so a
// customer saving two of them gets "invoice.pdf" and "invoice (1).pdf". The
// number is the invoice's real identity and only the server knows it.
// `Access-Control-Expose-Headers` is required or the browser hides the header
// from the app's own JavaScript on this cross-origin API.
func servePDF(c *gin.Context, invoiceNumber *string, data []byte) {
	name := "invoice.pdf"
	if invoiceNumber != nil && *invoiceNumber != "" {
		// Invoice numbers carry slashes (VF/2026/00030) — not filename-safe.
		name = strings.ReplaceAll(*invoiceNumber, "/", "-") + ".pdf"
	}
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Header("Access-Control-Expose-Headers", "Content-Disposition")
	c.Data(http.StatusOK, "application/pdf", data)
}

// ---------- Subscription management ----------

// SubscriptionStore is the minimal DB interface for subscription handlers (allows mocks in tests).
type SubscriptionStore interface {
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
	UpdateOrgSubscription(ctx context.Context, orgID, customerID, subscriptionID, status, planID, interval string, limit int64, nextChargeOn billing.ChargeDate) error
	CountSitesByOrganizationID(ctx context.Context, orgID string) (int, error)
	GetOrgPageviewUsage(ctx context.Context, orgID string, periodStart, periodEnd time.Time) (int64, error)
	// GetOrgPageviewUsageRouted/ListAllSiteIDsByOrganizationID (PULSE-236 Track H) are
	// billing.CHUsageStore's two methods, declared here so a SubscriptionStore-typed value can be
	// passed straight into getOrgPageviewUsage (billing_usage_router.go) without a type
	// assertion — Go requires the STATIC interface type to carry a method before a value of that
	// type can be passed where that method is needed, even when the underlying concrete type
	// (always *database.Client in production) already has it.
	GetOrgPageviewUsageRouted(ctx context.Context, orgID string, start, end time.Time, chArm func(context.Context) (int64, error)) (int64, error)
	ListAllSiteIDsByOrganizationID(ctx context.Context, organizationID string) ([]string, error)
	// GetBillingOffer reads the offer a subscription was created at (organization_billing.agreed_offer_id), for the
	// response's agreed_price.
	GetBillingOffer(ctx context.Context, offerID string) (*database.BillingOffer, error)
}

// refreshHardCeilingFlag recomputes an organization's hard-ceiling flag from its
// COMMITTED entitlement and current usage, then sets or clears it.
//
// Called synchronously wherever entitlement can change (plan change, renewal) so a
// customer who has just paid is unblocked immediately instead of waiting out the
// usage checker's 6h ticker. It recomputes rather than unconditionally clearing:
// clearing would be a grant issued by the request path, and grant follows money.
//
// Best-effort by construction — every failure leaves the flag as the checker last
// set it and the next tick corrects it. It must never fail a plan change that has
// already committed, so errors are logged, not returned.
func refreshHardCeilingFlag(ctx context.Context, db *database.Client, limiter *ratelimit.PageviewLimiter, orgID string) {
	if limiter == nil {
		return
	}
	orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		slog.Error("hard-ceiling refresh: get billing failed", "component", "billing", "error", err, "orgID", orgID)
		return
	}

	input := billing.EntitlementInput{HasBillingRow: false}
	if orgBilling != nil {
		input = billing.EntitlementInputForRow(
			orgBilling.SubscriptionStatus, orgBilling.PageviewLimit, orgBilling.BillingSubscriptionID)
	}
	ent := billing.ResolveEntitlement(input)
	start, end, _ := billing.UsageWindow(time.Now(), orgBilling.UsageAnchor())

	usage, err := getOrgPageviewUsage(ctx, db, orgID, start, end)
	if err != nil {
		slog.Error("hard-ceiling refresh: get usage failed", "component", "billing", "error", err, "orgID", orgID)
		return
	}
	if usage >= ent.HardCeiling {
		limiter.SetOverHardLimit(ctx, orgID, usage, ent.HardCeiling)
		return
	}
	limiter.ClearOverHardLimit(ctx, orgID)
}

// GetSubscriptionHandler returns the current subscription details for the organization. dunningDays is
// BILLING_DUNNING_DAYS, the window a past-due team keeps its plan for (billing.DunningDeadline).
func GetSubscriptionHandler(db SubscriptionStore, dunningDays int) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")

		orgBilling, err := db.GetOrganizationBilling(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to get billing", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get billing"})
			return
		}
		if orgBilling == nil {
			sitesCount, err := db.CountSitesByOrganizationID(c.Request.Context(), orgID)
			if err != nil {
				slog.Error("failed to get sites count", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get sites count"})
				return
			}
			// Real usage, not a hardcoded 0. The 0 made the over-cap banner
			// unreachable for exactly the population that most needed it: an org with
			// no billing row could cross the free cap with nothing on its own billing
			// page saying so. Four of six site-owning orgs were in this state on
			// 15-08-2026.
			ent := billing.ResolveEntitlement(billing.EntitlementInput{HasBillingRow: false})
			usageStart, usageEnd, _ := billing.UsageWindow(time.Now(), nil)
			pageviewUsage, err := getOrgPageviewUsage(c.Request.Context(), db, orgID, usageStart, usageEnd)
			if err != nil {
				slog.Error("failed to get pageview usage", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get pageview usage"})
				return
			}
			c.JSON(http.StatusOK, gin.H{
				"plan_id":               "free",
				"subscription_status":   "",
				"next_charge_on":        nil,
				"grant_expires_on":      nil,
				"billing_interval":      "",
				"pageview_limit":        ent.PlanLimit,
				"pageview_hard_ceiling": ent.HardCeiling,
				// The event_* names say what the numbers count since 07-11-2026 (every event, ruling
				// D20); the pageview_* names stay until the dashboard reads these.
				"event_limit":          ent.PlanLimit,
				"event_hard_ceiling":   ent.HardCeiling,
				"has_payment_method":   false,
				"cancel_at_period_end": false,
				"sites_count":          sitesCount,
				// How many sites the team may have (teamSiteLimit): the dashboard shows and enforces this number
				// instead of keeping its own table.
				"site_limit":         siteLimitWithOffer("free", nil),
				"pageview_usage":     pageviewUsage,
				"event_usage":        pageviewUsage,
				"checkout_failed_at": nil,
			})
			return
		}

		// Fetch sites count.
		sitesCount, err := db.CountSitesByOrganizationID(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to get sites count", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get sites count"})
			return
		}

		// Calculate pageview usage against the SAME entitlement and window the usage
		// checker meters with, so the number on the customer's billing page and the
		// number that drives notifications and the ceiling can never disagree.
		//
		// The old gate here was `PageviewLimit > 0 && CurrentPeriodEnd.Unix() > 0`,
		// which reported 0 usage for any org whose schedule was unset or stale — the
		// same derived-timestamp dependency that made the renewal bug destroy data.
		ent := billing.ResolveEntitlement(billing.EntitlementInputForRow(
			orgBilling.SubscriptionStatus, orgBilling.PageviewLimit, orgBilling.BillingSubscriptionID))
		usageStart, usageEnd, _ := billing.UsageWindow(time.Now(), orgBilling.UsageAnchor())
		pageviewUsage, err := getOrgPageviewUsage(c.Request.Context(), db, orgID, usageStart, usageEnd)
		if err != nil {
			slog.Error("failed to get pageview usage", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get pageview usage"})
			return
		}

		// next_charge_on travels as a calendar date string ("2026-09-15") or null,
		// never as an instant.
		//
		// current_period_end is gone from this response with migration 141. It is
		// no longer written, so serving it would serve a value that silently stops
		// tracking reality — and it was an instant, which is how the same column
		// produced "RENEWS Sun, 16/08/2026" on the billing page for a charge Mollie
		// took on 15-08. A date string has no time-of-day, so it cannot render on
		// the wrong day in any timezone, and the client computes the weekday from
		// the calendar date itself rather than round-tripping through Date().
		var nextChargeOn interface{}
		if !orgBilling.NextChargeOn.IsZero() {
			nextChargeOn = orgBilling.NextChargeOn.String()
		}

		// grant_expires_on travels the same way and for the same reason, but it is a
		// DIFFERENT FACT (migration 142): the date a manual grant ends, not a date
		// money moves. A granted org has this set and next_charge_on null; a paying
		// org is the other way round; both null is the free tier. Sending them as
		// separate fields is what lets the page say "GRANT ENDS" rather than
		// mislabelling a grant's end as a renewal — the display half of the same
		// confusion the column split fixes on the server.
		var grantExpiresOn interface{}
		if !orgBilling.GrantExpiresOn.IsZero() {
			grantExpiresOn = orgBilling.GrantExpiresOn.String()
		}

		// tax_id from local DB.
		var taxID interface{}
		if orgBilling.VatID != "" {
			taxID = gin.H{"value": orgBilling.VatID, "country": orgBilling.BillingCountry}
		}

		resp := gin.H{
			"plan_id":             orgBilling.PlanID,
			"subscription_status": orgBilling.SubscriptionStatus,
			"next_charge_on":      nextChargeOn,
			"grant_expires_on":    grantExpiresOn,
			"billing_interval":    orgBilling.BillingInterval,
			// The ENTITLED limit, not the stored one. For a canceled org those differ
			// — the row keeps the plan it had, the entitlement is free — and the page
			// must show the number that actually governs, which is the same number the
			// usage checker meters against.
			"pageview_limit":        ent.PlanLimit,
			"pageview_hard_ceiling": ent.HardCeiling,
			// The event_* names say what the numbers count since 07-11-2026 (every event, ruling D20); the
			// pageview_* names stay until the dashboard reads these.
			"event_limit":        ent.PlanLimit,
			"event_hard_ceiling": ent.HardCeiling,
			// The MANDATE is the real "can we charge this org in place" fact.
			// payment_source_id is a Chargebee-era column no Mollie-era write
			// path populates — reading it made this field permanently false for
			// every org (F-A19), and the /switch flow now routes on it: mandate
			// on file ⇒ charge in place, none ⇒ collect details + Mollie
			// checkout (ruled E1, 25-08-2026).
			"has_payment_method":   orgBilling.BillingMandateID != "",
			"cancel_at_period_end": orgBilling.CancelAtPeriodEnd,
			"sites_count":          sitesCount,
			"pageview_usage":       pageviewUsage,
			"event_usage":          pageviewUsage,
			"business_name":        orgBilling.BusinessName,
			"tax_id":               taxID,
			"billing_address":      orgBilling.BillingAddress,
			"billing_city":         orgBilling.BillingCity,
			"billing_postal_code":  orgBilling.BillingPostalCode,
			// 🔴 UNCONDITIONAL, unlike the country inside tax_id above. That one
			// only exists when the org has a VAT ID, so every VAT-less customer
			// — most of them — had their country invisible to the client, and
			// the one field the checkout form could not refill after a cancelled
			// payment was the one at the top of it.
			"billing_country": orgBilling.BillingCountry,
			// When the payment of the team's open checkout failed, expired or was cancelled at Mollie (null when none):
			// the page a person returns to after paying shows "Your payment didn't go through" from it, at once
			// (billing audit 06-12-2026, fault 9). The next checkout clears it.
			"checkout_failed_at": orgBilling.CheckoutFailedAt,
		}
		// The price agreed with the team (an accepted offer): what its first period cost, what each renewal costs, and
		// the list price the invoices show the discount against. Absent at the price list. Each price is carried with
		// Belgian VAT and without, as the catalog carries list prices.
		var agreedOffer *database.BillingOffer
		if orgBilling.AgreedOfferID != "" {
			offer, err := db.GetBillingOffer(c.Request.Context(), orgBilling.AgreedOfferID)
			if err != nil || offer == nil {
				slog.Error("failed to read agreed offer", "error", err, "orgID", orgID, "offerID", orgBilling.AgreedOfferID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get billing"})
				return
			}
			agreedOffer = offer
			agreed := gin.H{
				"offer_id": offer.ID,
				"first":    catalogPrice(offer.FirstPriceCents),
				"renewal":  catalogPrice(offer.RenewalPriceCents),
				"list":     nil,
				// The offer's own site limit (ruling D12), null when it kept the plan's: the dashboard words a limit
				// that comes from the deal, and what a plan change ends, from this (rulings D16, D17).
				"site_limit": offer.SiteLimit,
				// The first period runs until the next payment: while the team's last payment is the one that accepted
				// the offer, it has paid the first price; from the first renewal on, it pays the renewal price.
				"first_period": orgBilling.LastPaymentID != "" && orgBilling.LastPaymentID == offer.AcceptedPaymentID,
			}
			if offer.ListPriceCents != nil {
				agreed["list"] = catalogPrice(*offer.ListPriceCents)
			}
			resp["agreed_price"] = agreed
		}
		// How many sites the team may have: the plan's, or an accepted offer's own while it pays at it (ruling D12).
		// The same number site creation enforces (teamSiteLimit).
		resp["site_limit"] = siteLimitWithOffer(orgBilling.PlanID, agreedOffer)
		if orgBilling.PendingPlanID != "" {
			resp["pending_plan_id"] = orgBilling.PendingPlanID
			resp["pending_limit"] = orgBilling.PendingLimit
			resp["pending_interval"] = orgBilling.PendingInterval
			// When the change applies, by the rule ChangePlanHandler made it with, the current plan priced as it priced
			// it (an accepted offer's team at its agreed renewal price, which the price list may not hold). Absent when
			// either price is unknown, as before.
			current, currentOK := billing.GetPriceCentsOK(orgBilling.PlanID, orgBilling.PageviewLimit, orgBilling.BillingInterval)
			if agreedOffer != nil {
				current, currentOK = agreedOffer.RenewalPriceCents, true
			}
			if timing := billing.PendingChangeTimingAt(current, currentOK, orgBilling.BillingInterval, orgBilling.PendingPlanID,
				orgBilling.PendingLimit, orgBilling.PendingInterval); timing != "" {
				resp["pending_change_timing"] = timing
			}
		}
		if orgBilling.PaymentFailedAt != nil {
			resp["payment_failed_at"] = orgBilling.PaymentFailedAt.Format(time.RFC3339)
		}
		// What the Billing page needs for a past-due team's "Pay now" (rulings R164, R231, R232; migration 321), read from
		// the row alone, never from Mollie (payNowView): the failure's date is payment_failed_at above.
		if view, ok := payNowViewOf(orgBilling, dunningDays, time.Now()); ok {
			resp["open_amount"] = view.OpenAmount
			if view.NextTryAt != nil {
				resp["next_try_at"] = view.NextTryAt.UTC().Format(time.RFC3339)
			}
			resp["dunning_ends_at"] = view.DunningEndsAt.UTC().Format(time.RFC3339)
			resp["payment_processing"] = view.PaymentProcessing
			resp["pay_now_available"] = view.Available
		}
		if orgBilling.CancelEffectiveAt != nil {
			resp["cancel_effective_at"] = orgBilling.CancelEffectiveAt.Format(time.RFC3339)
		}
		c.JSON(http.StatusOK, resp)
	}
}

// EstimateChangePlanHandler returns a price estimate for switching plans.
// Response shape differs for upgrades vs downgrades.
func EstimateChangePlanHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		var req struct {
			PlanID   string `json:"plan_id" binding:"required"`
			Interval string `json:"interval" binding:"required"`
			Limit    int64  `json:"limit" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if _, ok := AllowlistString(req.PlanID, "plan_id", AllowedBillingPlanID); !ok {
			BadRequest(c, "plan_id must be one of: free, business")
			return
		}
		if _, ok := AllowlistString(req.Interval, "interval", AllowedBillingInterval); !ok {
			BadRequest(c, "interval must be one of: month, year")
			return
		}
		if req.Limit < PageviewLimitMin || req.Limit > PageviewLimitMax {
			BadRequest(c, "limit must be between "+strconv.FormatInt(PageviewLimitMin, 10)+" and "+strconv.FormatInt(PageviewLimitMax, 10))
			return
		}

		orgBilling, err := db.GetOrganizationBilling(c.Request.Context(), orgID)
		if err != nil || orgBilling == nil || orgBilling.BillingSubscriptionID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "no active subscription"})
			return
		}

		ossEnabled := cfg != nil && cfg.VATOSSDestinationRates
		// Fail-closed like checkout (F-A10): the discarded error treated a VIES
		// outage as "invalid", which quoted — and on /change-plan MINTED — a
		// recurring subscription at domestic VAT for a reverse-charge customer,
		// at the wrong price for the life of the plan.
		vatValid := false
		if orgBilling.VatID != "" {
			var vatErr error
			vatValid, _, vatErr = billing.ValidateVATNumber(orgBilling.BillingCountry, orgBilling.VatID)
			if !vatValid && vatErr != nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "VAT verification service is temporarily unavailable. Please try again in a few minutes."})
				return
			}
		}
		scenario := billing.DetermineVATScenario(orgBilling.BillingCountry, orgBilling.VatID, vatValid)

		newInterval := req.Interval
		newPriceCents, ok := billing.GetPriceCentsOK(req.PlanID, req.Limit, newInterval)
		if !ok {
			BadRequest(c, "no price found for this plan/limit/interval combination")
			return
		}
		_, _, newTotalCents := billing.ChargeForListPrice(newPriceCents, scenario, orgBilling.BillingCountry, ossEnabled)

		// The CURRENT plan must be priceable too (F-A22): the deprecated
		// 0-sentinel variant made a legacy plan id read as €0, so every change
		// away from it looked like an upgrade and the downgrade branch was
		// unreachable. An unpriced current plan can't be self-service changed —
		// say so, instead of routing on a fabricated €0.
		// A team paying at an accepted offer is priced at its agreed renewal price, a custom size included (ruling
		// D13, 03-12-2026: a team on a custom size may change to any list plan by itself).
		currentPriceCents, ok, err := renewalPriceCents(c.Request.Context(), db, orgBilling)
		if err != nil {
			slog.Error("estimate plan change: failed to read the agreed price", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read the current price"})
			return
		}
		if !ok {
			BadRequest(c, "your current plan has no self-service price; contact support to change it")
			return
		}
		_, _, currentTotalCents := billing.ChargeForListPrice(currentPriceCents, scenario, orgBilling.BillingCountry, ossEnabled)

		isDowngrade := newTotalCents < currentTotalCents ||
			(newTotalCents == currentTotalCents && (req.PlanID != orgBilling.PlanID || req.Limit != orgBilling.PageviewLimit || newInterval != orgBilling.BillingInterval))

		now := time.Now()
		endOfMonth := time.Date(now.Year(), now.Month()+1, 0, 23, 59, 59, 0, now.Location())
		firstOfNextMonth := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, now.Location())

		currentPlanLabel := fmt.Sprintf("%s %s", orgBilling.PlanID, orgBilling.BillingInterval+"ly")

		if isDowngrade {
			var refundCents int64
			var remainingDays, totalDays int
			if orgBilling.BillingInterval == "year" {
				actualPaidCents := resolveActualPaidCents(c.Request.Context(), db, orgBilling, scenario, ossEnabled)
				periodEnd := orgBilling.NextChargeOn.StartOfDayUTC()
				refundCents = calcYearlyRefund(periodEnd, endOfMonth, actualPaidCents)
				remainingDays = int(periodEnd.Sub(endOfMonth).Hours() / 24)
				totalDays = 365
			}
			c.JSON(http.StatusOK, gin.H{
				"direction":          "downgrade",
				"refund_amount":      refundCents,
				"current_plan_end":   endOfMonth.Format("2006-01-02"),
				"new_plan_start":     firstOfNextMonth.Format("2006-01-02"),
				"new_plan_cost":      newTotalCents,
				"new_plan_interval":  newInterval,
				"currency":           "EUR",
				"remaining_days":     remainingDays,
				"total_days":         totalDays,
				"current_plan_label": currentPlanLabel,
			})
		} else {
			// Credit from the ACTUAL paid amount so the preview matches the charge.
			actualPaidCents := resolveActualPaidCents(c.Request.Context(), db, orgBilling, scenario, ossEnabled)
			creditCents := calcUpgradeCredit(orgBilling, actualPaidCents)
			netChargeCents := billing.UpgradeCharge(newTotalCents, creditCents)

			periodEnd := orgBilling.NextChargeOn.StartOfDayUTC()
			var periodStart time.Time
			var totalDays int
			if orgBilling.BillingInterval == "year" {
				periodStart = periodEnd.AddDate(-1, 0, 0)
				totalDays = 365
			} else {
				periodStart = periodEnd.AddDate(0, -1, 0)
				totalDays = int(periodEnd.Sub(periodStart).Hours() / 24)
			}
			remainingDays := int(periodEnd.Sub(now).Hours() / 24)

			nextRenewal := now
			if newInterval == "year" {
				nextRenewal = nextRenewal.AddDate(1, 0, 0)
			} else {
				nextRenewal = nextRenewal.AddDate(0, 1, 0)
			}
			c.JSON(http.StatusOK, gin.H{
				"direction":          "upgrade",
				"charge_amount":      netChargeCents,
				"credits_applied":    creditCents,
				"new_plan_cost":      newTotalCents,
				"currency":           "EUR",
				"effective":          "now",
				"next_renewal":       nextRenewal.Format("2006-01-02"),
				"remaining_days":     remainingDays,
				"total_days":         totalDays,
				"current_plan_label": currentPlanLabel,
			})
		}
	}
}

// CreatePortalHandler is a stub — the billing portal is not available.
// Payment method management is handled through the Mollie checkout flow.
func CreatePortalHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "billing portal not available"})
	}
}

// UpdatePaymentMethodHandler creates a zero-amount Mollie first payment to establish
// a new mandate (payment method). After the customer completes it on Mollie's page,
// the webhook handler detects metadata type="mandate_update" and stores the new mandate.
// The payment is recorded as the team's latest update (RecordPaymentMethodUpdate) before
// its address is handed out, so the Billing page can ask what became of it on its return
// (PaymentMethodUpdateStatusHandler); a checkout that could not be recorded is not handed
// out at all.
//
// A past-due workspace pays its open amount in the same checkout instead (type="dunning_cure"): the new method is set
// up by paying what the failed renewal tried to charge, and the webhook keeps the plan once it is paid. Before this a
// card change stored the new card and charged nothing, so a past-due workspace dropped to the free plan at the end of
// the dunning window whatever its owner did.
//
// 🔴 Never while one of Pulse's tries of the failed renewal is at Mollie, or may be (billing.RenewalTryInFlight: its
// payment named, or a claim the billing pass has not named one for yet). That try can still be paid (a card within
// seconds, a direct debit within days), so the checkout is then a plain card change with no amount: asking for the open
// amount as well could take it twice. Nor while the owner's Pay now is at Mollie or may be (billing.PayNowInFlight,
// migration 321), nor while the row records Mollie's own retry of the failed renewal (billing.MollieRetryInProgress,
// migration 322), for the same reason. Decided under the team's billing lock, which the billing pass holds from its
// claim to its record, a Pay now from its claim to its record, and the payment webhook while it settles a payment, so
// none is seen half way. Nor from a past-due team that chose to cancel at the period's end: it is leaving, and its
// checkout is a plain card change too (cardChangeCheckoutFor). The checkout itself is startCardChangeCheckout's, which a
// Pay now opens too when the saved payment method cannot be charged.
//
// 🔴 Nor while Mollie's subscription is live (design 10-12-2026, change 3, option B): Mollie may still retry the failed
// renewal on it, and both could be paid. Before the checkout opens, a past-due team's live subscription is ended as a
// Pay now ends it and recorded as a takeover (endLiveSubscriptionForCardChange); a retry Mollie made in between makes
// the checkout a plain card change, and Mollie not ending the subscription starts no checkout (502).
func UpdatePaymentMethodHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")

		var req struct {
			Method string `json:"method"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		method := req.Method
		if method == "" {
			method = "creditcard"
		}

		var checkoutURL string
		var auditDetails map[string]interface{}
		lockErr := db.WithBillingLock(c.Request.Context(), orgID, func(ctx context.Context) error {
			orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil || orgBilling == nil || orgBilling.BillingCustomerID == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no billing customer"})
				return errHandled
			}
			// 🔴 Only one party may charge the failed renewal (design 10-12-2026, change 3, option B): a past-due team's live
			// subscription is ended first, as a Pay now ends it, and recorded as a takeover; the checkout then asks for the
			// open amount as for an ended subscription. Mollie not ending it starts no checkout.
			takeover, err := endLiveSubscriptionForCardChange(ctx, db, billing.GlobalMollieClient(), orgBilling, time.Now())
			if err != nil {
				code := http.StatusInternalServerError
				if errors.Is(err, errCardChangeTakeover) {
					code = http.StatusBadGateway
				}
				slog.Warn("update payment method: no checkout", "error", err, "orgID", orgID)
				c.JSON(code, gin.H{"error": "Failed to start payment method update"})
				return errHandled
			}
			url, checkout, err := openCardChangeCheckout(ctx, db, cfg, orgBilling, method, takeover.plain)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start payment method update"})
				return errHandled
			}
			auditDetails = checkout.auditDetails
			if takeover.endedLive {
				if auditDetails == nil {
					auditDetails = map[string]interface{}{}
				}
				auditDetails["ended_live_subscription"] = true
			}
			checkoutURL = url
			return nil
		})
		if lockErr != nil {
			if lockErr != errHandled {
				slog.Error("update payment method: billing lock failed", "error", lockErr, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start payment method update"})
			}
			return
		}

		ctx := c.Request.Context()
		auditBillingAction(c, ctx, db, orgID, "billing_payment_method_update_started", "subscription", auditDetails)
		c.JSON(http.StatusOK, gin.H{"url": checkoutURL})
	}
}

// paymentMethodUpdateRecorder is what opening the card change's checkout writes (*database.Client): the checkout as the
// team's latest payment method update.
type paymentMethodUpdateRecorder interface {
	RecordPaymentMethodUpdate(ctx context.Context, orgID, paymentID string) error
}

// The ways startCardChangeCheckout fails, so a caller can tell Mollie's part from Pulse's.
var (
	// errCardChangeAmount: the open amount of a past-due team could not be read at Mollie.
	errCardChangeAmount = errors.New("card change: the open amount could not be read")
	// errCardChangeMollie: Mollie did not create the checkout.
	errCardChangeMollie = errors.New("card change: Mollie did not create the checkout")
	// errCardChangeRecord: the checkout could not be recorded, so its address is not handed out.
	errCardChangeRecord = errors.New("card change: the checkout could not be recorded")
)

// startCardChangeCheckout opens the card change's checkout for ob, the team's billing row read under its billing lock,
// which the caller holds: what cardChangeCheckoutFor decides (a past-due team's open amount, typed dunning_cure, or a
// plain card change with no amount), created at Mollie as a first payment with method, and recorded as the team's
// latest payment method update (RecordPaymentMethodUpdate) before its address is handed out, so the Billing page can ask
// what became of it on its return. UpdatePaymentMethodHandler opens it, and a Pay now when the saved payment method
// cannot be charged (PayNowHandler). The error wraps one of errCardChangeAmount, errCardChangeMollie and
// errCardChangeRecord; each is logged here.
func startCardChangeCheckout(ctx context.Context, store paymentMethodUpdateRecorder, cfg *config.Config, ob *database.OrganizationBilling,
	method string) (string, cardChangeCheckout, error) {
	return openCardChangeCheckout(ctx, store, cfg, ob, method, false)
}

// openCardChangeCheckout is startCardChangeCheckout, and with plainOnly a plain card change whatever cardChangeCheckoutFor
// would ask: UpdatePaymentMethodHandler found a payment of the open amount held at Mollie after it ended the team's live
// subscription (endLiveSubscriptionForCardChange), so asking for the amount as well could take it twice.
func openCardChangeCheckout(ctx context.Context, store paymentMethodUpdateRecorder, cfg *config.Config, ob *database.OrganizationBilling,
	method string, plainOnly bool) (string, cardChangeCheckout, error) {
	orgID := ob.OrganizationID
	checkout, err := plainCardChangeCheckout(), error(nil)
	if !plainOnly {
		checkout, err = cardChangeCheckoutFor(ctx, ob)
	}
	if err != nil {
		slog.Error("update payment method: past due, and the open amount could not be read", "error", err, "orgID", orgID)
		return "", cardChangeCheckout{}, fmt.Errorf("%w: %v", errCardChangeAmount, err)
	}
	metadata := map[string]string{
		"org_id": orgID,
		"type":   checkout.paymentType,
	}
	// NOTE: /org-settings was a dead route — the return from a payment-method
	// update 404'd. The billing settings tab is the real destination.
	redirectURL := cfg.FrontendURL + "/settings/organization/billing?payment_updated=true"
	cancelURL := cfg.FrontendURL + "/settings/organization/billing?payment_update_canceled=true"
	url, paymentID, err := billing.GlobalMollieClient().CreateFirstPayment(
		ctx, ob.BillingCustomerID,
		checkout.amountCents, checkout.currency, checkout.description, method,
		redirectURL, cancelURL, cfg.MollieWebhookURL(), metadata)
	if err != nil {
		slog.Error("mollie update payment method failed", "error", err, "orgID", orgID)
		return "", cardChangeCheckout{}, fmt.Errorf("%w: %v", errCardChangeMollie, err)
	}
	// Nobody is sent to a checkout the page could not ask about afterwards. The payment stays open at Mollie,
	// unpaid, until it expires.
	if err := store.RecordPaymentMethodUpdate(ctx, orgID, paymentID); err != nil {
		slog.Error("update payment method: the checkout could not be recorded; its address is not handed out",
			"error", err, "orgID", orgID, "paymentID", paymentID)
		return "", cardChangeCheckout{}, fmt.Errorf("%w: %v", errCardChangeRecord, err)
	}
	return url, checkout, nil
}

// cardChangeCheckout is what the card-change checkout asks the customer to pay, how its payment is typed for the webhook,
// and what the audit log records of it.
type cardChangeCheckout struct {
	amountCents  int64
	currency     string
	description  string
	paymentType  string
	auditDetails map[string]interface{}
}

// cardChangeCheckoutFor decides the card-change checkout for a team's billing row, read under its billing lock: a plain
// card change with no amount (type mandate_update), or, for a past-due team, its open amount (type dunning_cure,
// dunningOpenAmount). 🔴 Never the open amount while one of Pulse's tries of the failed renewal is at Mollie or may be
// (billing.RenewalTryInFlight), nor while the owner's Pay now is (billing.PayNowInFlight, migration 321), nor while the
// row records Mollie's own retry of it (billing.MollieRetryInProgress, migration 322): that payment can still be paid,
// and the open amount asked for as well could be taken twice.
// 🔴 Never the open amount from a team that chose to cancel at the period's end: it is leaving, and paying would
// restore nothing (settleOpenAmount books such a payment and alerts for a refund, which stays as the guard behind
// this). An open amount that cannot be read is an error, never a checkout that charges nothing.
func cardChangeCheckoutFor(ctx context.Context, ob *database.OrganizationBilling) (cardChangeCheckout, error) {
	plain := plainCardChangeCheckout()
	if ob.CancelAtPeriodEnd {
		if ob.SubscriptionStatus == billingstate.StatusPastDue {
			slog.Info("update payment method: past due and cancelling at the period's end; a plain card change, no amount",
				"orgID", ob.OrganizationID)
		}
		return plain, nil
	}
	if billing.RenewalTryInFlight(ob) {
		slog.Info("update payment method: a try of the failed renewal is at Mollie or may be; a plain card change, no amount",
			"orgID", ob.OrganizationID, "renewalTryPaymentID", ob.RenewalRetryPaymentID, "claimedAt", ob.RenewalRetryClaimedAt)
		return plain, nil
	}
	if billing.PayNowInFlight(ob, time.Now()) {
		slog.Info("update payment method: a Pay now of the team is at Mollie or may be; a plain card change, no amount",
			"orgID", ob.OrganizationID, "payNowPaymentID", ob.PayNowPaymentID, "startedAt", ob.PayNowStartedAt)
		return plain, nil
	}
	if billing.MollieRetryInProgress(ob) {
		slog.Info("update payment method: Mollie holds its own retry of the failed renewal; a plain card change, no amount",
			"orgID", ob.OrganizationID, "mollieRetryPaymentID", ob.MollieRetryPaymentID)
		return plain, nil
	}
	openCents, openCurrency, err := dunningOpenAmount(ctx, ob)
	if err != nil {
		return cardChangeCheckout{}, err
	}
	if openCents <= 0 {
		return plain, nil
	}
	planID, interval := openAmountPlan(ob)
	return cardChangeCheckout{
		amountCents:  openCents,
		currency:     openCurrency,
		description:  fmt.Sprintf("Pulse Analytics %s %s", planID, interval),
		paymentType:  billing.PaymentTypeDunningCure,
		auditDetails: map[string]interface{}{"open_amount_cents": openCents},
	}, nil
}

// plainCardChangeCheckout is a card change that pays nothing (type mandate_update): Mollie's €0 check sets the new method
// up.
func plainCardChangeCheckout() cardChangeCheckout {
	return cardChangeCheckout{currency: "EUR", description: "Update payment method", paymentType: "mandate_update"}
}

// openAmountPlan is the plan a payment of a past-due team's open amount is named for on the customer's statement, the
// card change's checkout and a Pay now alike ("Pulse Analytics <plan> <interval>"): a pending change's plan, else the
// team's. The payment webhook decides the plan it restores itself (renewalPlanChange).
func openAmountPlan(ob *database.OrganizationBilling) (planID, interval string) {
	if ob.PendingPlanID != "" {
		return ob.PendingPlanID, ob.PendingInterval
	}
	return ob.PlanID, ob.BillingInterval
}

// What became of a team's latest payment method update, as GET /api/billing/payment-method-update answers it.
const (
	// paymentMethodUpdated: the webhook stored the new payment method.
	paymentMethodUpdated = "updated"
	// paymentMethodPending: Mollie has not finished the checkout, or took it and the webhook has not stored the method
	// yet (a delivery still to come, or one being retried).
	paymentMethodPending = "pending"
	// paymentMethodFailed: Mollie failed, expired or cancelled the checkout; the payment method did not change.
	paymentMethodFailed = "failed"
	// paymentMethodNone: no update is recorded for this team.
	paymentMethodNone = "none"
)

// What the stored update's checkout did, as the answer's `outcome` beside state "updated" (design 10-12-2026, change 2;
// migration 331). The Billing page words each; a dashboard older than this field reads state alone.
const (
	// paymentMethodOutcomeUpdated: a plain card change; nothing was paid.
	paymentMethodOutcomeUpdated = "method_updated"
	// paymentMethodOutcomeRestored: the checkout paid the open amount and the plan came back (ApplyDunningCure cured
	// the team).
	paymentMethodOutcomeRestored = "plan_restored"
	// paymentMethodOutcomeNotRestored: the checkout paid the open amount and nothing was restored (the team was no longer
	// past due, or is cancelling); ops is alerted (openAmountUnrestoredAlert).
	paymentMethodOutcomeNotRestored = "paid_not_restored"
)

// paymentMethodOutcome is the answer's outcome for a stored update, from what the cure recorded in its own transaction
// (database.PaymentMethodUpdate.Outcome): nothing recorded is a plain card change.
func paymentMethodOutcome(u *database.PaymentMethodUpdate) string {
	switch u.Outcome {
	case database.PaymentMethodUpdateRestored:
		return paymentMethodOutcomeRestored
	case database.PaymentMethodUpdateNotRestored:
		return paymentMethodOutcomeNotRestored
	}
	return paymentMethodOutcomeUpdated
}

// PaymentMethodUpdateStatusHandler serves GET /api/billing/payment-method-update: what became of the payment method
// update this team started last (RecordPaymentMethodUpdate). Mollie sends the person back to the same address
// whatever happened at its checkout, except an explicit cancel (copy deck §10.8.8), so the Billing page asks this
// before it says the method changed. The answer is {"state": "updated" | "pending" | "failed" | "none"}:
//
//   - updated when the claim ledger says the webhook stored it (the payment's mandate_update or dunning_cure event is
//     done), without asking Mollie, with `outcome`: "method_updated" for a plain card change, "plan_restored" when the
//     checkout also paid the open amount and the plan came back, "paid_not_restored" when it paid and nothing was
//     restored (paymentMethodOutcome);
//   - otherwise Mollie's status of the payment: failed, expired or canceled is "failed"; anything else, paid included,
//     is "pending" (paid but not stored is the webhook still to come or being retried);
//   - none when the team has no recorded update (it started none since migration 257).
//
// Mollie unreachable is a 502, never a state Pulse did not read.
func PaymentMethodUpdateStatusHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		ctx := c.Request.Context()
		c.Header("Cache-Control", "no-store")

		update, err := db.GetPaymentMethodUpdate(ctx, orgID)
		if err != nil {
			slog.Error("payment method update status: read failed", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the payment method update"})
			return
		}
		switch {
		case update == nil:
			c.JSON(http.StatusOK, gin.H{"state": paymentMethodNone})
			return
		case update.Stored:
			c.JSON(http.StatusOK, gin.H{"state": paymentMethodUpdated, "outcome": paymentMethodOutcome(update)})
			return
		}

		payment, err := billing.GlobalMollieClient().GetPayment(ctx, update.PaymentID)
		if err != nil || payment == nil {
			slog.Error("payment method update status: Mollie did not answer", "error", err, "orgID", orgID, "paymentID", update.PaymentID)
			c.JSON(http.StatusBadGateway, gin.H{"error": "Couldn't check the payment with Mollie"})
			return
		}
		switch payment.Status {
		case "failed", "expired", "canceled":
			c.JSON(http.StatusOK, gin.H{"state": paymentMethodFailed})
		default:
			c.JSON(http.StatusOK, gin.H{"state": paymentMethodPending})
		}
	}
}

// dunningOpenAmount is what a past-due workspace owes, VAT included: what its Mollie subscription charges, which is
// what the failed renewal tried to take (Pulse stores no renewal amount). 0 with no error when a card change has
// nothing to pay: the workspace is not past due, has no failure recorded, or has no subscription, and when its
// subscription is live (Mollie may still retry the renewal on it: design 10-12-2026, change 3). An unreadable
// subscription is an error, never an amount of 0 charged.
//
// A subscription Mollie has ended still states its amount, and that is still what is owed: Mollie retries a failed
// SEPA renewal for some days and ends a card subscription at its first decline, and the team's failed-payment window
// runs on to day 14. Paying the open amount then starts a new subscription on the new payment method
// (handleDunningCure). Until 06-12-2026 this case was a plain card change that charged nothing, so a team whose owner
// updated the card after Mollie's retries ran out still dropped to the free plan on day 14 (billing audit 06-12-2026,
// F15). Pulse's own tries of the renewal charge this same amount (billing.OpenAmount, the one definition).
func dunningOpenAmount(ctx context.Context, ob *database.OrganizationBilling) (int64, string, error) {
	if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || ob.BillingSubscriptionID == "" {
		return 0, "", nil
	}
	sched, err := billing.GlobalMollieClient().GetSubscription(ctx, ob.BillingCustomerID, ob.BillingSubscriptionID)
	if err != nil {
		return 0, "", fmt.Errorf("read subscription %s: %w", ob.BillingSubscriptionID, err)
	}
	if !sched.Ended() {
		// 🔴 Never the open amount while Mollie's subscription is live (design 10-12-2026, change 3): Mollie may retry the
		// failed renewal on it and both could be paid. UpdatePaymentMethodHandler ends it first
		// (endLiveSubscriptionForCardChange); one that reaches here live gets a plain card change.
		slog.Warn("update payment method: past due, and Mollie's subscription is live; a plain card change, no amount",
			"orgID", ob.OrganizationID, "subscriptionID", ob.BillingSubscriptionID, "mollieStatus", sched.Status)
		return 0, "", nil
	}
	slog.Info("update payment method: past due, and the subscription has ended; the open amount starts a new one",
		"orgID", ob.OrganizationID, "subscriptionID", ob.BillingSubscriptionID, "mollieStatus", sched.Status)
	cents, currency, ok := billing.OpenAmount(sched)
	if !ok {
		return 0, "", fmt.Errorf("subscription %s states no amount", ob.BillingSubscriptionID)
	}
	return cents, currency, nil
}

// CancelSubscriptionRequest is the body for POST /api/billing/cancel.
type CancelSubscriptionRequest struct {
	AtPeriodEnd *bool `json:"at_period_end"` // true = cancel at period end (default), false = cancel immediately
}

// CancelSubscriptionHandler cancels the organization's subscription.
//
// At period end: the Mollie subscription is canceled now to stop future charges,
// the org keeps its entitlements until cancel_effective_at (= current period
// end), and the lifecycle worker drops it to free at that time (P0-2). Immediate:
// the org drops to the free tier now.
func CancelSubscriptionHandler(db *database.Client, pageviewLimiter *ratelimit.PageviewLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")

		var req CancelSubscriptionRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "invalid request body")
			return
		}
		atPeriodEnd := true
		if req.AtPeriodEnd != nil {
			atPeriodEnd = *req.AtPeriodEnd
		}

		var planID string
		lockErr := db.WithBillingLock(c.Request.Context(), orgID, func(ctx context.Context) error {
			orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil || orgBilling == nil || orgBilling.BillingSubscriptionID == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no active subscription to cancel"})
				return errHandled
			}
			planID = orgBilling.PlanID

			// Cancel the Mollie subscription now (both paths). An already-canceled
			// subscription is tolerated; any other error aborts so we don't record
			// a cancel we couldn't actually stop at Mollie.
			if orgBilling.BillingCustomerID != "" && orgBilling.BillingSubscriptionID != "" {
				if err := billing.GlobalMollieClient().CancelSubscription(ctx,
					orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); err != nil && !isMollieAlreadyCanceled(err) {
					slog.Error("cancel: mollie cancel subscription failed", "error", err, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to cancel subscription"})
					return errHandled
				}
			}

			if atPeriodEnd {
				// Flag + stamp when the downgrade takes effect; clear any pending
				// plan change (P1-1). Entitlements untouched until the worker runs.
				// The org keeps its entitlements until the charge that will not now
				// happen would have. That boundary is the START of the scheduled
				// charge day in UTC — where the next period would have begun — not
				// its end; the two are different questions and period.go names both.
				effectiveAt := orgBilling.NextChargeOn.StartOfDayUTC()
				if effectiveAt.IsZero() {
					effectiveAt = time.Now()
				}
				if err := db.ApplyCancelAtPeriodEnd(ctx, orgID, effectiveAt); err != nil {
					slog.Error("cancel: apply cancel-at-period-end failed", "error", err, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to cancel subscription"})
					return errHandled
				}
			} else {
				// Immediate: status canceled + free entitlements now.
				if err := db.ApplyImmediateCancel(ctx, orgID, database.FreeEntitlements{
					PlanID:        freePlanID,
					PageviewLimit: billing.FreeEventLimit,
				}); err != nil {
					slog.Error("cancel: apply immediate cancel failed", "error", err, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to cancel subscription"})
					return errHandled
				}
				// Apply the free tier's HARD CEILING immediately so a canceled org
				// can't ingest without bound before the next UsageChecker cycle.
				// Deliberately the ceiling and not the free plan limit: cancelling a
				// subscription is not a reason to start destroying the customer's
				// pageviews, and their data is still theirs to export.
				if pageviewLimiter != nil {
					now := time.Now()
					freeEnt := billing.ResolveEntitlement(billing.EntitlementInputForRow(
						billingstate.StatusCanceled, billing.FreeEventLimit, ""))
					start, end, _ := billing.UsageWindow(now, nil)
					usage, err := getOrgPageviewUsage(ctx, db, orgID, start, end)
					if err == nil && usage >= freeEnt.HardCeiling {
						pageviewLimiter.SetOverHardLimit(ctx, orgID, usage, freeEnt.HardCeiling)
					}
				}
			}
			return nil
		})
		if lockErr != nil {
			if lockErr != errHandled {
				slog.Error("cancel: billing lock failed", "error", lockErr, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to cancel subscription"})
			}
			return
		}

		ctx := c.Request.Context()
		action := "subscription_cancel_at_period_end"
		if !atPeriodEnd {
			action = "subscription_canceled_immediate"
		}
		auditBillingAction(c, ctx, db, orgID, action, "subscription", map[string]interface{}{"at_period_end": atPeriodEnd})

		if notifPayload, err := json.Marshal(notifications.BillingSubscriptionCanceledPayload{PlanID: planID}); err == nil {
			linkURL := "/settings/organization/billing"
			linkLabel := "view_billing"
			if _, _, err := db.CreateAndFanoutEvent(ctx, orgID, notifications.BillingSubscriptionCanceled, notifPayload, &linkURL, &linkLabel, messaging.ProduceOpts{}); err != nil {
				slog.Error("cancel: fan out cancellation notification failed", "error", err, "orgID", orgID)
			}
		}

		c.JSON(http.StatusOK, gin.H{"ok": true, "at_period_end": atPeriodEnd})
	}
}

// ResumeSubscriptionHandler reactivates a subscription that was set to cancel.
// With Mollie, resuming a cancelled subscription requires creating a new Mollie subscription.
// If the subscription is fully cancelled (past period end), the user must go through checkout again.
func ResumeSubscriptionHandler(db *database.Client, cfg *config.Config, alerter *alerts.Alerter) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")

		lockErr := db.WithBillingLock(c.Request.Context(), orgID, func(ctx context.Context) error {
			orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil || orgBilling == nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no billing info"})
				return errHandled
			}

			// A fully-canceled subscription (past period end) must re-checkout.
			if orgBilling.SubscriptionStatus == billing.StatusCanceled {
				c.JSON(http.StatusOK, gin.H{"ok": true, "requires_checkout": true})
				return errHandled
			}

			// Resume is only meaningful for an active sub flagged to cancel at
			// period end; anything else is a no-op the client shouldn't have sent.
			if !orgBilling.CancelAtPeriodEnd || !billing.IsSubscribed(orgBilling.SubscriptionStatus) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "subscription is not scheduled to cancel"})
				return errHandled
			}

			// The price the subscription was created at: an agreed offer's renewal price, else the price list's.
			priceCents, ok, err := renewalPriceCents(ctx, db, orgBilling)
			if err != nil {
				slog.Error("mollie resume: failed to read the agreed offer", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resume subscription"})
				return errHandled
			}
			if !ok {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no price found for the current plan"})
				return errHandled
			}
			// Fail-closed like checkout (F-A10) — see the estimate handler.
			vatValid := false
			if orgBilling.VatID != "" {
				var vatErr error
				vatValid, _, vatErr = billing.ValidateVATNumber(orgBilling.BillingCountry, orgBilling.VatID)
				if !vatValid && vatErr != nil {
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": "VAT verification service is temporarily unavailable. Please try again in a few minutes."})
					return errHandled
				}
			}
			scenario := billing.DetermineVATScenario(orgBilling.BillingCountry, orgBilling.VatID, vatValid)
			_, _, totalCents := billing.ChargeForListPrice(priceCents, scenario, orgBilling.BillingCountry, cfg.VATOSSDestinationRates)

			mollieInterval := "1 month"
			if orgBilling.BillingInterval == "year" {
				mollieInterval = "12 months"
			}
			description := fmt.Sprintf("Pulse Analytics %s %s", orgBilling.PlanID, orgBilling.BillingInterval)
			webhookURL := cfg.MollieWebhookURL()

			// Re-create the Mollie subscription (the old one was canceled at cancel
			// time), starting on the date the next charge was already scheduled for
			// so there is no double charge and no gap.
			sched, err := billing.GlobalMollieClient().CreateSubscriptionWithStartDate(
				ctx, orgBilling.BillingCustomerID, totalCents, mollieInterval, description, webhookURL,
				orgBilling.NextChargeOn)
			if err != nil {
				slog.Error("mollie resume: failed to create subscription", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resume subscription"})
				return errHandled
			}

			// Clear cancel flags + pending change, set the new sub id, force active.
			if err := db.ApplyResume(ctx, orgID, sched.SubscriptionID); err != nil {
				// Same F-A28 seam as up/downgrade: the Mollie sub exists, the
				// local apply rolled back — divergence, counted and paged.
				metrics.BillingStateDivergence.Inc()
				if alerter != nil {
					alerter.FireAsync(alerts.Alert{
						Type:     alerts.BillingWebhookFailed,
						Severity: alerts.Critical,
						Title:    "Resume apply failed with orphaned Mollie subscription",
						Details:  fmt.Sprintf("Organization: %s\nOrphaned Mollie subscription: %s (manual compensation may be needed)\nError: %v", orgID, sched.SubscriptionID, err),
					})
				}
				slog.Error("resume: apply resume failed", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resume subscription"})
				return errHandled
			}
			return nil
		})
		if lockErr != nil {
			if lockErr != errHandled {
				slog.Error("resume: billing lock failed", "error", lockErr, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resume subscription"})
			}
			return
		}

		auditBillingAction(c, c.Request.Context(), db, orgID, "subscription_resumed", "subscription", nil)
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// planChangeResult is what a change-plan flow reports back to the outer handler:
// which HTTP status + body to write, whether GSC resync should fire, and the
// audit direction.
type planChangeResult struct {
	status    int
	body      gin.H
	direction string // "upgrade" | "downgrade" | "none"
	fireGSC   bool
}

// ChangePlanHandler updates the organization's subscription to a new plan/limit/interval.
//
// Grant-after-payment redesign (P0-1, P0-4): an upgrade requiring a proration
// charge no longer flips entitlements at request time. It records a pending plan
// change and returns 202 {pending:true}; the proration webhook applies the grant
// once the money confirms. Zero-net upgrades and downgrades apply synchronously
// (downgrades defer entitlement change to the next cycle as before). The whole
// flow runs under a per-org advisory lock so concurrent changes serialize.
func ChangePlanHandler(db *database.Client, cfg *config.Config, odooClient *billing.OdooClient, alerter *alerts.Alerter, triggerSync func(string), pageviewLimiter *ratelimit.PageviewLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")

		var req struct {
			PlanID   string `json:"plan_id" binding:"required"`
			Interval string `json:"interval" binding:"required"`
			Limit    int64  `json:"limit" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if _, ok := AllowlistString(req.PlanID, "plan_id", AllowedBillingPlanID); !ok {
			BadRequest(c, "plan_id must be one of: free, business")
			return
		}
		if _, ok := AllowlistString(req.Interval, "interval", AllowedBillingInterval); !ok {
			BadRequest(c, "interval must be one of: month, year")
			return
		}
		if req.Limit < PageviewLimitMin || req.Limit > PageviewLimitMax {
			BadRequest(c, "limit must be between "+strconv.FormatInt(PageviewLimitMin, 10)+" and "+strconv.FormatInt(PageviewLimitMax, 10))
			return
		}

		odoo := odoosync.Deps{DB: db, Cfg: cfg, OdooClient: odooClient, Alerter: alerter}

		var result planChangeResult
		lockErr := db.WithBillingLock(c.Request.Context(), orgID, func(ctx context.Context) error {
			orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil || orgBilling == nil || orgBilling.BillingSubscriptionID == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no active subscription to change; use checkout to subscribe"})
				return errHandled
			}
			if orgBilling.CancelAtPeriodEnd {
				c.JSON(http.StatusBadRequest, gin.H{"error": "subscription is set to cancel; undo cancellation first"})
				return errHandled
			}
			// A plan change already pending this cycle must complete (or fail and
			// clear) before another is accepted. Re-read under the lock so a second
			// concurrent downgrade cannot issue a second proration refund against the
			// same period.
			if orgBilling.PendingPlanID != "" {
				c.JSON(http.StatusConflict, gin.H{"error": "a plan change is already pending for this billing cycle"})
				return errHandled
			}

			ossEnabled := cfg.VATOSSDestinationRates
			// Fail-closed like checkout (F-A10) — see the estimate handler.
			vatValid := false
			if orgBilling.VatID != "" {
				var vatErr error
				vatValid, _, vatErr = billing.ValidateVATNumber(orgBilling.BillingCountry, orgBilling.VatID)
				if !vatValid && vatErr != nil {
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": "VAT verification service is temporarily unavailable. Please try again in a few minutes."})
					return errHandled
				}
			}
			scenario := billing.DetermineVATScenario(orgBilling.BillingCountry, orgBilling.VatID, vatValid)

			newInterval := req.Interval
			newPriceCents, ok := billing.GetPriceCentsOK(req.PlanID, req.Limit, newInterval)
			if !ok {
				c.JSON(http.StatusBadRequest, gin.H{"error": "no price found for this plan/limit/interval combination"})
				return errHandled
			}
			_, _, newTotalCents := billing.ChargeForListPrice(newPriceCents, scenario, orgBilling.BillingCountry, ossEnabled)

			// Same F-A22 rule as the estimate: an unpriced CURRENT plan refuses
			// rather than routing every change as an upgrade off a fabricated €0.
			// Priced as the estimate prices it: an accepted offer's team at its agreed renewal price (ruling D13).
			currentPriceCents, cok, perr := renewalPriceCents(ctx, db, orgBilling)
			if perr != nil {
				slog.Error("change plan: failed to read the agreed price", "error", perr, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the current price"})
				return errHandled
			}
			if !cok {
				c.JSON(http.StatusBadRequest, gin.H{"error": "your current plan has no self-service price; contact support to change it"})
				return errHandled
			}
			_, _, currentTotalCents := billing.ChargeForListPrice(currentPriceCents, scenario, orgBilling.BillingCountry, ossEnabled)

			if req.PlanID == orgBilling.PlanID && req.Limit == orgBilling.PageviewLimit && newInterval == orgBilling.BillingInterval {
				result = planChangeResult{status: http.StatusOK, body: gin.H{"ok": true, "direction": "none"}, direction: "none"}
				return nil
			}

			isDowngrade := newTotalCents < currentTotalCents ||
				(newTotalCents == currentTotalCents && (req.PlanID != orgBilling.PlanID || req.Limit != orgBilling.PageviewLimit || newInterval != orgBilling.BillingInterval))

			oldPlanID := orgBilling.PlanID

			if isDowngrade {
				if err := handleDowngrade(ctx, db, cfg, odoo, orgBilling, orgID, req.PlanID, req.Limit, newInterval, newTotalCents, scenario); err != nil {
					slog.Error("change plan: downgrade failed", "error", err, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to schedule downgrade"})
					return errHandled
				}
				result = planChangeResult{status: http.StatusOK, body: gin.H{"ok": true, "direction": "downgrade"}, direction: "downgrade"}
				return nil
			}

			res, err := handleUpgrade(ctx, db, cfg, alerter, orgBilling, orgID, req.PlanID, req.Limit, newInterval, newTotalCents, scenario)
			if err != nil {
				slog.Error("change plan: upgrade failed", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to upgrade plan"})
				return errHandled
			}
			res.direction = "upgrade"
			// GSC resync only fires for a tier upgrade that actually applied now
			// (synchronous zero-net). A pending upgrade fires it from the webhook
			// once the grant lands.
			res.fireGSC = !res.pending && plans.IsUpgrade(oldPlanID, req.PlanID)
			result = res.planChangeResult
			return nil
		})
		if lockErr != nil {
			if lockErr != errHandled {
				slog.Error("change plan: billing lock failed", "error", lockErr, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to change plan"})
			}
			return
		}

		ctx := c.Request.Context()
		if result.direction != "none" {
			auditBillingAction(c, ctx, db, orgID, "subscription_plan_changed", "subscription",
				map[string]interface{}{"plan_id": req.PlanID, "interval": req.Interval, "limit": req.Limit, "direction": result.direction})
			// Re-evaluate the hard-ceiling flag NOW rather than at the next 6h checker
			// tick. Without this, an org that upgraded specifically because it had hit
			// the ceiling stayed blocked for up to six hours after paying — the single
			// most predictable paid-tier support ticket in the product.
			//
			// It recomputes from committed state rather than blindly clearing, so it
			// cannot grant ahead of money: a pending (202) upgrade has changed nothing
			// in the database yet and this reads exactly that.
			refreshHardCeilingFlag(ctx, db, pageviewLimiter, orgID)
		}
		if result.fireGSC {
			go triggerGSCFullResync(context.Background(), db, orgID, triggerSync)
		}
		c.JSON(result.status, result.body)
	}
}

// handleDowngrade processes a plan downgrade. It runs inside the caller's advisory
// lock. Order (design §3.4): cancel old Mollie sub (already-canceled tolerated) →
// create the future-dated new sub → ONE tx that trims the period, sets the pending
// plan, and updates the sub id → then, after commit, attempt the yearly proration
// refund (refund failure alerts + audits, no silent drop) and mirror the credit
// note through the durable Odoo pipeline. Entitlements are NOT changed here — the
// lifecycle worker/renewal applies the smaller plan at the next cycle.
func handleDowngrade(
	ctx context.Context,
	db *database.Client,
	cfg *config.Config,
	odoo odoosync.Deps,
	orgBilling *database.OrganizationBilling,
	orgID, newPlanID string,
	newLimit int64,
	newInterval string,
	newTotalCents int64,
	scenario billing.VATScenario,
) error {
	// Cancel existing Mollie subscription to stop further automatic charges.
	// An already-canceled sub is fine; any other error aborts.
	if orgBilling.BillingCustomerID != "" && orgBilling.BillingSubscriptionID != "" {
		if err := billing.GlobalMollieClient().CancelSubscription(ctx,
			orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); err != nil && !isMollieAlreadyCanceled(err) {
			return fmt.Errorf("cancel old subscription: %w", err)
		}
	}

	now := time.Now()
	endOfMonth := time.Date(now.Year(), now.Month()+1, 0, 23, 59, 59, 0, now.Location())

	// Create the new future-dated Mollie subscription BEFORE the DB tx so its id is
	// known and the whole local state change commits atomically.
	mollieInterval := "1 month"
	if newInterval == "year" {
		mollieInterval = "12 months"
	}
	description := fmt.Sprintf("Pulse Analytics %s %s", newPlanID, newInterval)
	webhookURL := cfg.MollieWebhookURL()
	// The replacement subscription's first charge is the 1st of next month. It is a
	// calendar date end-to-end: proposed as one, echoed back as one, stored as one.
	firstOfNextMonthDate := billing.NewChargeDate(now.Year(), now.Month()+1, 1)
	sched, err := billing.GlobalMollieClient().CreateSubscriptionWithStartDate(
		ctx, orgBilling.BillingCustomerID, newTotalCents,
		mollieInterval, description, webhookURL, firstOfNextMonthDate)
	if err != nil {
		return fmt.Errorf("create new subscription: %w", err)
	}
	newSubID := sched.SubscriptionID

	// ONE tx: point next_charge_on at the replacement subscription's own schedule,
	// set the pending plan, update the sub id (status stays active).
	nextChargeOn := sched.NextChargeOn
	if nextChargeOn.IsZero() {
		nextChargeOn = firstOfNextMonthDate
	}
	if err := db.ApplyDowngradeSchedule(ctx, orgID, nextChargeOn, newPlanID, newLimit, newInterval, orgBilling.BillingCustomerID, newSubID); err != nil {
		// The old sub was canceled and a new Mollie sub now exists, but the DB
		// tx rolled back — money and state diverged. handleUpgrade's
		// structurally identical seam has had this metric + alert all along;
		// this one had neither (F-A28), so the org row pointed at a dead sub
		// while an unrecorded one charged, invisibly.
		metrics.BillingStateDivergence.Inc()
		if odoo.Alerter != nil {
			odoo.Alerter.FireAsync(alerts.Alert{
				Type:     alerts.BillingWebhookFailed,
				Severity: alerts.Critical,
				Title:    "Downgrade apply failed with orphaned Mollie subscription",
				Details:  fmt.Sprintf("Organization: %s\nOrphaned Mollie subscription: %s (manual compensation may be needed)\nThe previous subscription was canceled and the replacement created, but the DB apply rolled back.\nError: %v", orgID, newSubID, err),
			})
		}
		return fmt.Errorf("apply downgrade schedule: %w", err)
	}

	slog.Info("downgrade scheduled",
		"orgID", orgID, "newPlanID", newPlanID, "newInterval", newInterval,
		"effectiveDate", nextChargeOn.String(), "newSubscriptionID", newSubID)

	// Yearly proration refund, attempted AFTER the local schedule is committed so a
	// refund failure never leaves half-applied state. Refund failure is surfaced
	// via ops alert + audit log (no credit note, human follows up — no silent drop).
	if orgBilling.BillingInterval == "year" && orgBilling.LastPaymentID != "" {
		actualPaidCents := resolveActualPaidCents(ctx, db, orgBilling, scenario, cfg.VATOSSDestinationRates)
		refundCents := calcYearlyRefund(orgBilling.NextChargeOn.StartOfDayUTC(), endOfMonth, actualPaidCents)
		if refundCents > 0 {
			issueDowngradeRefund(ctx, db, odoo, orgBilling, orgID, refundCents)
		}
	}
	return nil
}

// issueDowngradeRefund attempts the Mollie refund and, on success, mirrors a
// credit note and kicks its Odoo sync. On failure it fires an ops alert and
// writes an audit log so a human can reconcile — it never silently drops.
func issueDowngradeRefund(
	ctx context.Context,
	db *database.Client,
	odoo odoosync.Deps,
	orgBilling *database.OrganizationBilling,
	orgID string,
	refundCents int64,
) {
	refundID, err := billing.GlobalMollieClient().RefundPayment(ctx,
		orgBilling.LastPaymentID, refundCents, "Plan downgrade proration refund")
	if err != nil {
		slog.Error("downgrade: refund payment failed", "error", err, "orgID", orgID, "amount", refundCents)
		// The alerter lives on the webhook deps, not the request path; the audit
		// log + Error-level slog are the durable signals a human reconciles from.
		details := map[string]interface{}{"amount_cents": refundCents, "payment_id": orgBilling.LastPaymentID, "error": err.Error()}
		if err := db.InsertAuditLog(ctx, orgID, nil, nil, "billing_refund_failed", "subscription", details); err != nil {
			slog.Error("downgrade: audit refund failure failed", "error", err, "orgID", orgID)
		}
		return
	}

	// Pin the credit note's VAT scenario + billing country to the ACTUAL-PAID
	// invoice this refund reverses (§5): the same invoice mirror row
	// resolveActualPaidCents reads, keyed on the last payment id. A credit note must
	// reduce the same VAT grid the original invoice booked, even if the org's
	// country/VAT-validity has since changed. When no original mirror exists it
	// recomputes from the org's stored (checkout-validated) VAT id, not the
	// request-time scenario (logged Warning).
	scenario, country := pinnedDowngradeRefundScenario(ctx, db, orgBilling)

	// Split the gross refund into net + VAT using the shared helper (replaces the
	// hardcoded /121), at the same destination-aware rate the charge used. Credit
	// note amounts are negative.
	ossEnabled := odoo.Cfg != nil && odoo.Cfg.VATOSSDestinationRates
	baseCents, vatCents := billing.SplitGrossVAT(refundCents, scenario, country, ossEnabled)
	// 🔴 KEYED ON MOLLIE'S REFUND ID, exactly like the webhook path.
	//
	// This used to be `refund_<paymentID>_<unixTimestamp>` — a second, different
	// convention for the same economic object, which the webhook then had to
	// pattern-match with a `LIKE` prefix. That match is what made a downgrade
	// refund poison the payment: afterwards the FIRST manual refund on it was
	// dropped as "already booked". One convention, so there is nothing to match.
	//
	// It also means the webhook recognises this refund by its id when Mollie
	// reports it back, instead of inferring it from a name shape.
	refundProviderID := refundMirrorKey(refundID)
	// Refunds carry no service period, so period columns stay NULL.
	if err := db.UpsertInvoiceMirrorInput(ctx, orgID, database.InvoiceMirrorInput{
		ProviderPaymentID: refundProviderID,
		AmountCents:       int(-baseCents),
		VATCents:          int(-vatCents),
		TotalCents:        int(-refundCents),
		Currency:          "EUR",
		Status:            "refunded",
		DocumentType:      "credit_note",
		BillingCountry:    country,
		VATScenario:       billing.VATScenarioString(scenario),
		OdooSyncStatus:    "pending",
		SourcePaymentID:   orgBilling.LastPaymentID,
	}); err != nil {
		slog.Error("downgrade: failed to create credit note mirror", "error", err, "orgID", orgID)
		return
	}
	// Mollie refund succeeded and the credit note is booked: one downgrade refund.
	// A downgrade proration is pulse refunding itself — never a dashboard action.
	metrics.BillingRefunds.WithLabelValues("downgrade", "pulse").Inc()

	// The Odoo InvoiceData uses partner/address fields off the org billing row but
	// the PINNED scenario + country resolved above, so account/tax/legal mentions
	// follow the original invoice, not the org's current details.
	invoiceData := invoiceDataFromBilling(orgBilling, refundProviderID,
		baseCents, vatCents, refundCents, "Plan downgrade proration refund", scenario, time.Now(), nil, nil)
	invoiceData.Country = country
	odoo.Kick(odoosync.Job{
		OrgID:             orgID,
		ProviderPaymentID: refundProviderID,
		Invoice:           invoiceData,
		IsCreditNote:      true,
		AmountCents:       refundCents,
		Description:       "Plan downgrade proration refund",
	})
}

// pinnedDowngradeRefundScenario resolves the VAT scenario + billing country a
// downgrade credit note must inherit from the actual-paid invoice it reverses
// (§5). It looks up the invoice mirror keyed on the org's last payment id — the
// same row resolveActualPaidCents reads — and returns that row's pinned values.
// When no original mirror exists (e.g. a legacy charge without a mirror), it falls
// back to a VIES-free scenario recomputed from the org's current country and its
// STORED VAT id (validated at checkout) and logs a Warning. Trusting the stored
// VAT id keeps an EU B2B reverse charge as reverse charge instead of silently
// downgrading the credit note to domestic 21%; no live VIES call is made.
func pinnedDowngradeRefundScenario(ctx context.Context, db *database.Client, orgBilling *database.OrganizationBilling) (billing.VATScenario, string) {
	if orgBilling.LastPaymentID != "" {
		original, err := db.GetInvoiceMirrorByPaymentID(ctx, orgBilling.LastPaymentID)
		if err != nil {
			slog.Error("downgrade: resolve original invoice for scenario pin failed", "error", err, "orgID", orgBilling.OrganizationID, "paymentID", orgBilling.LastPaymentID)
		} else if original != nil {
			return billing.ParseVATScenario(original.VATScenario), original.BillingCountry
		}
	}
	slog.Warn("downgrade: no original invoice mirror to pin VAT scenario, recomputing from stored VAT id without VIES",
		"orgID", orgBilling.OrganizationID, "paymentID", orgBilling.LastPaymentID)
	return billing.DetermineVATScenario(orgBilling.BillingCountry, orgBilling.VatID, orgBilling.VatID != ""), orgBilling.BillingCountry
}

// calcUpgradeCredit computes the unused-period credit in EUR cents for a prorated upgrade, now: the amount the customer
// already paid for the remaining days of the current period (billing.UpgradeCredit, which an upgrade's retries are
// priced with too).
func calcUpgradeCredit(orgBilling *database.OrganizationBilling, currentTotalCents int64) int64 {
	return billing.UpgradeCredit(orgBilling.NextChargeOn, orgBilling.BillingInterval, currentTotalCents, time.Now())
}

// upgradeResult reports the outcome of an upgrade back to ChangePlanHandler.
type upgradeResult struct {
	planChangeResult
	pending bool
}

// handleUpgrade processes a plan upgrade using the grant-after-payment model
// (design §3.3). It runs inside the caller's advisory lock and re-uses the
// already-validated new plan totals.
//
//   - netCharge > 0: record a pending plan change and charge the proration via a
//     one-off recurring payment carrying plan/interval/limit in metadata. NO
//     entitlement change, NO old-sub cancel, NO new sub yet — all of that happens
//     in the proration-paid webhook. Responds 202 {ok:true, pending:true}.
//   - netCharge == 0: nothing to charge, so apply synchronously — cancel the old
//     sub, create the new future-dated sub, ApplyUpgrade. Responds 200 {pending:false}.
//
// The credit is computed from the ACTUAL paid amount (resolveActualPaidCents), not
// the catalog price (P2-17), so a customer who upgraded mid-cycle isn't over-credited.
func handleUpgrade(
	ctx context.Context,
	db *database.Client,
	cfg *config.Config,
	alerter *alerts.Alerter,
	orgBilling *database.OrganizationBilling,
	orgID, newPlanID string,
	newLimit int64,
	newInterval string,
	newTotalCents int64,
	scenario billing.VATScenario,
) (upgradeResult, error) {
	webhookURL := cfg.MollieWebhookURL()

	// Credit = unused portion of what was ACTUALLY paid for the current period. The billing pass prices a retry of this
	// charge with the same two functions (billing.UpgradeCredit, billing.UpgradeCharge), at the retry's own moment.
	actualPaidCents := resolveActualPaidCents(ctx, db, orgBilling, scenario, cfg.VATOSSDestinationRates)
	creditCents := calcUpgradeCredit(orgBilling, actualPaidCents)
	netChargeCents := billing.UpgradeCharge(newTotalCents, creditCents)

	mollieInterval := "1 month"
	if newInterval == "year" {
		mollieInterval = "12 months"
	}
	description := fmt.Sprintf("Pulse Analytics %s %s", newPlanID, newInterval)

	if netChargeCents > 0 {
		// Grant-after-payment: record the pending change and charge the proration.
		// The proration webhook cancels the old sub, creates the new sub, and applies
		// the grant. Metadata carries everything the webhook needs; a retry of this
		// charge carries the same (billing.UpgradePaymentMetadata).
		if err := db.SetPendingPlanChange(ctx, orgID, newPlanID, newLimit, newInterval); err != nil {
			return upgradeResult{}, fmt.Errorf("set pending plan: %w", err)
		}
		paymentID, err := billing.GlobalMollieClient().CreateRecurringPayment(ctx,
			orgBilling.BillingCustomerID, "", netChargeCents,
			billing.UpgradePaymentDescription(newPlanID),
			webhookURL, billing.UpgradePaymentMetadata(orgID, newPlanID, newInterval, newLimit))
		if err != nil {
			// Roll back the pending change we just set so a failed charge doesn't
			// leave a phantom pending upgrade.
			if cerr := db.ClearPendingPlanChange(ctx, orgID); cerr != nil {
				slog.Error("upgrade: clear pending after charge failure failed", "error", cerr, "orgID", orgID)
			}
			return upgradeResult{}, fmt.Errorf("create prorated payment: %w", err)
		}
		// The charge the pending upgrade now waits on (migration 301): when it fails, the payment webhook schedules a
		// retry only for this payment. Under the caller's billing lock, so its webhook cannot be processed before this
		// is written. The charge exists whatever this write does: a failed write is logged, and the webhook then
		// recognises the upgrade's first charge by its metadata instead.
		if recorded, rerr := db.RecordUpgradePayment(ctx, orgID, 0, paymentID); rerr != nil || !recorded {
			slog.Error("upgrade: could not record the charge the pending upgrade waits on",
				"error", rerr, "recorded", recorded, "orgID", orgID, "paymentID", paymentID)
		}
		slog.Info("upgrade pending payment confirmation",
			"orgID", orgID, "newPlanID", newPlanID, "newInterval", newInterval,
			"netCharge", netChargeCents, "credit", creditCents, "paymentID", paymentID)
		return upgradeResult{
			planChangeResult: planChangeResult{status: http.StatusAccepted, body: gin.H{"ok": true, "pending": true}},
			pending:          true,
		}, nil
	}

	// netCharge == 0: apply synchronously (nothing to collect).
	if orgBilling.BillingCustomerID != "" && orgBilling.BillingSubscriptionID != "" {
		if err := billing.GlobalMollieClient().CancelSubscription(ctx,
			orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); err != nil && !isMollieAlreadyCanceled(err) {
			return upgradeResult{}, fmt.Errorf("cancel old subscription: %w", err)
		}
	}

	// Proposed first charge for the replacement subscription; Mollie's echo is what
	// gets stored.
	proposedNextCycle := billing.AddIntervalDate(billing.ChargeDateFromTime(time.Now()), newInterval)
	sched, err := billing.GlobalMollieClient().CreateSubscriptionWithStartDate(
		ctx, orgBilling.BillingCustomerID, newTotalCents,
		mollieInterval, description, webhookURL, proposedNextCycle)
	if err != nil {
		return upgradeResult{}, fmt.Errorf("create new subscription: %w", err)
	}
	newSubID := sched.SubscriptionID

	if err := db.ApplyUpgrade(ctx, database.UpgradeInput{
		OrgID:          orgID,
		CustomerID:     orgBilling.BillingCustomerID,
		SubscriptionID: newSubID,
		PlanID:         newPlanID,
		Interval:       newInterval,
		PageviewLimit:  newLimit,
		NextChargeOn:   sched.NextChargeOn,
		// No LastPaymentID / invoice here: nothing was charged.
	}); err != nil {
		// The old sub was canceled and a new Mollie sub now exists, but the DB tx
		// rolled back — state and money have diverged silently. Fire a Critical
		// alert naming the orphaned sub for manual compensation (mirrors
		// failClaimWithSub's shape) before surfacing the error.
		//
		// Counted OUTSIDE the alerter nil-guard below, deliberately: the divergence
		// happened whether or not an alerter was configured to report it, and this
		// counter is what PulseBillingStateDivergence keys on.
		metrics.BillingStateDivergence.Inc()
		if alerter != nil {
			alerter.FireAsync(alerts.Alert{
				Type:     alerts.BillingWebhookFailed,
				Severity: alerts.Critical,
				Title:    "Upgrade apply failed with orphaned Mollie subscription",
				Details: fmt.Sprintf("Organization: %s\nOrphaned Mollie subscription: %s (manual compensation may be needed)\nThe previous subscription was canceled and the new one created, but the DB apply rolled back.\nError: %v",
					orgID, newSubID, err),
			})
		}
		return upgradeResult{}, fmt.Errorf("apply upgrade: %w", err)
	}

	slog.Info("upgrade applied immediately (zero net charge)",
		"orgID", orgID, "newPlanID", newPlanID, "newInterval", newInterval,
		"newSubscriptionID", newSubID, "credit", creditCents)
	return upgradeResult{
		planChangeResult: planChangeResult{status: http.StatusOK, body: gin.H{"ok": true, "pending": false, "direction": "upgrade"}},
	}, nil
}

// calcYearlyRefund computes the proration refund in EUR cents for a yearly plan downgrade.
// Uses day-based proration: (remaining_days / 365) × actualPaidCents.
// actualPaidCents must be the real amount from the last payment (not the catalog price),
// so the refund never exceeds what was charged — critical for prorated upgrades.
func calcYearlyRefund(periodEnd time.Time, endOfMonth time.Time, actualPaidCents int64) int64 {
	remainingDays := int(periodEnd.Sub(endOfMonth).Hours() / 24)
	if remainingDays <= 0 || actualPaidCents <= 0 {
		return 0
	}

	refund := float64(actualPaidCents) * float64(remainingDays) / 365.0
	return int64(math.Round(refund))
}

// resolveActualPaidCents looks up the real amount paid for the current billing
// period from the invoice mirror (keyed on the last payment id). Falls back to the
// catalog price with VAT when no invoice is found (e.g. legacy Stripe rows without
// a mirror — documented deferral; those get catalog-based credit). The fallback is
// deliberately the mirror by last payment id, then the catalog — never a €0 that
// would over-credit an upgrade.
//
// Explicit-OK variant (F-A22). A miss keeps the documented under-credit stance (€0 credit, never an invented price) as a
// stated decision with a log line, not a sentinel ambiguity. The agreed renewal price under an accepted offer (a custom
// size has no catalog price), else the catalog's. It is billing.ActualPaidCents, which an upgrade's retries are priced
// with too.
func resolveActualPaidCents(ctx context.Context, db *database.Client, orgBilling *database.OrganizationBilling, scenario billing.VATScenario, ossEnabled bool) int64 {
	return billing.ActualPaidCents(ctx, db, orgBilling, scenario, ossEnabled)
}

// ---------- Settings ----------

// UpdateBillingSettingsRequest is the body for PATCH /api/billing/settings.
//
// No billing email field (R138, 07-12-2026): a dashboard loaded before the change still sends the key, and the JSON
// decoder drops it, so it changes nothing and is refused by nothing.
type UpdateBillingSettingsRequest struct {
	BusinessName *string `json:"business_name"`
	Country      *string `json:"country"`
	VatID        *string `json:"vat_id"`
	Address      *string `json:"address"`
	City         *string `json:"city"`
	PostalCode   *string `json:"postal_code"`
}

// UpdateBillingSettingsHandler updates billing-level settings for the organization.
func UpdateBillingSettingsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID := c.GetString("organizationID")
		ctx := c.Request.Context()

		var req UpdateBillingSettingsRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		// Enforce input length/format caps on every provided field (P2-23).
		if msg := validateSettingsCaps(&req); msg != "" {
			BadRequest(c, msg)
			return
		}

		if req.BusinessName != nil {
			name := strings.TrimSpace(*req.BusinessName)
			if err := db.UpdateOrgBusinessName(ctx, orgID, name); err != nil {
				slog.Error("failed to update business name", "error", err, "orgID", orgID)
			}
		}
		if req.Country != nil || req.VatID != nil {
			// Resolve the country+VAT pair being written, from the request or
			// the stored row for whichever half is absent.
			var stored *database.OrganizationBilling
			if req.Country == nil || req.VatID == nil {
				var gerr error
				stored, gerr = db.GetOrganizationBilling(ctx, orgID)
				if gerr != nil {
					slog.Error("settings: read billing for country/vat update failed", "error", gerr, "orgID", orgID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update billing details"})
					return
				}
			}
			country := ""
			if req.Country != nil {
				country = strings.TrimSpace(*req.Country)
			} else if stored != nil {
				country = stored.BillingCountry
			}
			vatID := ""
			if req.VatID != nil {
				vatID = strings.TrimSpace(*req.VatID)
			} else if stored != nil {
				vatID = stored.VatID
			}
			// A NEW VAT id validates before it persists (F-A33): both refund
			// paths treat any non-empty stored id as "validated at checkout",
			// so an unvalidated write here yields reverse-charge credit notes
			// against 21%-VAT invoices. Fail-closed on a VIES outage; an id
			// that VIES rejects refuses with a 400. Clearing (empty) and
			// country-only changes need no VIES.
			if req.VatID != nil && vatID != "" {
				vatValid, _, vatErr := billing.ValidateVATNumber(country, vatID)
				if !vatValid && vatErr != nil {
					c.JSON(http.StatusServiceUnavailable, gin.H{
						"error": "VAT verification service is temporarily unavailable. Please try again in a few minutes.",
					})
					return
				}
				if !vatValid {
					BadRequest(c, "The VAT ID failed verification. Correct it, or clear it.")
					return
				}
			}
			// Surfaced, never swallowed — a failed write reported as saved is
			// the F-A5 half of the stack that lied twice.
			if err := db.UpdateBillingDetails(ctx, orgID, country, vatID); err != nil {
				slog.Error("failed to update billing details", "error", err, "orgID", orgID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update billing details"})
				return
			}
		}
		if req.Address != nil || req.City != nil || req.PostalCode != nil {
			orgBilling, _ := db.GetOrganizationBilling(ctx, orgID)
			if orgBilling != nil {
				address := orgBilling.BillingAddress
				city := orgBilling.BillingCity
				postalCode := orgBilling.BillingPostalCode
				if req.Address != nil {
					address = strings.TrimSpace(*req.Address)
				}
				if req.City != nil {
					city = strings.TrimSpace(*req.City)
				}
				if req.PostalCode != nil {
					postalCode = strings.TrimSpace(*req.PostalCode)
				}
				if err := db.UpdateBillingAddress(ctx, orgID, address, city, postalCode); err != nil {
					slog.Error("failed to update billing address", "error", err, "orgID", orgID)
				}
			}
		}

		// Sync all billing details to Odoo partner. No email (R143): the partner keeps the address it holds.
		if updated, err := db.GetOrganizationBilling(ctx, orgID); err == nil && updated != nil && updated.OdooPartnerID != nil {
			go billing.UpdateOdooPartner(*updated.OdooPartnerID,
				updated.BusinessName,
				updated.BillingCountry, updated.VatID,
				updated.BillingAddress, updated.BillingCity, updated.BillingPostalCode)
		}

		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// ---------- GSC helpers (shared with change plan) ----------

// triggerGSCFullResync marks all GSC connections for the org as needing a full re-sync.
func triggerGSCFullResync(ctx context.Context, db *database.Client, orgID string, triggerSync func(string)) {
	siteIDs, err := db.MarkGSCConnectionsForFullSync(ctx, orgID)
	if err != nil {
		slog.Error("failed to mark gsc connections for full sync", "error", err, "org_id", orgID)
		return
	}
	for _, siteID := range siteIDs {
		triggerSync(siteID)
	}
	if len(siteIDs) > 0 {
		slog.Info("triggered gsc full re-sync after plan change", "org_id", orgID, "sites", len(siteIDs))
	}
}

// formatLimit formats a pageview limit as a human-readable string.
func formatLimit(limit int64) string {
	if limit >= 1000000 {
		return fmt.Sprintf("%.1fM", float64(limit)/1000000)
	}
	if limit >= 1000 {
		return fmt.Sprintf("%dK", limit/1000)
	}
	return fmt.Sprintf("%d", limit)
}

var _ = formatLimit // suppress unused warning (may be used in tests)

// checkoutLimitMax is the largest event limit a checkout or its estimate accepts: the price list's top size, or with an
// offer the offers' guard (billing.OfferEventLimitMax): an offer may carry a size the list does not hold (step 7), and
// the request may then name only the offer's own size, which the handler checks against the offer.
func checkoutLimitMax(offerID string) int64 {
	if offerID != "" {
		return billing.OfferEventLimitMax
	}
	return PageviewLimitMax
}

// renewalPriceCents is the price, with Belgian VAT, that the team's subscription renews at: the accepted offer's renewal
// price when the subscription was created at one (organization_billing.agreed_offer_id), else the price list's for its
// plan, limit and interval. ok is false when the price list holds no such combination. A recorded agreement whose offer
// cannot be read is an error, never a quiet fall back to the list price: that would charge the team more than agreed.
// It is billing.RenewalPriceCents, which the billing pass prices an upgrade's retry with too.
func renewalPriceCents(ctx context.Context, db billing.OfferReader, ob *database.OrganizationBilling) (int64, bool, error) {
	return billing.RenewalPriceCents(ctx, db, ob)
}
