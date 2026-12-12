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
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
)

// Custom offers (step 7 of an internal note; rulings D11 to D13,
// 03-12-2026): a size the price list does not hold, or a site limit above the plan's. Its renewal price stands in for
// the missing list price (D11), its site limit holds while the team pays at it (D12), and the team may change to any
// list plan by itself, priced from the agreement (D13).

// offersByID answers GetBillingOffer from a map (nil: no such offer).
type offersByID map[string]*database.BillingOffer

func (f offersByID) GetBillingOffer(_ context.Context, id string) (*database.BillingOffer, error) {
	return f[id], nil
}

// MUTATION CHECK: return the plan's limit whatever the agreement says, and the accepted offer's 60 reads 25; fall back
// to the plan's limit when the offer is gone, and that case stops being an error.
func TestTeamSiteLimit(t *testing.T) {
	sixty := 60
	offers := offersByID{"custom": {ID: "custom", SiteLimit: &sixty}, "plain": {ID: "plain"}}
	cases := []struct {
		name       string
		ob         *database.OrganizationBilling
		want       int
		wantAgreed bool
		wantErr    bool
	}{
		{"no billing row is the free plan's", nil, plans.SiteLimit("free"), false, false},
		{"a plan's own", &database.OrganizationBilling{PlanID: "business"}, plans.SiteLimit("business"), false, false},
		{"an accepted offer's own", &database.OrganizationBilling{PlanID: "business", AgreedOfferID: "custom"}, 60, true, false},
		{"an accepted offer without one keeps the plan's", &database.OrganizationBilling{PlanID: "business", AgreedOfferID: "plain"}, plans.SiteLimit("business"), false, false},
		{"an agreement whose offer is gone is an error", &database.OrganizationBilling{PlanID: "business", AgreedOfferID: "gone"}, 0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, agreed, err := teamSiteLimit(context.Background(), offers, tc.ob)
			if (err != nil) != tc.wantErr || got != tc.want || agreed != tc.wantAgreed {
				t.Errorf("teamSiteLimit = %d (agreed %v), %v; want %d (agreed %v, error %v)", got, agreed, err, tc.want, tc.wantAgreed, tc.wantErr)
			}
		})
	}
}

// The refusal at the limit, as the dashboard shows it: a limit agreed in an offer says so and names Ciphera (ruling
// D16, 03-12-2026, verbatim); a plan's limit keeps its words.
func TestSiteLimitRefusal(t *testing.T) {
	if got := siteLimitRefusal("business", 60, true); got != "Agreed limit reached (60 sites). Contact Ciphera to add more sites." {
		t.Errorf("agreed: %q", got)
	}
	if got := siteLimitRefusal("business", 25, false); got != "business plan is limited to 25 site(s). Please upgrade." {
		t.Errorf("plan: %q", got)
	}
}

// The subscription answer carries the number site creation enforces (site_limit), and with a change pending, when it
// applies, timed against the agreed price the change was priced at: a custom 20,000,000 at €3,600 a year moving to the
// list's 10,000,000 yearly (€2,490) waits for the renewal.
func TestGetSubscriptionHandler_SiteLimitAndPendingTiming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sixty := 60
	offer := &database.BillingOffer{
		ID: "offer-c", OrganizationID: "org-1", PlanID: "business", EventLimit: 20000000, Interval: "year",
		FirstPriceCents: 300000, RenewalPriceCents: 360000, SiteLimit: &sixty, Status: billing.OfferStatusAccepted,
	}
	serve := func(ob *database.OrganizationBilling) map[string]interface{} {
		t.Helper()
		db := &mockSubscriptionStore{
			getOrganizationBilling: func(ctx context.Context, orgID string) (*database.OrganizationBilling, error) { return ob, nil },
			billingOffer:           offer,
		}
		router := gin.New()
		router.Use(func(c *gin.Context) {
			c.Set("userID", "user-1")
			c.Set("organizationID", "org-1")
			c.Next()
		})
		router.GET("/subscription", GetSubscriptionHandler(db, billing.DefaultDunningDays))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/subscription", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var resp map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp
	}

	if resp := serve(nil); resp["site_limit"] != float64(plans.SiteLimit("free")) {
		t.Errorf("no billing row: site_limit = %v, want the free plan's %d", resp["site_limit"], plans.SiteLimit("free"))
	}
	if resp := serve(&database.OrganizationBilling{OrganizationID: "org-1", PlanID: "business", BillingInterval: "year",
		PageviewLimit: 250000, SubscriptionStatus: "active"}); resp["site_limit"] != float64(plans.SiteLimit("business")) {
		t.Errorf("business at the price list: site_limit = %v, want %d", resp["site_limit"], plans.SiteLimit("business"))
	}
	resp := serve(&database.OrganizationBilling{
		OrganizationID: "org-1", PlanID: "business", BillingInterval: "year", PageviewLimit: 20000000,
		SubscriptionStatus: "active", BillingSubscriptionID: "sub_c", AgreedOfferID: "offer-c",
		PendingPlanID: "business", PendingLimit: 10000000, PendingInterval: "year",
	})
	if resp["site_limit"] != float64(60) {
		t.Errorf("custom offer: site_limit = %v, want 60", resp["site_limit"])
	}
	if agreed, _ := resp["agreed_price"].(map[string]interface{}); agreed == nil || agreed["site_limit"] != float64(60) {
		t.Errorf("custom offer: agreed_price = %v, want its site_limit 60", resp["agreed_price"])
	}
	if resp["pending_change_timing"] != billing.PendingChangeOnRenewal {
		t.Errorf("custom offer moving to 10,000,000 yearly: pending_change_timing = %v, want renewal", resp["pending_change_timing"])
	}
}

// customOfferBody is a Warden make/preview body; renewal 0 and sites 0 leave those fields out.
func customOfferBody(limit, first, renewal int64, sites int) string {
	b := fmt.Sprintf(`{"plan_id":"business","event_limit":%d,"billing_interval":"year","first_price_cents":%d`, limit, first)
	if renewal > 0 {
		b += fmt.Sprintf(`,"renewal_price_cents":%d`, renewal)
	}
	if sites > 0 {
		b += fmt.Sprintf(`,"site_limit":%d`, sites)
	}
	return b + fmt.Sprintf(`,"accept_by":%q}`, time.Now().UTC().AddDate(0, 0, 20).Format("2006-01-02"))
}

func makeCustomTestOffer(t *testing.T, db *database.Client, orgID string, limit, first, renewal int64, sites *int) *database.BillingOffer {
	t.Helper()
	o, err := db.CreateBillingOffer(context.Background(), database.BillingOffer{
		OrganizationID: orgID, PlanID: "business", EventLimit: limit, Interval: "year",
		FirstPriceCents: first, RenewalPriceCents: renewal, SiteLimit: sites,
		AcceptBy:  billingstate.ChargeDateFromTime(time.Now().UTC().AddDate(0, 0, 20)),
		CreatedBy: billingOfferOperator,
	})
	if err != nil {
		t.Fatalf("create offer: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(context.Background(), `UPDATE organization_billing SET agreed_offer_id = NULL WHERE organization_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM billing_offers WHERE organization_id = $1`, orgID)
	})
	return o
}

// Warden's make and preview: a size the price list does not hold, and a site limit, make a custom offer whose renewal
// price must be typed, be one exact invoice line, and not be under the first price.
func TestBillingCustomOfferAdmin_SizesAndSites(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM billing_offers WHERE organization_id = $1`, orgID)
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM org_audit_log WHERE org_id = $1`, orgID)
	})
	r := offerAdminRouter(db)
	base := "/orgs/" + orgID + "/offers"

	refused := []struct {
		name, body, says string
	}{
		{"no renewal price", customOfferBody(20000000, 300000, 0, 0), "the renewal price is needed"},
		{"a renewal price that cannot be one exact line", customOfferBody(20000000, 300000, 1200000, 0), "€11999 or €12001 would work"},
		{"a first price above the renewal price", customOfferBody(20000000, 400000, 360000, 0), "the first price is more than the renewal price"},
		{"a size above the offers' guard", customOfferBody(billing.OfferEventLimitMax+1, 300000, 360000, 0), "event_limit must be between"},
		{"a site limit no bigger than the plan's", customOfferBody(250000, 29000, 29000, plans.SiteLimit("business")), "site_limit must be more than"},
	}
	for _, tc := range refused {
		if w := offerAdminCall(t, r, http.MethodPost, base+"/preview", tc.body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.says) {
			t.Errorf("%s: %d %s, want 400 saying %q", tc.name, w.Code, w.Body.String(), tc.says)
		}
	}

	// 20,000,000 events at €3,000 the first year and €3,600 after: the first invoice is €3,600 minus a discount.
	w := offerAdminCall(t, r, http.MethodPost, base+"/preview", customOfferBody(20000000, 300000, 360000, 0))
	if w.Code != http.StatusOK {
		t.Fatalf("custom preview: %d %s", w.Code, w.Body.String())
	}
	var preview struct {
		Offer        OfferView       `json:"offer"`
		InvoiceFirst *InvoicePreview `json:"invoice_first"`
		Renewal      *InvoicePreview `json:"invoice_renewal"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if preview.Offer.List != nil || preview.InvoiceFirst == nil || preview.InvoiceFirst.ListNetCents != 297521 ||
		preview.InvoiceFirst.DiscountNetCents != -49587 || preview.InvoiceFirst.TotalCents != 300000 || preview.Renewal != nil {
		t.Errorf("custom preview = offer list %+v, first %+v, renewal %+v", preview.Offer.List, preview.InvoiceFirst, preview.Renewal)
	}

	// A list size with more sites than the plan is custom too: at a fixed price, no list price is stored.
	w = offerAdminCall(t, r, http.MethodPost, base, customOfferBody(250000, 29000, 29000, 60))
	if w.Code != http.StatusCreated {
		t.Fatalf("make with sites: %d %s", w.Code, w.Body.String())
	}
	var made struct {
		Offer AdminOfferView `json:"offer"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &made)
	stored, err := db.GetBillingOffer(context.Background(), made.Offer.ID)
	if err != nil || stored == nil || stored.SiteLimit == nil || *stored.SiteLimit != 60 || stored.ListPriceCents != nil {
		t.Fatalf("stored offer = %+v, %v; want site_limit 60 and no list price", stored, err)
	}
	if made.Offer.SiteLimit == nil || *made.Offer.SiteLimit != 60 {
		t.Errorf("answer's site_limit = %v, want 60", made.Offer.SiteLimit)
	}
}

// Checkout accepts an offer's size above the price list (and only with that offer), and charges its first price.
func TestBillingCustomOfferCheckout_AboveTheListSize(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedCheckoutOrg(t, db, orgID)
	offer := makeCustomTestOffer(t, db, orgID, 20000000, 300000, 360000, nil)
	m := &mockMollie{}
	withMollie(t, m)
	router := checkoutGuardRouter(db, orgID)

	if w := postOfferCheckout(t, router, offer.ID, 20000000); w.Code != http.StatusOK {
		t.Fatalf("checkout at 20,000,000: %d %s", w.Code, w.Body.String())
	}
	if m.firstPaymentAmountCents != 300000 {
		t.Errorf("first payment = %d cents, want 300000", m.firstPaymentAmountCents)
	}
	// Without the offer the price list's bound stands.
	if w := postCheckout(t, router, "business", "year", 20000000); w.Code != http.StatusBadRequest {
		t.Errorf("20,000,000 without an offer: %d, want 400", w.Code)
	}
}

// The first payment of a custom offer creates the subscription at its renewal price and books the invoice as the
// renewal price minus a discount (ruling D11): €3,600 minus €600, totalling the €3,000 charged.
func TestBillingCustomOfferWebhook_FirstInvoiceAgainstTheRenewalPrice(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	offer := makeCustomTestOffer(t, db, orgID, 20000000, 300000, 360000, nil)
	paymentID := "tr_custom_" + orgID

	var subAmount int64
	m := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID: paymentID, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "3000.00"},
				Metadata: map[string]interface{}{
					"org_id": orgID, "plan_id": "business", "interval": "year", "limit": "20000000",
					"country": "ES", "offer_id": offer.ID,
				},
			}
			p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_wh", mollie.FirstSequence
			return p, nil
		},
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			subAmount = amountCents
			return billing.MollieSchedule{SubscriptionID: "sub_custom", Status: "active", NextChargeOn: startDate}, nil
		},
	}
	billing.SetMollieClientForTest(m)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", w.Code, w.Body.String())
	}
	if subAmount != 360000 {
		t.Errorf("subscription amount = %d cents, want the renewal price 360000", subAmount)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.AgreedOfferID != offer.ID || ob.PageviewLimit != 20000000 {
		t.Fatalf("billing row = %+v, %v", ob, err)
	}
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("invoice row: %v", err)
	}
	if mirror.DiscountNetCents != -49587 || mirror.AmountCents != 247934 || mirror.VATCents != 52066 || mirror.TotalCents != 300000 {
		t.Errorf("invoice row = net %d vat %d total %d discount %d, want 247934/52066/300000/-49587",
			mirror.AmountCents, mirror.VATCents, mirror.TotalCents, mirror.DiscountNetCents)
	}
}

// A team on a custom size may change to a list plan by itself (ruling D13): the estimate prices its current plan at the
// agreed renewal price, where it used to refuse a size the price list does not hold.
func TestBillingCustomOfferChangePlan_EstimatePricesTheAgreement(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 20000000,
		billing.ChargeDateFromTime(time.Now().UTC().AddDate(0, 6, 0)))
	offer := makeCustomTestOffer(t, db, orgID, 20000000, 300000, 360000, nil)
	if _, err := db.GetDB().ExecContext(ctx, `UPDATE organization_billing SET billing_interval = 'year', agreed_offer_id = $2 WHERE organization_id = $1`,
		orgID, offer.ID); err != nil {
		t.Fatalf("seed the agreement: %v", err)
	}
	router := vatCheckoutRouter(db, orgID)

	// To the list's 10,000,000 yearly (€2,490): cheaper than the agreed €3,600, so it waits for the renewal.
	w := postJSON(t, router, http.MethodPost, "/estimate-change", `{"plan_id":"business","interval":"year","limit":10000000}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"direction":"downgrade"`) {
		t.Fatalf("estimate to 10,000,000 yearly: %d %s, want 200 downgrade", w.Code, w.Body.String())
	}
	// The target is still a list plan: a custom size cannot be named.
	if w := postJSON(t, router, http.MethodPost, "/estimate-change", `{"plan_id":"business","interval":"year","limit":30000000}`); w.Code != http.StatusBadRequest {
		t.Errorf("estimate to 30,000,000: %d, want 400", w.Code)
	}
}
