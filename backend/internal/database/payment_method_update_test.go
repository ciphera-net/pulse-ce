//go:build !community

package database_test

// Migration 257: the payment method update a team started last, and whether the webhook stored it. DB-backed;
// selected by ci/selectors/test/integration/internal/database/settings-cleanups.txt.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// A team with no billing row has nothing to record; with one, the latest update replaces the one before, and it reads
// as stored only once the webhook's claim of THAT payment is done. The two columns go together and the payment is
// never empty.
//
// MUTATION CHECKS (07-11-2026, by hand, against a disposable Postgres 16 with every migration applied): dropping
// e.status = 'done' fails the processing assertion; matching the claim by team instead of by payment fails the
// assertion after the second update; dropping the pair CHECK or the not-empty CHECK fails its assertion.
func TestPaymentMethodUpdateRecordAndRead(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := uuid.NewString()
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM billing_webhook_events WHERE org_id = $1`, org)
		_, _ = c.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org)
	})

	if err := c.RecordPaymentMethodUpdate(ctx, org, "tr_none"); !errors.Is(err, database.ErrNoBillingRow) {
		t.Fatalf("a team with no billing row: err %v, want ErrNoBillingRow", err)
	}
	if u, err := c.GetPaymentMethodUpdate(ctx, org); err != nil || u != nil {
		t.Fatalf("a team with no billing row reads %+v, %v; want nothing", u, err)
	}

	if _, err := c.DB().Exec(`
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, billing_country, created_at, updated_at)
		VALUES ($1, 'cst_pmu', 'sub_pmu', 'business', 'month', 100000, 'active', 'BE', NOW(), NOW())`, org); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	if u, err := c.GetPaymentMethodUpdate(ctx, org); err != nil || u != nil {
		t.Fatalf("before any update: %+v, %v; want nothing", u, err)
	}

	first, second := "tr_pmu_"+uuid.NewString()[:8], "tr_pmu_"+uuid.NewString()[:8]
	if err := c.RecordPaymentMethodUpdate(ctx, org, first); err != nil {
		t.Fatalf("RecordPaymentMethodUpdate: %v", err)
	}
	read := func() *database.PaymentMethodUpdate {
		t.Helper()
		u, err := c.GetPaymentMethodUpdate(ctx, org)
		if err != nil || u == nil {
			t.Fatalf("GetPaymentMethodUpdate: %+v, %v", u, err)
		}
		return u
	}
	if u := read(); u.PaymentID != first || u.StartedAt.IsZero() || u.Stored {
		t.Fatalf("after the first update: %+v, want %s, started, not stored", u, first)
	}

	claim := func(paymentID, status string) {
		t.Helper()
		if _, err := c.DB().Exec(`
			INSERT INTO billing_webhook_events (payment_id, event_type, org_id, status) VALUES ($1, $2, $3, $4)
			ON CONFLICT (payment_id, event_type) DO UPDATE SET status = EXCLUDED.status`,
			paymentID, billingstate.EventMandateUpdate, org, status); err != nil {
			t.Fatalf("claim: %v", err)
		}
	}
	claim(first, "processing")
	if read().Stored {
		t.Error("a claim still processing reads as stored")
	}
	claim(first, "done")
	if !read().Stored {
		t.Error("a done mandate_update claim does not read as stored")
	}

	if err := c.RecordPaymentMethodUpdate(ctx, org, second); err != nil {
		t.Fatalf("RecordPaymentMethodUpdate (second): %v", err)
	}
	if u := read(); u.PaymentID != second || u.Stored {
		t.Errorf("after a second update: %+v, want %s, not stored (the done claim is the first payment's)", u, second)
	}

	var pqErr *pq.Error
	_, err := c.DB().Exec(`UPDATE organization_billing SET payment_method_update_started_at = NULL WHERE organization_id = $1`, org)
	if !errors.As(err, &pqErr) || pqErr.Code != "23514" {
		t.Errorf("a payment without its start: err %v, want check_violation (23514)", err)
	}
	err = c.RecordPaymentMethodUpdate(ctx, org, "")
	if !errors.As(err, &pqErr) || pqErr.Code != "23514" {
		t.Errorf("an empty payment id: err %v, want check_violation (23514)", err)
	}
}
