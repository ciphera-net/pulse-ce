//go:build !community

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// Offers end to end on the money paths (migration 286): checkout charges the offer's first price, the first payment's
// webhook creates the subscription at its renewal price and books the invoice as the list price minus a discount, and
// Warden's make/preview/withdraw refuse what billing could not honour.

const billingOfferOperator = "22222222-2222-4222-8222-222222222222"

func makeTestOffer(t *testing.T, db *database.Client, orgID string, first, renewal int64) *database.BillingOffer {
	t.Helper()
	list := int64(29000)
	o, err := db.CreateBillingOffer(context.Background(), database.BillingOffer{
		OrganizationID: orgID, PlanID: "business", EventLimit: 250000, Interval: "year",
		FirstPriceCents: first, RenewalPriceCents: renewal, ListPriceCents: &list,
		AcceptBy:  billingstate.ChargeDateFromTime(time.Now().UTC().AddDate(0, 0, 20)),
		CreatedBy: billingOfferOperator,
	})
	if err != nil {
		t.Fatalf("create offer: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM billing_offers WHERE organization_id = $1`, orgID)
	})
	return o
}

func postOfferCheckout(t *testing.T, router *gin.Engine, offerID string, limit int64) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{
		"plan_id": "business", "interval": "year", "limit": %d, "country": "ES",
		"billing_email": "offer@example.com", "business_name": "Offer SL",
		"address": "Calle 1", "city": "Valencia", "postal_code": "46001",
		"return_to": "billing", "offer_id": %q
	}`, limit, offerID)
	req := httptest.NewRequest(http.MethodPost, "/checkout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestBillingOfferCheckout_ChargesTheFirstPrice(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	offer := makeTestOffer(t, db, orgID, 25000, 29000)
	m := &mockMollie{}
	withMollie(t, m)

	w := postOfferCheckout(t, checkoutGuardRouter(db, orgID), offer.ID, 250000)
	if w.Code != http.StatusOK {
		t.Fatalf("checkout: %d %s", w.Code, w.Body.String())
	}
	// A buyer without a VAT number pays the offer price as typed, VAT included.
	if m.firstPaymentAmountCents != 25000 {
		t.Errorf("first payment = %d cents, want 25000", m.firstPaymentAmountCents)
	}
	if m.firstPaymentMetadata["offer_id"] != offer.ID {
		t.Errorf("metadata offer_id = %q, want %q", m.firstPaymentMetadata["offer_id"], offer.ID)
	}
	if !strings.HasSuffix(m.firstPaymentRedirectURL, "/settings/organization/billing?from=checkout") {
		t.Errorf("redirect = %q, want the billing page", m.firstPaymentRedirectURL)
	}
}

func TestBillingOfferCheckout_RefusesWhatTheOfferDoesNotAllow(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	offer := makeTestOffer(t, db, orgID, 25000, 29000)
	withMollie(t, &mockMollie{})
	router := checkoutGuardRouter(db, orgID)

	if w := postOfferCheckout(t, router, offer.ID, 500000); w.Code != http.StatusBadRequest {
		t.Errorf("another size: %d, want 400", w.Code)
	}
	otherTeam := webhookOrgID(t)
	seedCheckoutOrg(t, db, otherTeam)
	if w := postOfferCheckout(t, checkoutGuardRouter(db, otherTeam), offer.ID, 250000); w.Code != http.StatusNotFound {
		t.Errorf("another team's offer: %d, want 404", w.Code)
	}
	if done, err := db.WithdrawBillingOffer(context.Background(), orgID, offer.ID, billingOfferOperator); err != nil || !done {
		t.Fatalf("withdraw: %v %v", done, err)
	}
	if w := postOfferCheckout(t, router, offer.ID, 250000); w.Code != http.StatusConflict {
		t.Errorf("withdrawn offer: %d, want 409", w.Code)
	}
}

func TestBillingOfferWebhook_SubscriptionAtTheRenewalPrice(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	offer := makeTestOffer(t, db, orgID, 25000, 29000)
	paymentID := "tr_offer_" + orgID

	var subAmount int64
	m := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID: paymentID, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "250.00"},
				Metadata: map[string]interface{}{
					"org_id": orgID, "plan_id": "business", "interval": "year", "limit": "250000",
					"country": "ES", "offer_id": offer.ID,
				},
			}
			p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_wh", mollie.FirstSequence
			return p, nil
		},
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			subAmount = amountCents
			return billing.MollieSchedule{SubscriptionID: "sub_offer", Status: "active", NextChargeOn: startDate}, nil
		},
	}
	billing.SetMollieClientForTest(m)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", w.Code, w.Body.String())
	}
	if subAmount != 29000 {
		t.Errorf("subscription amount = %d cents, want the renewal price 29000", subAmount)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.AgreedOfferID != offer.ID || ob.PlanID != "business" || ob.PageviewLimit != 250000 {
		t.Fatalf("billing row = %+v, %v", ob, err)
	}
	got, _ := db.GetBillingOffer(ctx, offer.ID)
	if got.Status != billing.OfferStatusAccepted || got.AcceptedPaymentID != paymentID {
		t.Errorf("offer = %s / %s, want accepted by %s", got.Status, got.AcceptedPaymentID, paymentID)
	}
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("invoice row: %v", err)
	}
	if mirror.DiscountNetCents != -3306 || mirror.AmountCents != 20661 || mirror.VATCents != 4339 || mirror.TotalCents != 25000 {
		t.Errorf("invoice row = net %d vat %d total %d discount %d, want 20661/4339/25000/-3306",
			mirror.AmountCents, mirror.VATCents, mirror.TotalCents, mirror.DiscountNetCents)
	}
}

func offerAdminRouter(db *database.Client) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cfg := &config.Config{}
	r.POST("/orgs/:id/offers", AdminMakeOfferHandler(db, cfg))
	r.POST("/orgs/:id/offers/preview", AdminPreviewOfferHandler(db, cfg))
	r.GET("/orgs/:id/offers", AdminListOffersHandler(db))
	r.POST("/orgs/:id/offers/:offerId/withdraw", AdminWithdrawOfferHandler(db))
	return r
}

func offerAdminCall(t *testing.T, r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(OperatorIDHeader, billingOfferOperator)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func offerBody(first, renewal int64) string {
	return fmt.Sprintf(`{"plan_id":"business","event_limit":250000,"billing_interval":"year","first_price_cents":%d,"renewal_price_cents":%d,"accept_by":%q}`,
		first, renewal, time.Now().UTC().AddDate(0, 0, 20).Format("2006-01-02"))
}

func TestBillingOfferAdmin_MakePreviewWithdraw(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM billing_offers WHERE organization_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM org_audit_log WHERE org_id = $1`, orgID)
	})
	r := offerAdminRouter(db)
	base := "/orgs/" + orgID + "/offers"

	// A price the invoice cannot draw to the cent is refused with the nearest that can.
	w := offerAdminCall(t, r, http.MethodPost, base+"/preview", offerBody(21000, 29000))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "€209 or €211 would work") {
		t.Fatalf("€210 preview: %d %s", w.Code, w.Body.String())
	}
	// Above the list price, and both prices at the list price, are refused.
	if w := offerAdminCall(t, r, http.MethodPost, base+"/preview", offerBody(30000, 29000)); w.Code != http.StatusBadRequest {
		t.Errorf("above list: %d", w.Code)
	}
	if w := offerAdminCall(t, r, http.MethodPost, base+"/preview", offerBody(29000, 29000)); w.Code != http.StatusBadRequest {
		t.Errorf("no discount at all: %d", w.Code)
	}

	// The preview shows the invoice for a buyer who pays VAT.
	w = offerAdminCall(t, r, http.MethodPost, base+"/preview", offerBody(25000, 29000))
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
	var preview struct {
		Offer        OfferView       `json:"offer"`
		InvoiceFirst *InvoicePreview `json:"invoice_first"`
		Renewal      *InvoicePreview `json:"invoice_renewal"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if preview.InvoiceFirst == nil || preview.InvoiceFirst.TotalCents != 25000 || preview.InvoiceFirst.DiscountNetCents != -3306 || preview.Renewal != nil {
		t.Errorf("preview invoices = %+v / %+v", preview.InvoiceFirst, preview.Renewal)
	}
	if preview.Offer.First.BusinessPrice != 20661 || preview.Offer.List == nil || preview.Offer.List.Price != 29000 {
		t.Errorf("preview prices = %+v", preview.Offer)
	}
	// A renewal price left out is the list price.
	w = offerAdminCall(t, r, http.MethodPost, base+"/preview", strings.Replace(offerBody(25000, 0), `,"renewal_price_cents":0`, "", 1))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"renewal":{"price":29000`) {
		t.Errorf("preview without a renewal price: %d %s", w.Code, w.Body.String())
	}

	// Make it; a second open offer is refused; withdraw it; withdrawing again is refused.
	w = offerAdminCall(t, r, http.MethodPost, base, offerBody(25000, 29000))
	if w.Code != http.StatusCreated {
		t.Fatalf("make: %d %s", w.Code, w.Body.String())
	}
	var made struct {
		Offer AdminOfferView `json:"offer"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &made)
	if made.Offer.CreatedBy != billingOfferOperator || made.Offer.Status != "open" {
		t.Fatalf("made = %+v", made.Offer)
	}
	// The second offer's price must itself pass CheckOfferPrice (€248 against €290 splits exactly; €249 does not), or
	// the price refusal (400) answers before the one-open-offer rule is reached.
	if w := offerAdminCall(t, r, http.MethodPost, base, offerBody(24800, 29000)); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"offer_open"`) {
		t.Errorf("second open offer: %d %s, want 409 offer_open", w.Code, w.Body.String())
	}
	if w := offerAdminCall(t, r, http.MethodPost, base+"/"+made.Offer.ID+"/withdraw", ""); w.Code != http.StatusOK {
		t.Errorf("withdraw: %d %s", w.Code, w.Body.String())
	}
	if w := offerAdminCall(t, r, http.MethodPost, base+"/"+made.Offer.ID+"/withdraw", ""); w.Code != http.StatusConflict {
		t.Errorf("withdraw twice: %d, want 409", w.Code)
	}
	w = offerAdminCall(t, r, http.MethodGet, base, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"withdrawn"`) {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
}

// A team that already pays through a live subscription cannot be made an offer: it is accepted at checkout.
func TestBillingOfferAdmin_RefusesASubscribedTeam(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDate{})
	w := offerAdminCall(t, offerAdminRouter(db), http.MethodPost, "/orgs/"+orgID+"/offers", offerBody(25000, 29000))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "team_subscribed") {
		t.Fatalf("subscribed team: %d %s", w.Code, w.Body.String())
	}
}
