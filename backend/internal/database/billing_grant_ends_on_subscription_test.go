//go:build !community

package database

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// A paid subscription replaces a manual grant. The writers that can store a NEW Mollie subscription id (the
// first-payment activation and the other updateOrgSubscriptionTx callers, UpdateBillingIDs, ApplyResume) end the
// grant: grant_expires_on and grant_end_notice_for go to NULL (newSubscriptionEndsGrantSet). Before 08-11-2026 nothing
// cleared them, and Warden labelled a workspace that had moved from a grant to a paid plan "manual grant".
//
// MUTATION CHECKS (08-11-2026): newSubscriptionEndsGrantSet returning "" turns every case of
// TestBillingNewSubscriptionEndsGrant red; dropping its IS DISTINCT FROM turns TestBillingSameSubscriptionKeepsGrant
// red; dropping its COALESCE(...) <> '' turns TestBillingEmptySubscriptionKeepsGrant red; IsGrant without its
// subscription test turns TestBillingOnGrantIsTheOneDefinition red on both read paths.

// seedGrantRow seeds a pioneer grant ending on end, its end-of-plan notice already recorded for that date, with the
// given stored subscription id (a real grant stores an empty string; nil stores NULL, which the read path cannot scan,
// so only TestBillingEmptySubscriptionKeepsGrant uses it, and it reads only after the write has stored an empty id).
func seedGrantRow(t *testing.T, c *Client, orgID string, end billingstate.ChargeDate, storedSub *string) {
	t.Helper()
	seedBilling(t, c, orgID, "pioneer", billingstate.StatusActive, 100000, billingstate.ChargeDate{})
	if _, err := c.getDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET billing_subscription_id = $2, grant_expires_on = $3, grant_end_notice_for = $3
		 WHERE organization_id = $1`, orgID, storedSub, end); err != nil {
		t.Fatalf("seed grant: %v", err)
	}
}

// grantColumns reads both grant columns from the row (OrganizationBilling carries no notice field).
func grantColumns(t *testing.T, c *Client, orgID string) (expires, notice sql.NullTime) {
	t.Helper()
	if err := c.getDB().QueryRowContext(context.Background(),
		`SELECT grant_expires_on, grant_end_notice_for FROM organization_billing WHERE organization_id = $1`, orgID).
		Scan(&expires, &notice); err != nil {
		t.Fatalf("read grant columns: %v", err)
	}
	return expires, notice
}

func storedSubID(s string) *string { return &s }

// activateForGrantTest runs the first-payment activation the webhook runs after a checkout.
func activateForGrantTest(t *testing.T, c *Client, orgID, subID string) error {
	t.Helper()
	ctx := context.Background()
	paymentID := "tr_grant_" + orgID
	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, orgID); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	return c.ApplySubscriptionActivation(ctx, SubscriptionActivationInput{
		OrgID: orgID, CustomerID: "cst_paid", SubscriptionID: subID,
		PlanID: "business", Interval: "month", PageviewLimit: 1000000,
		NextChargeOn: billingstate.ChargeDateFromTime(time.Now().Add(30 * 24 * time.Hour)),
		MandateID:    "mdt_paid", LastPaymentAt: time.Now(), LastPaymentID: paymentID,
		Invoice: InvoiceMirrorInput{
			ProviderPaymentID: paymentID, AmountCents: 4900, VATCents: 1029, TotalCents: 5929,
			Currency: "EUR", Status: "paid", DocumentType: "invoice",
			BillingCountry: "BE", VATScenario: "domestic", OdooSyncStatus: billingstate.OdooPending,
		},
		WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventFirstPayment,
	})
}

type subscriptionWriter struct {
	name  string
	write func(t *testing.T, c *Client, orgID, subID string) error
}

func subscriptionWriters() []subscriptionWriter {
	next := billingstate.ChargeDateFromTime(time.Now().Add(30 * 24 * time.Hour))
	return []subscriptionWriter{
		{"first-payment activation", activateForGrantTest},
		{"UpdateOrgSubscription", func(t *testing.T, c *Client, orgID, subID string) error {
			return c.UpdateOrgSubscription(context.Background(), orgID, "cst_paid", subID, billingstate.StatusActive,
				"business", "month", 1000000, next)
		}},
		{"UpdateBillingIDs", func(t *testing.T, c *Client, orgID, subID string) error {
			return c.UpdateBillingIDs(context.Background(), orgID, "cst_paid", subID)
		}},
		{"ApplyResume", func(t *testing.T, c *Client, orgID, subID string) error {
			return c.ApplyResume(context.Background(), orgID, subID)
		}},
	}
}

func TestBillingNewSubscriptionEndsGrant(t *testing.T) {
	c := billingTxTestDB(t)
	end := billingstate.NewChargeDate(2027, time.September, 14)
	for _, w := range subscriptionWriters() {
		t.Run(w.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			seedGrantRow(t, c, orgID, end, storedSubID(""))
			if !mustGetBilling(t, c, orgID).OnGrant {
				t.Fatal("seeded row is not a grant: the case tests nothing")
			}

			if err := w.write(t, c, orgID, "sub_paid"); err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}

			if expires, notice := grantColumns(t, c, orgID); expires.Valid || notice.Valid {
				t.Errorf("grant_expires_on=%v grant_end_notice_for=%v after a new subscription, want both NULL",
					expires, notice)
			}
			ob := mustGetBilling(t, c, orgID)
			if ob.OnGrant || !ob.GrantExpiresOn.IsZero() {
				t.Errorf("on_grant=%v grant_expires_on=%q, want false and empty", ob.OnGrant, ob.GrantExpiresOn.String())
			}
			if ob.BillingSubscriptionID != "sub_paid" {
				t.Errorf("subscription id = %q, want sub_paid", ob.BillingSubscriptionID)
			}
		})
	}
}

// AdminGrantPlan may put a grant on top of a live subscription on purpose, and every later webhook for that
// subscription writes the same id again: that must not end the grant.
func TestBillingSameSubscriptionKeepsGrant(t *testing.T) {
	c := billingTxTestDB(t)
	end := billingstate.NewChargeDate(2027, time.April, 27)
	for _, w := range subscriptionWriters()[1:] { // activation claims a first payment; not a same-id path
		t.Run(w.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			seedGrantRow(t, c, orgID, end, storedSubID("sub_live"))

			if err := w.write(t, c, orgID, "sub_live"); err != nil {
				t.Fatalf("%s: %v", w.name, err)
			}

			expires, notice := grantColumns(t, c, orgID)
			if !expires.Valid || !notice.Valid {
				t.Fatalf("grant_expires_on=%v grant_end_notice_for=%v, want both kept: the same subscription id is no new subscription",
					expires, notice)
			}
			if got := billingstate.ChargeDateFromTime(expires.Time); !got.Equal(end) {
				t.Errorf("grant_expires_on = %q, want %q", got.String(), end.String())
			}
		})
	}
}

// An empty id is no subscription, whatever the row stored before (NULL on old rows).
func TestBillingEmptySubscriptionKeepsGrant(t *testing.T) {
	c := billingTxTestDB(t)
	end := billingstate.NewChargeDate(2027, time.April, 27)
	orgID := uniqueOrgID(t)
	seedGrantRow(t, c, orgID, end, nil)

	if err := c.UpdateBillingIDs(context.Background(), orgID, "cst_only", ""); err != nil {
		t.Fatalf("UpdateBillingIDs: %v", err)
	}

	if expires, notice := grantColumns(t, c, orgID); !expires.Valid || !notice.Valid {
		t.Errorf("grant_expires_on=%v grant_end_notice_for=%v, want both kept: an empty id starts no subscription",
			expires, notice)
	}
	if !mustGetBilling(t, c, orgID).OnGrant {
		t.Error("on_grant = false, want true: the grant is untouched")
	}
}

// on_grant is billingstate.IsGrant on BOTH read paths (GetOrganizationBilling's scanBillingRow and
// ListOrganizationBilling's own scan, two hand-maintained lists that have drifted before).
func TestBillingOnGrantIsTheOneDefinition(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	end := billingstate.NewChargeDate(2027, time.April, 27)

	type row struct {
		name, plan, status string
		sub                *string
		grantEnd           *billingstate.ChargeDate
		want               bool
	}
	rows := []row{
		{"a grant", "pioneer", billingstate.StatusActive, storedSubID(""), &end, true},
		{"paying, an old grant date on the row", "business", billingstate.StatusActive, storedSubID("sub_live"), &end, false},
		{"a grant that ended: free, date kept", "free", billingstate.StatusCanceled, storedSubID(""), &end, false},
		{"no end date", "pioneer", billingstate.StatusActive, storedSubID(""), nil, false},
	}
	ids := make(map[string]row, len(rows))
	for _, r := range rows {
		orgID := uniqueOrgID(t)
		seedBilling(t, c, orgID, r.plan, r.status, 100000, billingstate.ChargeDate{})
		var grantEnd interface{}
		if r.grantEnd != nil {
			grantEnd = *r.grantEnd
		}
		if _, err := c.getDB().ExecContext(ctx, `
			UPDATE organization_billing SET billing_subscription_id = $2, grant_expires_on = $3
			 WHERE organization_id = $1`, orgID, r.sub, grantEnd); err != nil {
			t.Fatalf("seed %s: %v", r.name, err)
		}
		ids[orgID] = r
		if got := mustGetBilling(t, c, orgID).OnGrant; got != r.want {
			t.Errorf("GetOrganizationBilling, %s: on_grant = %v, want %v", r.name, got, r.want)
		}
	}

	list, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("ListOrganizationBilling: %v", err)
	}
	seen := 0
	for _, b := range list {
		r, ok := ids[b.OrganizationID]
		if !ok {
			continue
		}
		seen++
		if b.OnGrant != r.want {
			t.Errorf("ListOrganizationBilling, %s: on_grant = %v, want %v", r.name, b.OnGrant, r.want)
		}
	}
	if seen != len(rows) {
		t.Fatalf("ListOrganizationBilling returned %d of the %d seeded rows", seen, len(rows))
	}
}
