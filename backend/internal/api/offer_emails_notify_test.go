//go:build !community

package api

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The email when an offer is made (rulings D19 to D22, copy round 28) against the payment method email's fake store:
// who is told, what they are told, and never the whole team.

func testOffer() *database.BillingOffer {
	return &database.BillingOffer{
		ID: "offer-1", OrganizationID: "11111111-1111-4111-8111-111111111111", PlanID: "business", EventLimit: 500000,
		Interval: "year", FirstPriceCents: 29000, RenewalPriceCents: 39000, Status: "open",
		AcceptBy: billingstate.NewChargeDate(2026, time.December, 20),
	}
}

// MUST FAIL ON: the team fan-out (no recipients named), another permission read, no dedup key per offer, a payload that
// differs from the stored terms.
func TestAnnounceOfferMadeNamesEveryBillingManagerOneByOne(t *testing.T) {
	store := &fakePaymentMethodStore{managers: []string{"owner-1", "manager-1"}}
	offer := testOffer()
	announceOfferMade(context.Background(), store, offer)

	if !reflect.DeepEqual(store.asked, []string{"billing.manage"}) {
		t.Errorf("audience read for %v, want billing.manage only", store.asked)
	}
	if len(store.events) != 1 {
		t.Fatalf("events = %+v, want one", store.events)
	}
	e := store.events[0]
	want := []iris.Subject{{SubjectType: "ciphera_user", SubjectRef: "owner-1"}, {SubjectType: "ciphera_user", SubjectRef: "manager-1"}}
	if !reflect.DeepEqual(e.opts.Recipients, want) {
		t.Errorf("recipients = %+v, want %+v", e.opts.Recipients, want)
	}
	wantPayload := map[string]any{"plan_id": "business", "event_limit": float64(500000), "billing_interval": "year",
		"first_price_cents": float64(29000), "renewal_price_cents": float64(39000), "currency": "EUR", "accept_by": "2026-12-20"}
	if e.typ != notifications.BillingOfferMade || e.orgID != offer.OrganizationID || !reflect.DeepEqual(e.payload, wantPayload) {
		t.Errorf("event = %+v, want billing_offer_made with %v", e, wantPayload)
	}
	if e.link != "/settings/organization/billing" || e.label != "view_billing" || e.opts.SiteID != nil || e.opts.DedupKey != "billing_offer_made:offer-1" {
		t.Errorf("link %q, label %q, site %v, key %q: want the billing page, no site, a key per offer", e.link, e.label, e.opts.SiteID, e.opts.DedupKey)
	}

	// An offer with its own site limit carries it.
	sites := 12
	offer.SiteLimit = &sites
	store = &fakePaymentMethodStore{managers: []string{"owner-1"}}
	announceOfferMade(context.Background(), store, offer)
	if len(store.events) != 1 || store.events[0].payload["site_limit"] != float64(12) {
		t.Errorf("an offer with a site limit: %+v", store.events)
	}
}

func TestAnnounceOfferMadeNeverFansOut(t *testing.T) {
	for name, store := range map[string]*fakePaymentMethodStore{
		"nobody can manage billing": {},
		"the read failed":           {listErr: errors.New("db down"), managers: []string{"owner-1"}},
	} {
		announceOfferMade(context.Background(), store, testOffer())
		if len(store.events) != 0 {
			t.Errorf("%s: produced %+v, want nothing", name, store.events)
		}
	}
	// A failed produce is only logged: the offer is stored, so the route must not fail on it.
	failing := &fakePaymentMethodStore{managers: []string{"owner-1"}, produceErr: errors.New("iris refused")}
	announceOfferMade(context.Background(), failing, testOffer())
	if len(failing.events) != 0 {
		t.Errorf("a refused produce recorded %+v", failing.events)
	}
}
