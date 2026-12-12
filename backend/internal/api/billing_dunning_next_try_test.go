//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/relay"
)

// The payment-failed email's next try (ruling R237): named only when one is scheduled when the email goes out, read from
// the team's billing row then, whichever path sends it. No database: the row is ownersByOrg's. The webhook's own order
// (the team joins the tries before the email) against Postgres is TestBillingWebhookPaymentFailure_DunningEmailNamesTheNextTry.

// nextTryNow is the clock the next try is worded against: 9 December 2026, 06:00 UTC.
var nextTryNow = time.Date(2026, time.December, 9, 6, 0, 0, 0, time.UTC)

// pastDueOnTries is a team whose renewal failed at 8 December 04:35:29 UTC, with its first try at 9 December 04:35:29
// used and the next due at dueAt.
func pastDueOnTries(dueAt time.Time) *database.OrganizationBilling {
	failed := time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	return &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
		BillingMandateID: "mdt_1", PlanID: "business", BillingInterval: "month", SubscriptionStatus: billingstate.StatusPastDue,
		PaymentFailedAt: &failed, RenewalRetries: 1, RenewalRetryAt: &dueAt}
}

// upgradeOnRetries is an active team whose upgrade charge failed, its next retry due at dueAt.
func upgradeOnRetries(dueAt time.Time) *database.OrganizationBilling {
	return &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
		BillingMandateID: "mdt_1", PlanID: "solo", BillingInterval: "month", SubscriptionStatus: billingstate.StatusActive,
		PendingPlanID: "business", PendingInterval: "month", PendingLimit: 100000, UpgradeRetryAt: &dueAt}
}

// TestDunningNextTry: the next try the email names, as the row holds it when the email goes out, worded "10 December".
// A renewal names Pulse's next try of it, an upgrade charge its next retry, and a message routed before the kind was
// carried whichever the row holds. None is named for a team recorded with no try (its fixed mandate gone: the tries at
// their limit, nothing due), whose tries are over or in flight, that is no longer past due, or whose row cannot be read;
// nor an upgrade retry while the team is past due (it waits).
//
// MUTATION CHECK: name the renewal's try for an upgrade's email (ignore the kind), and "an upgrade's email, a renewal
// try on the row" names one; drop the "already due" clamp, and "a try already due" names 8 December.
func TestDunningNextTry(t *testing.T) {
	tenth := time.Date(2026, time.December, 10, 4, 35, 29, 0, time.UTC)
	recordedNoTry := func() *database.OrganizationBilling {
		ob := pastDueOnTries(tenth)
		ob.RenewalRetries, ob.RenewalRetryAt = billing.RenewalRetryLimit, nil
		return ob
	}
	for _, tc := range []struct {
		name    string
		row     *database.OrganizationBilling
		readErr error
		kind    string
		want    string
	}{
		{"a renewal try ahead", pastDueOnTries(tenth), nil, dunningKindRenewal, "10 December"},
		{"recorded with no try (the fixed mandate gone)", recordedNoTry(), nil, dunningKindRenewal, ""},
		{"no try scheduled (Mollie still retries)", func() *database.OrganizationBilling {
			ob := pastDueOnTries(tenth)
			ob.RenewalRetries, ob.RenewalRetryAt = 0, nil
			return ob
		}(), nil, dunningKindRenewal, ""},
		{"a try in flight", func() *database.OrganizationBilling {
			ob := pastDueOnTries(tenth)
			ob.RenewalRetryPaymentID = "tr_try"
			return ob
		}(), nil, dunningKindRenewal, ""},
		{"no longer past due", func() *database.OrganizationBilling {
			ob := pastDueOnTries(tenth)
			ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusActive, nil
			return ob
		}(), nil, dunningKindRenewal, ""},
		{"a try already due is named as today", pastDueOnTries(nextTryNow.Add(-26 * time.Hour)), nil, dunningKindRenewal, "9 December"},
		{"the row cannot be read", nil, errors.New("connection refused"), dunningKindRenewal, ""},
		{"no row", nil, nil, dunningKindRenewal, ""},
		{"an upgrade's retry ahead", upgradeOnRetries(tenth), nil, dunningKindUpgrade, "10 December"},
		{"an upgrade's email, a renewal try on the row", pastDueOnTries(tenth), nil, dunningKindUpgrade, ""},
		{"an upgrade retry of a past-due team waits", func() *database.OrganizationBilling {
			ob := upgradeOnRetries(tenth)
			failed := nextTryNow.Add(-time.Hour)
			ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusPastDue, &failed
			return ob
		}(), nil, dunningKindUpgrade, ""},
		{"routed before the kind: a past-due team's try", pastDueOnTries(tenth), nil, "", "10 December"},
		{"routed before the kind: an active team's upgrade retry", upgradeOnRetries(tenth), nil, "", "10 December"},
		{"a try in the next year", func() *database.OrganizationBilling {
			ob := pastDueOnTries(time.Date(2027, time.January, 1, 10, 0, 0, 0, time.UTC))
			failed := time.Date(2026, time.December, 29, 10, 0, 0, 0, time.UTC)
			ob.PaymentFailedAt = &failed
			return ob
		}(), nil, dunningKindRenewal, "1 January 2027"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := ownersByOrg{billing: map[string]*database.OrganizationBilling{}, billingErr: tc.readErr}
			if tc.row != nil {
				store.billing["org-1"] = tc.row
			}
			got, ok := dunningNextTry(context.Background(), store, "org-1", tc.kind, nextTryNow)
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("next try %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
}

// TestEmailDay: a day as Pulse's emails word it, in UTC days as the Billing page shows them.
func TestEmailDay(t *testing.T) {
	for _, tc := range []struct {
		at, now time.Time
		want    string
	}{
		{time.Date(2026, 12, 10, 4, 35, 0, 0, time.UTC), nextTryNow, "10 December"},
		{time.Date(2026, 12, 9, 23, 30, 0, 0, time.FixedZone("EST", -5*3600)), nextTryNow, "10 December"},
		{time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), nextTryNow, "2 January 2027"},
		{time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "2 January"},
	} {
		if got := emailDay(tc.at, tc.now); got != tc.want {
			t.Errorf("emailDay(%s) = %q, want %q", tc.at, got, tc.want)
		}
	}
}

// TestRoutedDunningEmailSender_NamesTheNextTryTheRowHoldsWhenItGoesOut: Dittofeed hands the email back later; it names
// the next try the team's row holds then, as the payload's next_try, and names none when no try is scheduled then (the
// tries ended meanwhile, or none was ever scheduled), or the row cannot be read: the email still goes out, asking to pay
// now. The kind the message carries picks the try, and an upgrade's email carries `upgrade` (ruling R243: Iris keeps
// "Update payment method" for it); a renewal's, and a message routed before the kind, carry none.
//
// MUTATION CHECK: read the next try when the payment fails instead of when the email goes out (carry it in the routed
// request), and "the tries ended meanwhile" names one. Set `upgrade` for every kind, or for none, and the upgrade
// column fails.
func TestRoutedDunningEmailSender_NamesTheNextTryTheRowHoldsWhenItGoesOut(t *testing.T) {
	const owner = "5b3f2c10-7a4e-4c1d-8e2f-9a0b1c2d3e4f"
	ahead := time.Now().UTC().Add(20 * time.Hour)
	ended := pastDueOnTries(ahead)
	ended.RenewalRetries, ended.RenewalRetryAt = billing.RenewalRetryLimit, nil
	for _, tc := range []struct {
		name    string
		row     *database.OrganizationBilling
		readErr error
		request string
		want    string
		upgrade bool
	}{
		{"a renewal try ahead", pastDueOnTries(ahead), nil, `{"amount_cents":2420,"kind":"renewal"}`, emailDay(ahead, time.Now()), false},
		{"the tries ended meanwhile", ended, nil, `{"amount_cents":2420,"kind":"renewal"}`, "", false},
		{"an upgrade's retry ahead", upgradeOnRetries(ahead), nil, `{"amount_cents":2420,"kind":"upgrade"}`, emailDay(ahead, time.Now()), true},
		{"a message routed before the kind", pastDueOnTries(ahead), nil, `{"amount_cents":2420}`, emailDay(ahead, time.Now()), false},
		{"the row cannot be read", nil, errors.New("connection refused"), `{"amount_cents":2420,"kind":"renewal"}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, requests := recordingIris(t, http.StatusOK, `{"status":"sent"}`)
			store := ownersByOrg{owners: map[string]*database.TeamOwner{"org-1": {UserID: owner, Owners: 1}},
				billing: map[string]*database.OrganizationBilling{}, billingErr: tc.readErr}
			if tc.row != nil {
				store.billing["org-1"] = tc.row
			}
			send := RoutedDunningEmailSender(store, relay.New(srv.URL, "k", nil), "https://pulse.test")
			before := dunningOutcome("sent")
			m := &database.DittofeedMessage{MessageID: "billing_payment_failed_email:org-1:tr_1", OrgID: "org-1",
				TypeKey: string(database.SendPaymentFailedEmail), Request: json.RawMessage(tc.request)}
			if err := send(context.Background(), m); err != nil {
				t.Fatalf("send: %v", err)
			}
			reqs := requests()
			if len(reqs) != 1 || reqs[0].path != "/v1/notify" || reqs[0].body["template"] != relay.TemplatePaymentFailed {
				t.Fatalf("sent %v, want one payment-failed email", reqs)
			}
			data, _ := reqs[0].body["data"].(map[string]any)
			got, has := data["next_try"]
			if tc.want == "" && has {
				t.Errorf("next_try %v with no try scheduled", got)
			}
			if tc.want != "" && got != tc.want {
				t.Errorf("next_try %v, want %q", got, tc.want)
			}
			if up, has := data["upgrade"]; tc.upgrade != has || (has && up != true) {
				t.Errorf("upgrade %v (present %v), want present only for an upgrade's charge, as true", up, has)
			}
			if data["amount"] != "€24.20" || data["update_url"] != "https://pulse.test/settings/organization/billing" {
				t.Errorf("data %v, want the amount and the Billing page", data)
			}
			if d := dunningOutcome("sent") - before; d != 1 {
				t.Errorf("sent moved by %v, want 1", d)
			}
		})
	}
}
