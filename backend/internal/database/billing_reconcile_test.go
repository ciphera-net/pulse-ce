//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func seedReconcileBilling(t *testing.T, c *database.Client, orgID, customerID, subID, lastPaymentID string) {
	t.Helper()
	ctx := context.Background()
	_, err := c.DB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, last_payment_id, last_payment_at, next_charge_on)
		VALUES ($1, $2, $3, 'solo', 'month', 10000, 'active', $4, NOW(), $5)`,
		orgID, customerID, subID, lastPaymentID, billingstate.NewChargeDate(2026, time.September, 15))
	if err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
		_, _ = c.DB().ExecContext(ctx, `DELETE FROM invoices WHERE org_id = $1`, orgID)
	})
}

func seedPaidInvoice(t *testing.T, c *database.Client, orgID, paymentID string) {
	t.Helper()
	if err := c.UpsertInvoiceMirror(context.Background(), orgID, paymentID,
		700, 147, 847, "EUR", "paid", "invoice", "BE", "domestic",
		billingstate.OdooSynced, nil, nil); err != nil {
		t.Fatalf("seed invoice mirror: %v", err)
	}
}

// TestBillingReconcileChargedButUnbooked is tier 1 of the money invariant: every
// last_payment_id must have a matching invoices row.
//
// This is the state the 15-08-2026 incident produced and nothing looked at. The skip
// path wrote last_payment_id at 02:50:24 without booking anything, so the invariant
// was false from 02:50 — while the only detector that existed
// (PulseBillingRenewalOverdue) was anchored to period end and would not have fired
// until ~17-08 12:24. Tier 1 is anchored to nothing: it is a state predicate, not a
// deadline, which is the whole reason it collapses detection latency.
//
// 🔴 With the seen-only writer removed, this must read PERMANENTLY ZERO in
// production. Any non-zero is a write-path regression.
//
// MUTATION CHECK: drop the NOT EXISTS clause and the "booked" subtest reports 1.
func TestBillingReconcileChargedButUnbooked(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	before, err := c.CountChargedButUnbooked(ctx)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}

	t.Run("a payment recorded but never booked is counted", func(t *testing.T) {
		orgID := dbtesting.SeedOrg(t, c)
		seedReconcileBilling(t, c, orgID, "cst_unbooked", "sub_x", "tr_JXadytM6YKFz2iytd2QVJ")

		got, err := c.CountChargedButUnbooked(ctx)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		if got != before+1 {
			t.Errorf("count = %d, want %d", got, before+1)
		}

		rows, err := c.ListChargedButUnbooked(ctx, 20)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if rows[orgID] != "tr_JXadytM6YKFz2iytd2QVJ" {
			t.Errorf("detail for %s = %q, want the payment id — a bare count is not actionable", orgID, rows[orgID])
		}
	})

	t.Run("the same payment with an invoice is not counted", func(t *testing.T) {
		orgID := dbtesting.SeedOrg(t, c)
		seedReconcileBilling(t, c, orgID, "cst_booked", "sub_y", "tr_booked_ok")
		seedPaidInvoice(t, c, orgID, "tr_booked_ok")

		got, err := c.CountChargedButUnbooked(ctx)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		if got != before {
			t.Errorf("count = %d, want %d — a booked payment must not be flagged", got, before)
		}
	})

	t.Run("an empty last_payment_id is absence, not an unbooked payment", func(t *testing.T) {
		// Both pioneer grant rows are in this state. Counting them would make the
		// invariant permanently non-zero, which is the fastest way to make an alert
		// meaningless.
		orgID := dbtesting.SeedOrg(t, c)
		seedReconcileBilling(t, c, orgID, "cst_grant", "", "")

		got, err := c.CountChargedButUnbooked(ctx)
		if err != nil {
			t.Fatalf("count: %v", err)
		}
		if got != before {
			t.Errorf("count = %d, want %d — a grant has no payment to book", got, before)
		}
	})
}

// TestBillingReconcileSubjectsIsNotNarrowerThanItsSubject: the sweep must include
// CANCELED orgs.
//
// A canceled org's captured payment still needs an invoice, and "the monitor was
// narrower than the thing it monitored" is a failure this codebase has already paid
// for twice — a drift check with a 14-day window against 90 days of convictions, and
// a rule published as retired while it was still convicting real people. Filtering
// to active subscriptions here would make the sweep blind to exactly the population
// most likely to hold a stranded payment.
func TestBillingReconcileSubjectsIsNotNarrowerThanItsSubject(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	canceled := dbtesting.SeedOrg(t, c)
	seedReconcileBilling(t, c, canceled, "cst_canceled", "sub_gone", "tr_canceled_pay")
	if _, err := c.DB().ExecContext(ctx,
		`UPDATE organization_billing SET subscription_status = 'canceled' WHERE organization_id = $1`, canceled); err != nil {
		t.Fatalf("set canceled: %v", err)
	}

	// A pre-Mollie (Chargebee) customer id, as production actually carries on
	// pioneer org 2c1f74ec. It must still be RETURNED — deciding it is unscannable
	// is the caller's job, and the caller counts what it skips.
	legacy := dbtesting.SeedOrg(t, c)
	seedReconcileBilling(t, c, legacy, "BTLiH9VHollYO19Zn", "BTca68VHolleO197M", "")

	subjects, err := c.ListReconcileSubjects(ctx)
	if err != nil {
		t.Fatalf("list subjects: %v", err)
	}
	found := map[string]database.ReconcileSubject{}
	for _, s := range subjects {
		found[s.OrganizationID] = s
	}

	if _, ok := found[canceled]; !ok {
		t.Error("a canceled org was excluded from the sweep — its captured payment still needs an invoice")
	}
	if s, ok := found[legacy]; !ok {
		t.Error("an org with a non-Mollie customer id was excluded from the sweep before anything could count it as a coverage gap")
	} else if s.BillingCustomerID != "BTLiH9VHollYO19Zn" {
		t.Errorf("customer id = %q, want the legacy id verbatim", s.BillingCustomerID)
	}
}

func TestBillingReconcilePaymentsWithoutInvoice(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	orgID := dbtesting.SeedOrg(t, c)
	seedReconcileBilling(t, c, orgID, "cst_batch", "sub_b", "")
	seedPaidInvoice(t, c, orgID, "tr_has_invoice")

	missing, err := c.PaymentsWithoutInvoice(ctx, []string{"tr_has_invoice", "tr_missing_1", "tr_missing_2"})
	if err != nil {
		t.Fatalf("PaymentsWithoutInvoice: %v", err)
	}
	got := map[string]bool{}
	for _, id := range missing {
		got[id] = true
	}
	if got["tr_has_invoice"] {
		t.Error("a payment WITH an invoice was reported missing")
	}
	if !got["tr_missing_1"] || !got["tr_missing_2"] {
		t.Errorf("missing = %v, want both unbooked ids", missing)
	}

	t.Run("an empty input is not an error", func(t *testing.T) {
		out, err := c.PaymentsWithoutInvoice(ctx, nil)
		if err != nil || len(out) != 0 {
			t.Errorf("got %v, %v; want empty, nil", out, err)
		}
	})
}
