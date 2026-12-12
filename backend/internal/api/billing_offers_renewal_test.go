//go:build !community

package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/odoosync"
	"github.com/gin-gonic/gin"
)

// The renewal of a team that pays an agreed price (an accepted offer). The first payment's webhook creates Mollie's
// subscription at the offer's renewal price; a year later Mollie charges it, and the renewal webhook books that charge.
// Under a list plan it is the list price minus the agreed discount (ruling D3) for as long as the agreement holds; a
// charge at the list price, and every renewal of a custom size (ruling D11), is one ordinary line; a plan change applied
// at the renewal ends the agreement and the new plan's price is one ordinary line.

// offerMollie answers the Mollie calls of one team's first payment and the renewals after it.
type offerMollie struct {
	payments  map[string]*mollie.Payment
	subAmount int64              // what the first payment's webhook asked Mollie's subscription to charge
	next      billing.ChargeDate // what Mollie says the subscription charges next, after a renewal
}

func installOfferMollie(t *testing.T) *offerMollie {
	t.Helper()
	o := &offerMollie{payments: map[string]*mollie.Payment{}}
	billing.SetMollieClientForTest(&mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p, ok := o.payments[id]
			if !ok {
				return nil, fmt.Errorf("no payment %s in this test", id)
			}
			return p, nil
		},
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			o.subAmount = amountCents
			return billing.MollieSchedule{SubscriptionID: "sub_offer", Status: "active", NextChargeOn: startDate}, nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: o.next}, nil
		},
	})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	return o
}

// acceptOffer pays the offer's first price through the first-payment webhook, as checkout's Mollie payment does.
func (o *offerMollie) acceptOffer(t *testing.T, router *gin.Engine, orgID string, offer *database.BillingOffer, value, country, vatID string) {
	t.Helper()
	id := "tr_first_" + orgID
	md := map[string]interface{}{
		"org_id": orgID, "plan_id": offer.PlanID, "interval": offer.Interval,
		"limit": strconv.FormatInt(offer.EventLimit, 10), "country": country, "offer_id": offer.ID,
	}
	if vatID != "" {
		md["vat_id"] = vatID
	}
	p := &mollie.Payment{ID: id, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: value}, Metadata: md}
	p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_wh", mollie.FirstSequence
	o.payments[id] = p
	if w := postWebhook(router, id); w.Code != http.StatusOK {
		t.Fatalf("first payment webhook: %d %s", w.Code, w.Body.String())
	}
}

// renew has Mollie's subscription charge value on the stored next charge day, 02:50 UTC (when Mollie runs
// subscriptions), and says the charge after it is a year later; it returns the renewal's payment id.
func (o *offerMollie) renew(t *testing.T, db *database.Client, router *gin.Engine, orgID, value string) string {
	t.Helper()
	day := mustBilling(t, db, orgID).NextChargeOn
	if day.IsZero() {
		t.Fatal("no next charge stored after the first payment")
	}
	paidAt := day.StartOfDayUTC().Add(2*time.Hour + 50*time.Minute)
	o.next = billing.AddIntervalDate(day, "year")
	id := "tr_renewal_" + orgID
	p := paidRenewalPayment(orgID, id, "sub_offer", paidAt)
	p.Amount = &mollie.Amount{Currency: "EUR", Value: value}
	o.payments[id] = p
	if w := postWebhook(router, id); w.Code != http.StatusOK {
		t.Fatalf("renewal webhook: %d %s", w.Code, w.Body.String())
	}
	return id
}

// renewalInvoice is the renewal's invoice row and the Odoo job the sync worker rebuilds from it.
func renewalInvoice(t *testing.T, db *database.Client, orgID, paymentID string) (*database.InvoiceMirror, odoosync.Job) {
	t.Helper()
	m, err := db.GetInvoiceMirrorByPaymentID(context.Background(), paymentID)
	if err != nil || m == nil {
		t.Fatalf("renewal invoice row: %v (row %v)", err, m)
	}
	return m, odoosync.JobFromMirror(m, mustBilling(t, db, orgID))
}

// The first real offer's shape (ruling D23): €250 the first year and €250 a year after, against a list price of €290.
// The renewal keeps the agreed price and its discount line; the agreement and the plan stay; Mollie's next date is
// stored.
func TestBillingOfferRenewal_BelowTheListPriceKeepsTheDiscount(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	offer := makeTestOffer(t, db, orgID, 25000, 25000)
	o := installOfferMollie(t)
	router := newWebhookRouter(db)

	o.acceptOffer(t, router, orgID, offer, "250.00", "ES", "")
	if o.subAmount != 25000 {
		t.Fatalf("subscription amount = %d cents, want the agreed renewal price 25000", o.subAmount)
	}
	renewal := o.renew(t, db, router, orgID, "250.00")

	m, job := renewalInvoice(t, db, orgID, renewal)
	if m.TotalCents != 25000 || m.AmountCents != 20661 || m.VATCents != 4339 || m.DiscountNetCents != -3306 {
		t.Errorf("renewal invoice = net %d vat %d total %d discount %d, want 20661/4339/25000/-3306 (€290 list minus the agreed discount)",
			m.AmountCents, m.VATCents, m.TotalCents, m.DiscountNetCents)
	}
	if job.Invoice.DiscountNetCents != -3306 || job.Invoice.SubTotal != 20661 || job.Invoice.Tax != 4339 || job.Invoice.Total != 25000 {
		t.Errorf("Odoo job = %+v, want the two lines (discount -3306) totalling 25000", job.Invoice)
	}
	ob := mustBilling(t, db, orgID)
	if ob.AgreedOfferID != offer.ID || ob.PlanID != "business" || ob.PageviewLimit != 250000 || ob.BillingInterval != "year" {
		t.Errorf("billing row after the renewal: agreed %q plan %s %d %s, want the agreement on Business 250,000 yearly",
			ob.AgreedOfferID, ob.PlanID, ob.PageviewLimit, ob.BillingInterval)
	}
	if !ob.NextChargeOn.Equal(o.next) || ob.LastPaymentID != renewal {
		t.Errorf("next charge %v (want %v), last payment %q (want %q)", ob.NextChargeOn, o.next, ob.LastPaymentID, renewal)
	}
	got, err := db.GetBillingOffer(context.Background(), offer.ID)
	if err != nil || got.Status != billing.OfferStatusAccepted || got.AcceptedPaymentID != "tr_first_"+orgID {
		t.Errorf("offer after the renewal = %+v, %v; want still accepted by the first payment", got, err)
	}
}

// A company with a valid EU VAT number pays both prices without Belgian VAT (reverse charge): the subscription charges
// €206.61 and its renewal is the list price's line without VAT minus the same discount, no VAT on either line.
func TestBillingOfferRenewal_ReverseChargeKeepsTheDiscount(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	offer := makeTestOffer(t, db, orgID, 25000, 25000)
	o := installOfferMollie(t)
	router := newWebhookRouter(db)

	o.acceptOffer(t, router, orgID, offer, "206.61", "ES", "ESB12345678")
	if o.subAmount != 20661 {
		t.Fatalf("subscription amount = %d cents, want the agreed price without VAT 20661", o.subAmount)
	}
	// Checkout stores the buyer's country and VAT number on the billing row; the renewal reads them there.
	if _, err := db.GetDB().ExecContext(context.Background(),
		`UPDATE organization_billing SET billing_country = 'ES', vat_id = 'ESB12345678' WHERE organization_id = $1`, orgID); err != nil {
		t.Fatalf("store the buyer: %v", err)
	}
	renewal := o.renew(t, db, router, orgID, "206.61")

	m, job := renewalInvoice(t, db, orgID, renewal)
	if m.TotalCents != 20661 || m.AmountCents != 20661 || m.VATCents != 0 || m.DiscountNetCents != -3306 {
		t.Errorf("renewal invoice = net %d vat %d total %d discount %d, want 20661/0/20661/-3306",
			m.AmountCents, m.VATCents, m.TotalCents, m.DiscountNetCents)
	}
	if job.Invoice.DiscountNetCents != -3306 || job.Invoice.Tax != 0 || job.Invoice.Total != 20661 {
		t.Errorf("Odoo job = %+v, want the two lines without VAT totalling 20661", job.Invoice)
	}
	if ob := mustBilling(t, db, orgID); ob.AgreedOfferID != offer.ID {
		t.Errorf("agreement after the renewal = %q, want %q", ob.AgreedOfferID, offer.ID)
	}
}

// An offer whose renewal price is the list price renews as one ordinary line, and the agreement stays.
func TestBillingOfferRenewal_AtTheListPriceIsOneLine(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	offer := makeTestOffer(t, db, orgID, 25000, 29000)
	o := installOfferMollie(t)
	router := newWebhookRouter(db)

	o.acceptOffer(t, router, orgID, offer, "250.00", "ES", "")
	if o.subAmount != 29000 {
		t.Fatalf("subscription amount = %d cents, want the list price 29000", o.subAmount)
	}
	renewal := o.renew(t, db, router, orgID, "290.00")

	m, job := renewalInvoice(t, db, orgID, renewal)
	if m.TotalCents != 29000 || m.AmountCents != 23967 || m.VATCents != 5033 || m.DiscountNetCents != 0 {
		t.Errorf("renewal invoice = net %d vat %d total %d discount %d, want one line 23967/5033/29000",
			m.AmountCents, m.VATCents, m.TotalCents, m.DiscountNetCents)
	}
	if job.Invoice.DiscountNetCents != 0 {
		t.Errorf("Odoo job discount = %d, want none", job.Invoice.DiscountNetCents)
	}
	if ob := mustBilling(t, db, orgID); ob.AgreedOfferID != offer.ID {
		t.Errorf("agreement after the renewal = %q, want %q", ob.AgreedOfferID, offer.ID)
	}
}

// A custom size has no list price: every renewal is one line at the agreed renewal price (ruling D11), and the size
// and the agreement stay.
func TestBillingCustomOfferRenewal_IsOneLineAtTheAgreedPrice(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	sites := 60
	offer := makeCustomTestOffer(t, db, orgID, 20000000, 300000, 360000, &sites)
	o := installOfferMollie(t)
	router := newWebhookRouter(db)

	o.acceptOffer(t, router, orgID, offer, "3000.00", "ES", "")
	if o.subAmount != 360000 {
		t.Fatalf("subscription amount = %d cents, want the agreed renewal price 360000", o.subAmount)
	}
	renewal := o.renew(t, db, router, orgID, "3600.00")

	m, job := renewalInvoice(t, db, orgID, renewal)
	if m.TotalCents != 360000 || m.AmountCents != 297521 || m.VATCents != 62479 || m.DiscountNetCents != 0 {
		t.Errorf("renewal invoice = net %d vat %d total %d discount %d, want one line 297521/62479/360000",
			m.AmountCents, m.VATCents, m.TotalCents, m.DiscountNetCents)
	}
	if job.Invoice.DiscountNetCents != 0 || job.Invoice.Total != 360000 {
		t.Errorf("Odoo job = %+v, want one line of 360000", job.Invoice)
	}
	ob := mustBilling(t, db, orgID)
	if ob.AgreedOfferID != offer.ID || ob.PageviewLimit != 20000000 {
		t.Errorf("billing row after the renewal: agreed %q limit %d, want the agreement at 20,000,000", ob.AgreedOfferID, ob.PageviewLimit)
	}
}

// A plan change waiting for the renewal ends the agreement there: the renewal is billed for the new plan at its list
// price, one ordinary line, and the team no longer has an agreed price.
func TestBillingOfferRenewal_PlanChangeEndsTheAgreement(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
	offer := makeTestOffer(t, db, orgID, 25000, 25000)
	o := installOfferMollie(t)
	router := newWebhookRouter(db)

	o.acceptOffer(t, router, orgID, offer, "250.00", "ES", "")
	list, ok := billing.GetPriceCentsOK("business", 100000, "year")
	if !ok {
		t.Fatal("no list price for Business 100,000 yearly")
	}
	// The team chose Business 100,000 yearly, applied at the renewal (a smaller plan waits for it).
	if _, err := db.GetDB().ExecContext(context.Background(),
		`UPDATE organization_billing SET pending_plan_id = 'business', pending_limit = 100000, pending_interval = 'year' WHERE organization_id = $1`,
		orgID); err != nil {
		t.Fatalf("schedule the plan change: %v", err)
	}
	renewal := o.renew(t, db, router, orgID, fmt.Sprintf("%d.%02d", list/100, list%100))

	m, job := renewalInvoice(t, db, orgID, renewal)
	if m.TotalCents != int(list) || m.DiscountNetCents != 0 || job.Invoice.DiscountNetCents != 0 {
		t.Errorf("renewal invoice = total %d discount %d (Odoo job %d), want one line of %d",
			m.TotalCents, m.DiscountNetCents, job.Invoice.DiscountNetCents, list)
	}
	ob := mustBilling(t, db, orgID)
	if ob.AgreedOfferID != "" || ob.PageviewLimit != 100000 || ob.PendingPlanID != "" {
		t.Errorf("billing row after the renewal: agreed %q limit %d pending %q, want no agreement on 100,000 and nothing pending",
			ob.AgreedOfferID, ob.PageviewLimit, ob.PendingPlanID)
	}
}
