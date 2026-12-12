//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The reads behind the operator's billing view (billingoverview). The windows sit in 2031 so that rows other tests
// write at NOW() fall outside them; every assertion still looks only at the rows this test seeded.

func boAt(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func boExec(t *testing.T, db *database.Client, q string, args ...any) {
	t.Helper()
	if _, err := db.DB().Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// TestListBillingOverviewRows reads every billing row with the fields the view decides from.
//
// MUST FAIL ON: a NULL column failing the scan or read as anything but empty (a row written before the pending,
// cancellation, country and VAT columns existed has NULLs in them); a date read on another day; a time lost; the
// subscription id dropped (it is what tells a paid subscription from a grant).
func TestListBillingOverviewRows(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	full := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, full, "business")
	boExec(t, db, `UPDATE organization_billing
		   SET billing_interval = 'month', pageview_limit = 50000, subscription_status = 'past_due',
		       billing_subscription_id = 'sub_overview', next_charge_on = '2031-04-10', grant_expires_on = '2031-05-01',
		       grant_end_notice_for = '2031-05-01', cancel_at_period_end = TRUE, cancel_effective_at = $2,
		       pending_plan_id = 'business', pending_limit = 100000, pending_interval = 'year', payment_failed_at = $3,
		       last_payment_at = $4, billing_country = 'NL', vat_id = 'NL123456789B01'
		 WHERE organization_id = $1`,
		full, boAt(t, "2031-04-10T00:00:00Z"), boAt(t, "2031-04-02T09:30:00Z"), boAt(t, "2031-03-10T08:00:00Z"))

	// A row from before the newer columns: every one of them NULL.
	bare := dbtesting.SeedOrg(t, db)
	dbtesting.SetOrgPlan(t, db, bare, "free")
	boExec(t, db, `UPDATE organization_billing
		   SET billing_subscription_id = NULL, cancel_at_period_end = NULL, pending_plan_id = NULL, pending_limit = NULL,
		       pending_interval = NULL, billing_country = NULL, vat_id = NULL, next_charge_on = NULL, grant_expires_on = NULL
		 WHERE organization_id = $1`, bare)

	rows, err := db.ListBillingOverviewRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.BillingOverviewRow{}
	for _, r := range rows {
		got[r.OrganizationID] = r
	}

	r, ok := got[full]
	if !ok {
		t.Fatal("the full row is missing")
	}
	if r.PlanID != "business" || r.BillingInterval != "month" || r.PageviewLimit != 50000 || r.SubscriptionStatus != "past_due" ||
		r.SubscriptionID != "sub_overview" || r.BillingCountry != "NL" || r.VatID != "NL123456789B01" {
		t.Errorf("full row %+v", r)
	}
	if r.NextChargeOn.String() != "2031-04-10" || r.GrantExpiresOn.String() != "2031-05-01" || r.GrantEndNoticeFor.String() != "2031-05-01" {
		t.Errorf("dates: next %s grant %s notice %s", r.NextChargeOn, r.GrantExpiresOn, r.GrantEndNoticeFor)
	}
	if !r.CancelAtPeriodEnd || r.CancelEffectiveAt == nil || !r.CancelEffectiveAt.Equal(boAt(t, "2031-04-10T00:00:00Z")) {
		t.Errorf("cancellation: %t at %v", r.CancelAtPeriodEnd, r.CancelEffectiveAt)
	}
	if r.PendingPlanID != "business" || r.PendingLimit != 100000 || r.PendingInterval != "year" {
		t.Errorf("pending: %q %d %q", r.PendingPlanID, r.PendingLimit, r.PendingInterval)
	}
	if r.PaymentFailedAt == nil || !r.PaymentFailedAt.Equal(boAt(t, "2031-04-02T09:30:00Z")) ||
		r.LastPaymentAt == nil || !r.LastPaymentAt.Equal(boAt(t, "2031-03-10T08:00:00Z")) {
		t.Errorf("failed %v last paid %v", r.PaymentFailedAt, r.LastPaymentAt)
	}

	b, ok := got[bare]
	if !ok {
		t.Fatal("the row with NULL columns is missing")
	}
	if b.SubscriptionID != "" || b.CancelAtPeriodEnd || b.CancelEffectiveAt != nil || b.PendingPlanID != "" || b.PendingLimit != 0 ||
		b.PendingInterval != "" || b.BillingCountry != "" || b.VatID != "" || !b.NextChargeOn.IsZero() || !b.GrantExpiresOn.IsZero() ||
		b.PaymentFailedAt != nil || b.LastPaymentAt != nil {
		t.Errorf("row with NULL columns read as %+v, want every one empty", b)
	}
}

// TestListBillingMoney reads the payments and credit notes booked in a half-open window.
//
// MUST FAIL ON: the window's first instant left out or its end let in; a credit note's negative amounts turned round
// (the view relies on the sign); a credit note's source payment lost; a payment's status or document type misread.
func TestListBillingMoney(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	tag := uuid.New().String()[:8]
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM invoices WHERE org_id = $1`, org) })

	ins := func(id, doc, status string, net, vat int64, booked, source string) {
		t.Helper()
		var src any
		if source != "" {
			src = source
		}
		boExec(t, db, `INSERT INTO invoices (org_id, provider_payment_id, amount_cents, vat_cents, total_cents, status,
		                                     document_type, created_at, source_payment_id)
		               VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			org, id+"_"+tag, net, vat, net+vat, status, doc, boAt(t, booked), src)
	}
	ins("tr_before", "invoice", "paid", 1240, 260, "2031-03-31T23:59:59Z", "")
	ins("tr_first", "invoice", "paid", 1240, 260, "2031-04-01T00:00:00Z", "")
	ins("refund_in_re", "credit_note", "refunded", -400, -84, "2031-04-15T10:00:00Z", "tr_first_"+tag)
	ins("tr_end", "invoice", "paid", 1240, 260, "2031-05-01T00:00:00Z", "")

	rows, err := db.ListBillingMoney(ctx, boAt(t, "2031-04-01T00:00:00Z"), boAt(t, "2031-05-01T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	var mine []database.BillingMoneyRow
	for _, m := range rows {
		if m.OrganizationID == org {
			mine = append(mine, m)
		}
	}
	if len(mine) != 2 {
		t.Fatalf("read %d of this test's rows, want the two inside the window: %+v", len(mine), mine)
	}
	p, c := mine[0], mine[1]
	if p.ProviderPaymentID != "tr_first_"+tag || p.DocumentType != "invoice" || p.Status != "paid" || p.AmountCents != 1240 ||
		p.VATCents != 260 || p.TotalCents != 1500 || !p.BookedAt.Equal(boAt(t, "2031-04-01T00:00:00Z")) || p.SourcePaymentID != "" {
		t.Errorf("payment %+v", p)
	}
	if c.DocumentType != "credit_note" || c.Status != "refunded" || c.AmountCents != -400 || c.VATCents != -84 || c.TotalCents != -484 ||
		c.SourcePaymentID != "tr_first_"+tag {
		t.Errorf("credit note %+v", c)
	}
}

// TestListBillingChargebacks reads the chargebacks recorded in a window, with the charged-back payment's amounts.
//
// MUST FAIL ON: a chargeback whose claim did not complete counted (its transaction rolled back, the payment was not
// marked); another event type counted; a chargeback of a payment Pulse never booked dropped, or given an amount; the
// team lost when the payment was never booked.
func TestListBillingChargebacks(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	tag := uuid.New().String()[:8]
	booked, unbooked, failed, refund := "tr_cb_"+tag, "tr_cb_unbooked_"+tag, "tr_cb_failed_"+tag, "re_cb_"+tag
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM invoices WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM billing_webhook_events WHERE org_id = $1`, org)
	})
	boExec(t, db, `INSERT INTO invoices (org_id, provider_payment_id, amount_cents, vat_cents, total_cents, status, document_type, created_at)
	               VALUES ($1, $2, 1240, 260, 1500, 'refunded', 'invoice', $3)`, org, booked, boAt(t, "2031-03-20T10:00:00Z"))
	claim := func(payment, event, status string, completed *time.Time) {
		t.Helper()
		boExec(t, db, `INSERT INTO billing_webhook_events (payment_id, event_type, org_id, status, completed_at)
		               VALUES ($1, $2, $3, $4, $5)`, payment, event, org, status, completed)
	}
	in := boAt(t, "2031-04-10T10:00:00Z")
	claim(booked, "chargeback", "done", &in)
	claim(unbooked, "chargeback", "done", &in)
	claim(failed, "chargeback", "failed", nil)
	claim(refund, "refund_in", "done", &in)

	rows, err := db.ListBillingChargebacks(ctx, boAt(t, "2031-04-01T00:00:00Z"), boAt(t, "2031-05-01T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]database.BillingChargeback{}
	for _, c := range rows {
		if c.PaymentID == booked || c.PaymentID == unbooked || c.PaymentID == failed || c.PaymentID == refund {
			got[c.PaymentID] = c
		}
	}
	if len(got) != 2 {
		t.Fatalf("read %d chargebacks, want the booked and the unbooked one: %+v", len(got), got)
	}
	b := got[booked]
	if b.OrganizationID != org || !b.RecordedAt.Equal(in) || b.AmountCents == nil || *b.AmountCents != 1240 ||
		b.VATCents == nil || *b.VATCents != 260 || b.TotalCents == nil || *b.TotalCents != 1500 {
		t.Errorf("booked chargeback %+v", b)
	}
	u, ok := got[unbooked]
	if !ok || u.OrganizationID != org || u.AmountCents != nil || u.TotalCents != nil {
		t.Errorf("unbooked chargeback %+v (present %t), want the team from the claim and no amount", u, ok)
	}
}

// TestListOpenRefundIntents reads every refund still in flight and every refund that failed since a day, with the
// refunded payment's VAT case.
//
// MUST FAIL ON: a settled refund listed (its credit note is the record); a refund that failed before the day listed;
// an in-flight refund left out because it was issued long ago; the refunded payment's VAT case lost, or one invented
// for a payment Pulse never booked.
func TestListOpenRefundIntents(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	tag := uuid.New().String()[:8]
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM refund_intents WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM invoices WHERE org_id = $1`, org)
	})
	boExec(t, db, `INSERT INTO invoices (org_id, provider_payment_id, amount_cents, vat_cents, total_cents, status, document_type,
	                                     billing_country, vat_scenario, created_at)
	               VALUES ($1, $2, 1240, 0, 1240, 'paid', 'invoice', 'NL', 'eu_reverse_charge', $3)`,
		org, "tr_ri_booked_"+tag, boAt(t, "2030-12-20T10:00:00Z"))
	intent := func(refund, payment string, cents int64, issued string, settled, failed *time.Time) {
		t.Helper()
		boExec(t, db, `INSERT INTO refund_intents (refund_id, org_id, source_payment_id, amount_cents, issued_at, settled_at, failed_at)
		               VALUES ($1, $2, $3, $4, $5, $6, $7)`, refund+"_"+tag, org, payment, cents, boAt(t, issued), settled, failed)
	}
	failedIn, failedBefore, settled := boAt(t, "2031-04-05T10:00:00Z"), boAt(t, "2031-03-01T10:00:00Z"), boAt(t, "2031-04-06T10:00:00Z")
	intent("re_old_in_flight", "tr_ri_booked_"+tag, 600, "2031-01-01T10:00:00Z", nil, nil)
	intent("re_unbooked", "tr_ri_unbooked_"+tag, 500, "2031-04-02T10:00:00Z", nil, nil)
	intent("re_failed_in", "tr_ri_booked_"+tag, 300, "2031-04-01T10:00:00Z", nil, &failedIn)
	intent("re_failed_before", "tr_ri_booked_"+tag, 200, "2031-02-01T10:00:00Z", nil, &failedBefore)
	intent("re_settled", "tr_ri_booked_"+tag, 100, "2031-04-03T10:00:00Z", &settled, nil)

	rows, err := db.ListOpenRefundIntents(ctx, boAt(t, "2031-04-01T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	var mine []database.OpenRefundIntent
	for _, r := range rows {
		if r.OrganizationID == org {
			mine = append(mine, r)
		}
	}
	if len(mine) != 3 {
		t.Fatalf("read %d of this test's refunds, want the two in flight and the one that failed in the window: %+v", len(mine), mine)
	}
	old, failed, unbooked := mine[0], mine[1], mine[2] // by issue time
	if old.AmountCents != 600 || old.FailedAt != nil || !old.SourceBooked || old.SourceVATScenario != "eu_reverse_charge" || old.SourceCountry != "NL" {
		t.Errorf("old in-flight refund %+v", old)
	}
	if failed.AmountCents != 300 || failed.FailedAt == nil || !failed.FailedAt.Equal(failedIn) {
		t.Errorf("failed refund %+v", failed)
	}
	if unbooked.AmountCents != 500 || unbooked.SourceBooked || unbooked.SourceVATScenario != "" || unbooked.SourceCountry != "" {
		t.Errorf("refund of an unbooked payment %+v", unbooked)
	}
}
