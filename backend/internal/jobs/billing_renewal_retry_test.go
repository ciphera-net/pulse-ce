//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Pulse's tries of a failed renewal in the billing pass and the reconciler (billing_renewal_retry.go), without a
// database: the pass runs against an in-memory store whose writes are the compare-and-sets of the SQL
// (internal/database/billing_renewal_retry.go), and a Mollie fake that writes what it is asked into the same log, so
// the order of claim and charge is observable. The SQL itself is tested in billing_renewal_retry_db_test.go and
// internal/database.

var (
	// renewalDeclinedAt is when the team's monthly renewal was declined (payment_failed_at), the shape of the 08-12-2026
	// decline: Mollie made the charge at 04:35:25 and ended the subscription in the same second.
	renewalDeclinedAt = time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	// renewalNow is the pass's clock: the first try came due an hour ago.
	renewalNow = renewalDeclinedAt.Add(25 * time.Hour)
)

// dueRenewalTry is a team whose renewal was declined at renewalDeclinedAt and whose first try is due an hour before
// renewalNow: past due, a Mollie customer and its ended subscription, no try made yet.
func dueRenewalTry(f func(*database.OrganizationBilling)) *database.OrganizationBilling {
	failed, due := renewalDeclinedAt, renewalDeclinedAt.Add(24*time.Hour)
	ob := &database.OrganizationBilling{
		OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1", BillingMandateID: "mdt_pinned",
		BillingCountry: "BE", PlanID: "business", BillingInterval: "month", PageviewLimit: 100000,
		SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed, RenewalRetryAt: &due,
	}
	if f != nil {
		f(ob)
	}
	return ob
}

// declinedRenewal is the failed renewal as Mollie lists it: the subscription's charge on its pinned card mandate,
// made four seconds before Pulse recorded the failure.
func declinedRenewal() billing.MolliePaymentSummary {
	return billing.MolliePaymentSummary{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_1", MandateID: "mdt_pinned",
		Method: "creditcard", CreatedAt: renewalDeclinedAt.Add(-4 * time.Second), Metadata: map[string]string{}}
}

func validCard(id string) billing.MollieMandate {
	return billing.MollieMandate{ID: id, Method: "creditcard", Status: "valid"}
}

// mollieAnswer is Mollie's structured error answer with status, as the SDK returns it, wrapped as the client wraps it.
func mollieAnswer(status int) error {
	return fmt.Errorf("mollie call: %w", &mollie.BaseError{Status: status, Title: "Error", Detail: "an answer"})
}

// ---------- the in-memory store ----------

// renewalStore is an in-memory renewalRetryStore (and renewalJoinStore) whose writes are the compare-and-sets of
// internal/database/billing_renewal_retry.go.
type renewalStore struct {
	rows       map[string]*database.OrganizationBilling
	invoices   map[string]int // provider payment id -> total cents booked
	log        *[]string
	locked     string
	failRecord error
}

func newRenewalStore(log *[]string, rows ...*database.OrganizationBilling) *renewalStore {
	s := &renewalStore{rows: map[string]*database.OrganizationBilling{}, invoices: map[string]int{}, log: log}
	for _, ob := range rows {
		s.rows[ob.OrganizationID] = ob
	}
	return s
}

func (s *renewalStore) note(e string) { *s.log = append(*s.log, e) }

func (s *renewalStore) ListRenewalRetriesDue(_ context.Context, now time.Time, limit int) ([]string, error) {
	var ids []string
	for id, ob := range s.rows {
		if ob.RenewalRetryAt != nil && !ob.RenewalRetryAt.After(now) && ob.SubscriptionStatus == billingstate.StatusPastDue {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

func (s *renewalStore) WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error {
	s.note("lock:" + orgID)
	s.locked = orgID
	defer func() { s.locked = ""; s.note("unlock:" + orgID) }()
	return fn(ctx)
}

func (s *renewalStore) GetOrganizationBilling(_ context.Context, orgID string) (*database.OrganizationBilling, error) {
	ob, ok := s.rows[orgID]
	if !ok {
		return nil, nil
	}
	c := *ob
	return &c, nil
}

func (s *renewalStore) GetBillingOffer(context.Context, string) (*database.BillingOffer, error) {
	return nil, errors.New("no offers in this store")
}

func (s *renewalStore) PaymentsWithoutInvoice(_ context.Context, ids []string) ([]string, error) {
	var missing []string
	for _, id := range ids {
		if _, ok := s.invoices[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

func (s *renewalStore) StartRenewalRetries(_ context.Context, st database.RenewalRetryStart) (bool, error) {
	ob := s.rows[st.OrgID]
	if ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil ||
		!ob.PaymentFailedAt.Equal(st.FailedAt) || ob.CancelAtPeriodEnd ||
		ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
		return false, nil
	}
	due := st.DueAt
	ob.RenewalRetries, ob.RenewalRetryAt = st.Retries, &due
	s.note(fmt.Sprintf("start:%s:%d", st.OrgID, st.Retries))
	return true, nil
}

func (s *renewalStore) SkipRenewalRetries(_ context.Context, sk database.RenewalRetrySkip) (bool, error) {
	ob := s.rows[sk.OrgID]
	if ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil ||
		!ob.PaymentFailedAt.Equal(sk.FailedAt) || ob.CancelAtPeriodEnd ||
		ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
		return false, nil
	}
	ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = sk.MaxRetries, nil, "", nil
	s.note("skip:" + sk.OrgID)
	return true, nil
}

func (s *renewalStore) MarkRenewalRetriesOver(_ context.Context, orgID string, failedAt time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil ||
		!ob.PaymentFailedAt.Equal(failedAt) || ob.CancelAtPeriodEnd || ob.RenewalRetriesEndedAt != nil ||
		ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryClaimedAt != nil {
		return false, nil
	}
	at := time.Now()
	ob.RenewalRetriesEndedAt = &at
	s.note("over:" + orgID)
	return true, nil
}

func (s *renewalStore) ClaimRenewalRetry(_ context.Context, c database.RenewalRetryClaim) (bool, error) {
	ob := s.rows[c.OrgID]
	if ob == nil || ob.RenewalRetryAt == nil || ob.RenewalRetryAt.After(c.Now) || ob.RenewalRetryPaymentID != "" || ob.RenewalRetries != c.Retries ||
		ob.RenewalRetries >= c.MaxRetries || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil ||
		ob.CancelAtPeriodEnd {
		s.note("claim refused:" + c.OrgID)
		return false, nil
	}
	lease, claimedAt := c.LeaseUntil, c.Now
	ob.RenewalRetries++
	ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = &lease, "", &claimedAt
	s.note(fmt.Sprintf("claim:%s:%d", c.OrgID, ob.RenewalRetries))
	return true, nil
}

func (s *renewalStore) RecordRenewalRetryPayment(_ context.Context, orgID string, retries int, paymentID string) (bool, error) {
	if s.failRecord != nil {
		return false, s.failRecord
	}
	ob := s.rows[orgID]
	if ob == nil || ob.RenewalRetries != retries || ob.RenewalRetryPaymentID != "" {
		return false, nil
	}
	// renewal_retry_at keeps the claim's lease: the pass reads the try back after it if its webhook has not come.
	ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = paymentID, nil
	s.note("record:" + orgID + ":" + paymentID)
	return true, nil
}

func (s *renewalStore) WaitOnRenewalRetryPayment(_ context.Context, orgID string, retries int, paymentID string, until time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.RenewalRetries != retries || ob.RenewalRetryPaymentID == "" || ob.RenewalRetryPaymentID != paymentID {
		return false, nil
	}
	ob.RenewalRetryAt = &until
	s.note("wait:" + orgID + ":" + paymentID)
	return true, nil
}

func (s *renewalStore) ReleaseRenewalRetry(_ context.Context, orgID string, retries int, dueAt time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.RenewalRetries != retries || retries <= 0 || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryAt == nil {
		return false, nil
	}
	ob.RenewalRetries--
	ob.RenewalRetryAt, ob.RenewalRetryClaimedAt = &dueAt, nil
	s.note("release:" + orgID)
	return true, nil
}

func (s *renewalStore) ScheduleNextRenewalRetry(_ context.Context, n database.RenewalRetryNext) (bool, error) {
	ob := s.rows[n.OrgID]
	if ob == nil || ob.RenewalRetries != n.Retries || n.Retries <= 0 ||
		(ob.RenewalRetryPaymentID != "" && ob.RenewalRetryPaymentID != n.PaymentID) ||
		ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
		return false, nil
	}
	due := n.DueAt
	ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = &due, "", nil
	s.note(fmt.Sprintf("next:%s:%d", n.OrgID, n.Retries))
	return true, nil
}

func (s *renewalStore) EndRenewalRetries(_ context.Context, e database.RenewalRetryEnd) (bool, error) {
	ob := s.rows[e.OrgID]
	if ob == nil || ob.RenewalRetries != e.Retries ||
		(ob.RenewalRetryPaymentID != "" && ob.RenewalRetryPaymentID != e.PaymentID) ||
		(ob.RenewalRetryAt == nil && ob.RenewalRetryPaymentID == "") {
		return false, nil
	}
	ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = e.MaxRetries, nil, "", nil
	if e.Notify && ob.RenewalRetriesEndedAt == nil {
		at := time.Now()
		ob.RenewalRetriesEndedAt = &at
		s.note("end-told:" + e.OrgID)
	}
	s.note("end:" + e.OrgID)
	return true, nil
}

func (s *renewalStore) ClearRenewalRetries(_ context.Context, orgID string) error {
	if ob := s.rows[orgID]; ob != nil && (ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil) {
		ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = 0, nil, "", nil
	}
	s.note("clear:" + orgID)
	return nil
}

// ClaimRenewalTakeover and ReleaseRenewalTakeover are the compare-and-sets of database.ClaimRenewalTakeover and
// database.ReleaseRenewalTakeover.
func (s *renewalStore) ClaimRenewalTakeover(_ context.Context, c database.RenewalTakeoverClaim) (bool, error) {
	ob := s.rows[c.OrgID]
	if ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil ||
		!ob.PaymentFailedAt.Equal(c.FailedAt) || ob.BillingSubscriptionID != c.SubscriptionID || ob.CancelAtPeriodEnd ||
		ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
		return false, nil
	}
	at := c.At
	ob.RenewalTakeoverAt = &at
	s.note("takeover:" + c.OrgID)
	return true, nil
}

func (s *renewalStore) ReleaseRenewalTakeover(_ context.Context, orgID string, at time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.RenewalTakeoverAt == nil || !ob.RenewalTakeoverAt.Equal(at) ||
		ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
		return false, nil
	}
	ob.RenewalTakeoverAt = nil
	s.note("release-takeover:" + orgID)
	return true, nil
}

var (
	_ renewalRetryStore = (*renewalStore)(nil)
	_ renewalJoinStore  = (*renewalStore)(nil)
)

// ---------- the Mollie fake ----------

// renewalMollie is the pass's Mollie: the team's subscription, payments and mandates as Mollie states them, and each
// try asked for, logged. A mandate it does not hold answers 410 Gone, as Mollie answers for a mandate it revoked with the
// subscription.
type renewalMollie struct {
	log        *[]string
	sched      billing.MollieSchedule
	schedErr   error
	payments   []billing.MolliePaymentSummary
	listErr    error
	mandates   map[string]billing.MollieMandate
	mandateErr error
	// mandateReads records every mandate read back, so a test asserts no other mandate is ever looked at.
	mandateReads []string
	createErr    error
	charges      []renewalCharge
	// onCreate runs when a try is asked for, before it is answered: the test reads the store at that moment.
	onCreate func()
	// tryStatus is the status GetPayment answers for a try this fake created (pending by default: Mollie holds it), and
	// getPaymentErr an error in its place; held answers for a payment the test seeded, and any other payment 404.
	// paymentReads records every read.
	tryStatus     map[string]string
	held          map[string]*billing.MolliePaymentAccessor
	getPaymentErr error
	paymentReads  []string
	// cancelErr is Mollie's answer to the cancellation of the subscription; a cancellation that goes through ends sched,
	// so the next read of the subscription states it canceled.
	cancelErr error
}

type renewalCharge struct {
	customerID, mandateID, description, webhookURL string
	amountCents                                    int64
	metadata                                       map[string]string
}

func (m *renewalMollie) GetSubscription(_ context.Context, _, subscriptionID string) (billing.MollieSchedule, error) {
	if m.schedErr != nil {
		return billing.MollieSchedule{}, m.schedErr
	}
	s := m.sched
	s.SubscriptionID = subscriptionID
	return s, nil
}

func (m *renewalMollie) ListCustomerPayments(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
	return m.payments, m.listErr
}

func (m *renewalMollie) GetMandate(_ context.Context, _, mandateID string) (billing.MollieMandate, error) {
	m.mandateReads = append(m.mandateReads, mandateID)
	if m.mandateErr != nil {
		return billing.MollieMandate{}, m.mandateErr
	}
	md, ok := m.mandates[mandateID]
	if !ok {
		return billing.MollieMandate{}, fmt.Errorf("mollie get mandate: %w", &mollie.BaseError{Status: 410, Title: "Gone", Detail: "The mandate is no longer available"})
	}
	return md, nil
}

func (m *renewalMollie) CancelSubscription(_ context.Context, _, subscriptionID string) error {
	if m.cancelErr != nil {
		*m.log = append(*m.log, "cancel failed:"+subscriptionID)
		return m.cancelErr
	}
	m.sched.Status = "canceled"
	*m.log = append(*m.log, "cancel:"+subscriptionID)
	return nil
}

func (m *renewalMollie) CreateRecurringPayment(_ context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
	if m.onCreate != nil {
		m.onCreate()
	}
	m.charges = append(m.charges, renewalCharge{customerID, mandateID, description, webhookURL, amountCents, metadata})
	if m.createErr != nil {
		*m.log = append(*m.log, "create failed")
		return "", m.createErr
	}
	id := fmt.Sprintf("tr_try_%d", len(m.charges))
	*m.log = append(*m.log, "create:"+id)
	return id, nil
}

// GetPayment answers the read of a try back: one this fake created, as tryStatus says (pending by default), with the
// metadata it was created with and the mandate it was charged on.
func (m *renewalMollie) GetPayment(_ context.Context, paymentID string) (*billing.MolliePaymentAccessor, error) {
	m.paymentReads = append(m.paymentReads, paymentID)
	if m.getPaymentErr != nil {
		return nil, m.getPaymentErr
	}
	if p, ok := m.held[paymentID]; ok {
		return p, nil
	}
	for i, c := range m.charges {
		if fmt.Sprintf("tr_try_%d", i+1) != paymentID {
			continue
		}
		status := "pending"
		if st, ok := m.tryStatus[paymentID]; ok {
			status = st
		}
		meta := map[string]interface{}{}
		for k, v := range c.metadata {
			meta[k] = v
		}
		p := &billing.MolliePaymentAccessor{ID: paymentID, Status: status, Metadata: meta,
			Amount: &mollie.Amount{Currency: "EUR", Value: fmt.Sprintf("%d.%02d", c.amountCents/100, c.amountCents%100)}}
		p.CustomerID, p.MandateID = c.customerID, c.mandateID
		at := renewalNow.Add(time.Minute)
		switch status {
		case "paid":
			p.PaidAt = &at
		case "failed":
			p.FailedAt = &at
		case "expired":
			p.ExpiredAt = &at
		case "canceled":
			p.CanceledAt = &at
		}
		return p, nil
	}
	return nil, fmt.Errorf("mollie get payment: %w", &mollie.BaseError{Status: 404, Title: "Not Found", Detail: "No payment exists with token " + paymentID})
}

// ---------- the payment webhook's code ----------

// renewalWebhook stands in for the payment webhook's code the pass hands a try to whose webhook never came
// (api.MolliePaymentProcessor, which internal/api tests against Postgres). It records each payment handed to it and
// whether the team's billing lock was held then, claims each payment once (a second hand-over, as the webhook arriving
// later, changes nothing), and settles the row as the handlers do: a paid try restores the plan (the failure and its
// tries cleared, as ApplyDunningCure clears them), a failed one schedules the next or ends the tries
// (billing.NextRenewalRetryFailureStep, then the store's compare-and-sets).
type renewalWebhook struct {
	store *renewalStore
	// handed is each payment handed over, lockedAt the billing lock the store held at that moment ("" for none).
	handed, lockedAt []string
	claimed          map[string]bool
	// err is answered instead of processing; inert processes nothing and answers nil.
	err   error
	inert bool
}

func (h *renewalWebhook) ProcessMolliePayment(ctx context.Context, p *billing.MolliePaymentAccessor) (string, error) {
	h.handed = append(h.handed, p.ID)
	h.lockedAt = append(h.lockedAt, h.store.locked)
	if h.err != nil {
		return "", h.err
	}
	if h.inert || h.claimed[p.ID] {
		return "", nil
	}
	h.claimed[p.ID] = true
	md := billing.MetadataStrings(p.Metadata)
	ob := h.store.rows[md["org_id"]]
	if ob == nil {
		return "", fmt.Errorf("no billing row for %q", md["org_id"])
	}
	if p.Status == "paid" {
		ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusActive, nil
		ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt = 0, nil, "", nil
		h.store.note("webhook paid:" + p.ID)
		return "", nil
	}
	failedAt := renewalNow
	for _, at := range []*time.Time{p.FailedAt, p.ExpiredAt, p.CanceledAt} {
		if at != nil {
			failedAt = *at
		}
	}
	read := *ob
	switch step := billing.NextRenewalRetryFailureStep(&read, p.ID, md, failedAt); step.Action {
	case billing.RenewalRetryFailureNext:
		_, err := h.store.ScheduleNextRenewalRetry(ctx, database.RenewalRetryNext{OrgID: ob.OrganizationID, Retries: step.Retries, PaymentID: p.ID, DueAt: step.NextAt})
		return "", err
	case billing.RenewalRetryFailureGiveUp:
		_, err := h.store.EndRenewalRetries(ctx, database.RenewalRetryEnd{OrgID: ob.OrganizationID, Retries: step.Retries, PaymentID: p.ID,
			MaxRetries: billing.RenewalRetryLimit})
		return "", err
	}
	return "", nil
}

var _ PaymentWebhook = (*renewalWebhook)(nil)

// renewalWorld is one team's row, the store, Mollie, the payment webhook's code and the shared log: the 08-12 decline,
// Mollie's subscription ended (stating its EUR 15.00), the declined renewal's card mandate still valid (an unpinned
// subscription keeps it), and the customer's other valid card, which no try may ever charge (ruling R171).
type renewalWorld struct {
	log     []string
	store   *renewalStore
	mollie  *renewalMollie
	webhook *renewalWebhook
	ob      *database.OrganizationBilling
}

func newRenewalWorld(ob *database.OrganizationBilling) *renewalWorld {
	w := &renewalWorld{ob: ob}
	w.store = newRenewalStore(&w.log, ob)
	w.mollie = &renewalMollie{
		log:      &w.log,
		sched:    billing.MollieSchedule{Status: "canceled", AmountCents: 1500, Currency: "EUR"},
		payments: []billing.MolliePaymentSummary{declinedRenewal()},
		mandates: map[string]billing.MollieMandate{"mdt_pinned": validCard("mdt_pinned"), "mdt_other_card": validCard("mdt_other_card")},
	}
	w.webhook = &renewalWebhook{store: w.store, claimed: map[string]bool{}}
	return w
}

func (w *renewalWorld) pass(now time.Time) {
	RetryRenewalCharges(context.Background(), w.store, w.mollie, w.webhook, &config.Config{PulseAppURL: "https://pulse.test"}, now,
		func() time.Time { return now })
}

func renewalRetryCount(t *testing.T, outcome string) float64 {
	t.Helper()
	return plainCounterVal(t, metrics.BillingRenewalRetries.WithLabelValues(outcome))
}

// ---------- the pass ----------

func TestScreenRenewalRetry(t *testing.T) {
	later := renewalNow.Add(time.Hour)
	cases := []struct {
		name string
		ob   *database.OrganizationBilling
		want renewalRetryAction
	}{
		{"due, past due, a Mollie customer and subscription, tries left", dueRenewalTry(nil), renewalRetryTry},
		{"no billing row", nil, renewalRetryWait},
		{"no try scheduled", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetryAt = nil }), renewalRetryWait},
		{"not due yet", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetryAt = &later }), renewalRetryWait},
		{"active again: the failure is over", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusActive }), renewalRetryClear},
		{"moved to the free plan", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusCanceled }), renewalRetryClear},
		{"no failure recorded", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.PaymentFailedAt = nil }), renewalRetryClear},
		{"cancelling at the period's end", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }), renewalRetryEnd},
		{"no subscription", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.BillingSubscriptionID = "" }), renewalRetryEnd},
		{"a customer from before Mollie", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.BillingCustomerID = "cb_legacy_customer" }), renewalRetryEnd},
		{"no tries left", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = billing.RenewalRetryLimit }), renewalRetryEnd},
		{"four tries used, one left", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = 4 }), renewalRetryTry},
		{"the fifth try, drifted a few hours past the fifth day", dueRenewalTry(func(ob *database.OrganizationBilling) {
			failed := renewalNow.Add(-5*24*time.Hour - 5*time.Hour)
			ob.PaymentFailedAt, ob.RenewalRetries = &failed, 4
		}), renewalRetryTry},
		{"seven days after the failure: the days for the tries are over", dueRenewalTry(func(ob *database.OrganizationBilling) {
			failed := renewalNow.Add(-7 * 24 * time.Hour)
			ob.PaymentFailedAt, ob.RenewalRetries = &failed, 2
		}), renewalRetryEnd},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := screenRenewalRetry(tc.ob, renewalNow); got.action != tc.want {
				t.Errorf("action = %v (%s), want %v", got.action, got.reason, tc.want)
			}
		})
	}
}

// TestRetryRenewalChargesClaimsBeforeCharging: a due try is claimed in the store before Mollie is asked to charge,
// all under the team's billing lock, and its payment is recorded after, which closes the claim. The try is the open
// amount (what the ended subscription charged), on the card the renewal was declined on (still valid: the customer's
// other card is never read or charged), named as the renewal, with metadata naming the team, the kind, the try's number
// and the renewal it pays.
//
// MUTATION CHECK: move the claim after the charge, and the claim is not yet written when the charge is asked for.
func TestRetryRenewalChargesClaimsBeforeCharging(t *testing.T) {
	w := newRenewalWorld(dueRenewalTry(nil))
	var atCharge database.OrganizationBilling
	var lockedAtCharge string
	w.mollie.onCreate = func() { atCharge, lockedAtCharge = *w.ob, w.store.locked }
	charged := renewalRetryCount(t, metrics.RenewalRetryCharged)

	w.pass(renewalNow)

	if len(w.mollie.charges) != 1 {
		t.Fatalf("charges = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
	}
	if atCharge.RenewalRetries != 1 || atCharge.RenewalRetryAt == nil || !atCharge.RenewalRetryAt.Equal(renewalNow.Add(renewalRetryClaimLease)) ||
		atCharge.RenewalRetryClaimedAt == nil || !atCharge.RenewalRetryClaimedAt.Equal(renewalNow) {
		t.Errorf("when the try was asked for the row read retries %d, retry_at %v, claimed %v: want the claim written first (1, the lease's end, now)",
			atCharge.RenewalRetries, atCharge.RenewalRetryAt, atCharge.RenewalRetryClaimedAt)
	}
	if lockedAtCharge != "org-1" {
		t.Errorf("the try was asked for outside the team's billing lock (held: %q)", lockedAtCharge)
	}
	if want := "lock:org-1 claim:org-1:1 create:tr_try_1 record:org-1:tr_try_1 unlock:org-1"; strings.Join(w.log, " ") != want {
		t.Errorf("log = %q, want %q", strings.Join(w.log, " "), want)
	}
	if w.ob.RenewalRetries != 1 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(renewalNow.Add(renewalRetryClaimLease)) ||
		w.ob.RenewalRetryPaymentID != "tr_try_1" || w.ob.RenewalRetryClaimedAt != nil {
		t.Errorf("after the try: retries %d, retry_at %v, payment %q, claimed %v; want 1, read back at the lease's end if its webhook has not come, tr_try_1, the claim closed",
			w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryPaymentID, w.ob.RenewalRetryClaimedAt)
	}
	c := w.mollie.charges[0]
	if c.customerID != "cst_1" || c.mandateID != "mdt_pinned" || c.amountCents != 1500 || c.webhookURL != "https://pulse.test/api/webhooks/mollie" {
		t.Errorf("charged customer %q on %q, %d cents, webhook %q; want cst_1 on mdt_pinned, the open 1500", c.customerID, c.mandateID, c.amountCents, c.webhookURL)
	}
	if strings.Join(w.mollie.mandateReads, " ") != "mdt_pinned" {
		t.Errorf("mandates read = %v, want only the declined renewal's (mdt_pinned)", w.mollie.mandateReads)
	}
	if c.description != "Pulse Analytics business month" {
		t.Errorf("description = %q, want the renewal's", c.description)
	}
	want := map[string]string{"org_id": "org-1", "type": billing.PaymentTypeRenewalRetry, "try": "1", "renewal_payment_id": "tr_renewal",
		"renewal_due_on": "2026-12-08", "team_mandate_id": "mdt_pinned"}
	for k, v := range want {
		if c.metadata[k] != v {
			t.Errorf("metadata[%q] = %q, want %q", k, c.metadata[k], v)
		}
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryCharged) - charged; d != 1 {
		t.Errorf("charged counted %v, want 1", d)
	}
}

// TestRetryRenewalChargesNeverWhileMollieSubscriptionIsLive: before each try the pass reads Mollie's subscription, and
// a live one (Mollie retries the renewal itself, as it does a SEPA failure) is never charged by Pulse too: nothing is
// claimed or charged, and the tries end. A subscription Mollie will not show is never charged either.
//
// MUTATION CHECK: drop the Ended() check in chargeRenewalRetry, and every case here is charged.
func TestRetryRenewalChargesNeverWhileMollieSubscriptionIsLive(t *testing.T) {
	for _, status := range []string{"active", "pending", "suspended"} {
		t.Run(status, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			w.mollie.sched.Status = status
			stopped := renewalRetryCount(t, metrics.RenewalRetryStopped)
			w.pass(renewalNow)
			if len(w.mollie.charges) != 0 {
				t.Fatalf("charged %d times while Mollie's subscription is %s: two parties charging one period (log %v)", len(w.mollie.charges), status, w.log)
			}
			for _, e := range w.log {
				if strings.HasPrefix(e, "claim") {
					t.Errorf("a try was claimed while Mollie's subscription is %s: %q", status, e)
				}
			}
			if w.ob.RenewalRetries != billing.RenewalRetryLimit || w.ob.RenewalRetryAt != nil {
				t.Errorf("tries %d, retry_at %v; want them ended", w.ob.RenewalRetries, w.ob.RenewalRetryAt)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryStopped) - stopped; d != 1 {
				t.Errorf("stopped counted %v, want 1", d)
			}
		})
	}
	t.Run("Mollie will not show the subscription", func(t *testing.T) {
		w := newRenewalWorld(dueRenewalTry(nil))
		w.mollie.schedErr = &mollie.BaseError{Status: 404, Title: "Not Found", Detail: "No subscription exists with token sub_1."}
		w.pass(renewalNow)
		if len(w.mollie.charges) != 0 || w.ob.RenewalRetryAt != nil {
			t.Errorf("charges %d, retry_at %v; want none and the tries ended", len(w.mollie.charges), w.ob.RenewalRetryAt)
		}
	})
	t.Run("Mollie cannot be reached", func(t *testing.T) {
		w := newRenewalWorld(dueRenewalTry(nil))
		w.mollie.schedErr = errors.New("mollie get subscription: dial tcp: i/o timeout")
		w.pass(renewalNow)
		if len(w.mollie.charges) != 0 || w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil {
			t.Errorf("charges %d, tries %d, retry_at %v; want none charged and the try still due", len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt)
		}
	})
}

// TestRetryRenewalChargesOnlyTheDeclinedMandate: a try charges the mandate the declined renewal was charged on, and
// only while Mollie states it valid (ruling R171). When it can never be charged again (Mollie answers 410, revoked with
// the subscription, or 404, or states it invalid, or the renewal named none), nothing is charged, not even the
// customer's other valid card, and the tries end at once (no_mandate), claiming nothing: no next try is left to show
// that would never be made. When it is pending (it may still turn valid), the try counts as used (no_mandate) and the
// next is due a day later, and on the last try the tries end (given up). When Mollie does not say (a 503, a 401), no
// try is made and none is used.
//
// MUTATION CHECK: charge the customer's other valid mandate when the renewal's own cannot be (the removed fallback), and
// every no-mandate case charges mdt_other_card; schedule the next try for a mandate gone for good (the 08-12 defect), and
// the gone cases show a next try a day later; read a 503 or 401 on the mandate as "gone", and the last cases use a try.
func TestRetryRenewalChargesOnlyTheDeclinedMandate(t *testing.T) {
	t.Run("its own mandate, valid", func(t *testing.T) {
		w := newRenewalWorld(dueRenewalTry(nil))
		w.pass(renewalNow)
		if len(w.mollie.charges) != 1 || w.mollie.charges[0].mandateID != "mdt_pinned" {
			t.Fatalf("charges %+v, want one on mdt_pinned", w.mollie.charges)
		}
	})

	other := validCard("mdt_other_card")
	for _, tc := range []struct {
		name       string
		mandates   map[string]billing.MollieMandate
		mandateErr error
		renewalOn  string // the mandate the failed renewal names
		gone       bool   // the mandate can never be charged again: the tries end
	}{
		{"its own revoked with the subscription (410)", map[string]billing.MollieMandate{"mdt_other_card": other}, nil, "mdt_pinned", true},
		{"its own never held (404)", nil, mollieAnswer(404), "mdt_pinned", true},
		{"its own invalid", map[string]billing.MollieMandate{"mdt_pinned": {ID: "mdt_pinned", Method: "creditcard", Status: "invalid"},
			"mdt_other_card": other}, nil, "mdt_pinned", true},
		{"its own pending", map[string]billing.MollieMandate{"mdt_pinned": {ID: "mdt_pinned", Method: "creditcard", Status: "pending"},
			"mdt_other_card": other}, nil, "mdt_pinned", false},
		{"the renewal named no mandate", map[string]billing.MollieMandate{"mdt_other_card": other}, nil, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			w.mollie.mandates, w.mollie.mandateErr = tc.mandates, tc.mandateErr
			renewal := declinedRenewal()
			renewal.MandateID = tc.renewalOn
			w.mollie.payments = []billing.MolliePaymentSummary{renewal}
			noMandate, scheduled := renewalRetryCount(t, metrics.RenewalRetryNoMandate), renewalRetryCount(t, metrics.RenewalRetryScheduled)
			w.pass(renewalNow)
			if len(w.mollie.charges) != 0 {
				t.Fatalf("charged %+v; want nothing: only the declined renewal's own mandate may be charged", w.mollie.charges)
			}
			// The team's stored mandate is read too when it is not the declined one (ruled 11-12-2026: a method saved after
			// the failure is charged); here it was set up before the failure, so it is never charged.
			for _, id := range w.mollie.mandateReads {
				if id != tc.renewalOn && id != w.ob.BillingMandateID {
					t.Errorf("read mandate %q, want only the declined renewal's (%q) or the team's stored one", id, tc.renewalOn)
				}
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryNoMandate) - noMandate; d != 1 {
				t.Errorf("no_mandate counted %v, want 1", d)
			}
			if tc.gone {
				if w.ob.RenewalRetries != billing.RenewalRetryLimit || w.ob.RenewalRetryAt != nil || w.ob.RenewalRetryClaimedAt != nil ||
					w.ob.SubscriptionStatus != billingstate.StatusPastDue {
					t.Errorf("tries %d, next %v, claimed %v, status %s; want the tries over, none due, no claim, still past due",
						w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryClaimedAt, w.ob.SubscriptionStatus)
				}
				if next, shown := billing.NextRenewalTry(w.ob); shown {
					t.Errorf("the Billing page would show a next try at %s that will never be made", next)
				}
				if strings.Contains(strings.Join(w.log, " "), "claim:") {
					t.Errorf("writes %v; want no try claimed for a mandate gone for good", w.log)
				}
				if d := renewalRetryCount(t, metrics.RenewalRetryScheduled) - scheduled; d != 0 {
					t.Errorf("scheduled counted %v, want 0", d)
				}
				return
			}
			if w.ob.RenewalRetries != 1 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(renewalNow.Add(24*time.Hour)) || w.ob.RenewalRetryClaimedAt != nil {
				t.Errorf("tries %d, next %v, claimed %v; want the try used, the next a day later, no claim open",
					w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryClaimedAt)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryScheduled) - scheduled; d != 1 {
				t.Errorf("scheduled counted %v, want 1", d)
			}
		})
	}

	t.Run("its own pending, on the last try: the tries end", func(t *testing.T) {
		w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = 4 }))
		w.mollie.mandates = map[string]billing.MollieMandate{"mdt_pinned": {ID: "mdt_pinned", Method: "creditcard", Status: "pending"},
			"mdt_other_card": other}
		givenUp := renewalRetryCount(t, metrics.RenewalRetryGivenUp)
		w.pass(renewalNow)
		if len(w.mollie.charges) != 0 || w.ob.RenewalRetries != billing.RenewalRetryLimit || w.ob.RenewalRetryAt != nil || w.ob.SubscriptionStatus != billingstate.StatusPastDue {
			t.Errorf("charges %d, tries %d, retry_at %v, status %s; want none, the tries over, still past due",
				len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.SubscriptionStatus)
		}
		if d := renewalRetryCount(t, metrics.RenewalRetryGivenUp) - givenUp; d != 1 {
			t.Errorf("given_up counted %v, want 1", d)
		}
	})

	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"Mollie cannot be reached for the mandate", errors.New("mollie get mandate: dial tcp: i/o timeout"), metrics.RenewalRetryDeferred},
		{"Mollie answers 503 for the mandate", mollieAnswer(503), metrics.RenewalRetryDeferred},
		{"Mollie answers 401 for the mandate", mollieAnswer(401), metrics.RenewalRetryError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			due := *w.ob.RenewalRetryAt
			w.mollie.mandateErr = tc.err
			counted := renewalRetryCount(t, tc.outcome)
			w.pass(renewalNow)
			if len(w.mollie.charges) != 0 || w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(due) || w.ob.RenewalRetryClaimedAt != nil {
				t.Errorf("charges %d, tries %d, retry_at %v, claimed %v; want nothing charged or used, the try due as it was",
					len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryClaimedAt)
			}
			if d := renewalRetryCount(t, tc.outcome) - counted; d != 1 {
				t.Errorf("%s counted %v, want 1", tc.outcome, d)
			}
		})
	}
}

// TestRetryRenewalChargesNeverWhileMollieHoldsAPayment: before it claims, the pass asks Mollie for the team's payments
// a try must not overlap. A try or a card-change payment still open, or paid and not booked yet, means the open amount
// may be paid or on its way; an upgrade charge open, or paid and not booked, pays a period of the new plan of its own.
// Either way nothing is claimed or charged, and the try stays due. A failed one, a booked one, another team's, or
// Mollie unreadable (held back too) behave as stated.
//
// MUTATION CHECK: skip billing.OpenAmountPaymentsHeld, and the held cases are charged; leave proration_upgrade out of
// billing.OpenAmountPaymentsAt, and the two upgrade cases held back are charged.
func TestRetryRenewalChargesNeverWhileMollieHoldsAPayment(t *testing.T) {
	pay := func(id, status, org, kind string) billing.MolliePaymentSummary {
		return billing.MolliePaymentSummary{ID: id, Status: status, Metadata: map[string]string{"org_id": org, "type": kind}}
	}
	cases := []struct {
		name    string
		extra   []billing.MolliePaymentSummary
		booked  []string
		listErr error
		charged bool
	}{
		{"an earlier try still pending", []billing.MolliePaymentSummary{pay("tr_try_old", "pending", "org-1", billing.PaymentTypeRenewalRetry)}, nil, nil, false},
		{"a card-change checkout for the open amount, open", []billing.MolliePaymentSummary{pay("tr_cure", "open", "org-1", billing.PaymentTypeDunningCure)}, nil, nil, false},
		{"a try paid and not booked yet", []billing.MolliePaymentSummary{pay("tr_try_paid", "paid", "org-1", billing.PaymentTypeRenewalRetry)}, nil, nil, false},
		{"the open amount paid at a card change, not booked yet", []billing.MolliePaymentSummary{pay("tr_cure", "paid", "org-1", billing.PaymentTypeDunningCure)}, nil, nil, false},
		{"Mollie cannot be read", nil, nil, errors.New("mollie list customer payments: 503"), false},
		{"a failed earlier try", []billing.MolliePaymentSummary{pay("tr_try_old", "failed", "org-1", billing.PaymentTypeRenewalRetry)}, nil, nil, true},
		{"a cancelled card-change checkout", []billing.MolliePaymentSummary{pay("tr_cure", "canceled", "org-1", billing.PaymentTypeDunningCure)}, nil, nil, true},
		{"an older paid try, booked", []billing.MolliePaymentSummary{pay("tr_try_paid", "paid", "org-1", billing.PaymentTypeRenewalRetry)}, []string{"tr_try_paid"}, nil, true},
		{"another team's pending try", []billing.MolliePaymentSummary{pay("tr_other", "pending", "org-2", billing.PaymentTypeRenewalRetry)}, nil, nil, true},
		{"an upgrade charge open", []billing.MolliePaymentSummary{pay("tr_up", "open", "org-1", billing.PaymentTypeProrationUpgrade)}, nil, nil, false},
		{"an upgrade charge paid and not booked yet", []billing.MolliePaymentSummary{pay("tr_up", "paid", "org-1", billing.PaymentTypeProrationUpgrade)}, nil, nil, false},
		{"an upgrade charge paid and booked", []billing.MolliePaymentSummary{pay("tr_up", "paid", "org-1", billing.PaymentTypeProrationUpgrade)}, []string{"tr_up"}, nil, true},
		{"an upgrade charge that failed", []billing.MolliePaymentSummary{pay("tr_up", "failed", "org-1", billing.PaymentTypeProrationUpgrade)}, nil, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			w.mollie.payments = append(w.mollie.payments, tc.extra...)
			w.mollie.listErr = tc.listErr
			for _, id := range tc.booked {
				w.store.invoices[id] = 1500
			}
			deferred := renewalRetryCount(t, metrics.RenewalRetryDeferred)
			w.pass(renewalNow)
			if got := len(w.mollie.charges) == 1; got != tc.charged {
				t.Fatalf("charged = %v, want %v (log %v)", got, tc.charged, w.log)
			}
			if !tc.charged {
				if w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil || w.ob.RenewalRetryAt.After(renewalNow) {
					t.Errorf("held back: tries %d, retry_at %v; want nothing claimed and the try still due", w.ob.RenewalRetries, w.ob.RenewalRetryAt)
				}
				for _, e := range w.log {
					if strings.HasPrefix(e, "claim") {
						t.Errorf("held back, yet the store saw %q", e)
					}
				}
				if d := renewalRetryCount(t, metrics.RenewalRetryDeferred) - deferred; d != 1 {
					t.Errorf("deferred counted %v, want 1", d)
				}
			}
		})
	}
}

// TestRetryRenewalChargesAnUnclearCreateKeepsTheClaim: Mollie gave no clear answer to the try (a timeout, a 5xx), so it
// may have created it. The claim is kept, open and counted, its lease running: a pass inside the lease charges nothing;
// the try's failure webhook, if Mollie did create it, is the try the row is at and schedules the next a day after it;
// after the lease the pass looks for the try at Mollie first and waits while it is open, and once nothing is held it
// makes the next try, never the same one again. No try gets two payments, and no failure gets a sixth try.
//
// MUTATION CHECK: give the claim back on an unclear answer (as the first version did), and the tries read 2 after it,
// the webhook's failure of try 3 is ignored, and try 3 is made a second time.
func TestRetryRenewalChargesAnUnclearCreateKeepsTheClaim(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"a timeout", errors.New("mollie create recurring payment: http_error: dial tcp: i/o timeout")},
		{"a 502", mollieAnswer(502)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = 2 }))
			w.mollie.createErr = tc.err
			deferred := renewalRetryCount(t, metrics.RenewalRetryDeferred)
			w.pass(renewalNow)
			lease := renewalNow.Add(renewalRetryClaimLease)
			if len(w.mollie.charges) != 1 || w.ob.RenewalRetries != 3 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(lease) ||
				w.ob.RenewalRetryPaymentID != "" || w.ob.RenewalRetryClaimedAt == nil || !w.ob.RenewalRetryClaimedAt.Equal(renewalNow) {
				t.Fatalf("after the unclear answer: asked %d, tries %d, retry_at %v, payment %q, claimed %v; want try 3 kept and counted, its lease to %s",
					len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryPaymentID, w.ob.RenewalRetryClaimedAt, lease)
			}
			if !billing.RenewalTryInFlight(w.ob) {
				t.Error("the kept claim does not read as a try in flight: the card-change checkout could ask for the open amount too")
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryDeferred) - deferred; d != 1 {
				t.Errorf("deferred counted %v, want 1", d)
			}
			// The webhook of the try Mollie did create: its failure is the try the row is at.
			if step := billing.NextRenewalRetryFailureStep(w.ob, "tr_try_unclear", w.mollie.charges[0].metadata, renewalNow.Add(time.Minute)); step.Action != billing.RenewalRetryFailureNext || step.Retries != 3 {
				t.Errorf("the created try's failure: action %v at %d tries (%s); want the next scheduled after try 3", step.Action, step.Retries, step.Reason)
			}

			w.mollie.createErr = nil
			w.pass(renewalNow.Add(30 * time.Minute)) // inside the lease
			if len(w.mollie.charges) != 1 {
				t.Fatalf("a pass inside the lease asked again: %d", len(w.mollie.charges))
			}
			// After the lease, the try open at Mollie (it was created): found by its metadata and waited on.
			created := billing.MolliePaymentSummary{ID: "tr_try_unclear", Status: "pending", Metadata: w.mollie.charges[0].metadata}
			w.mollie.payments = []billing.MolliePaymentSummary{declinedRenewal(), created}
			w.pass(renewalNow.Add(2 * time.Hour))
			if len(w.mollie.charges) != 1 || w.ob.RenewalRetries != 3 {
				t.Fatalf("with the try open at Mollie: asked %d, tries %d; want it waited on", len(w.mollie.charges), w.ob.RenewalRetries)
			}
			// Nothing held at Mollie (it did not create the try after all): the next try, as try 4.
			w.mollie.payments = []billing.MolliePaymentSummary{declinedRenewal()}
			w.pass(renewalNow.Add(3 * time.Hour))
			if len(w.mollie.charges) != 2 || w.mollie.charges[1].metadata["try"] != "4" || w.ob.RenewalRetries != 4 || w.ob.RenewalRetryPaymentID != "tr_try_2" {
				t.Errorf("once nothing is held: asked %d, try %q, tries %d, payment %q; want try 4 made and recorded",
					len(w.mollie.charges), w.mollie.charges[len(w.mollie.charges)-1].metadata["try"], w.ob.RenewalRetries, w.ob.RenewalRetryPaymentID)
			}
		})
	}
}

// TestRetryRenewalChargesRefusalCountsAFailedTry: Mollie refused the try for good (404, 410 or 422): it created nothing
// and its answer will not change, so the try counts as failed, the next is due a day later, and a refused last try ends
// the tries.
func TestRetryRenewalChargesRefusalCountsAFailedTry(t *testing.T) {
	for _, status := range []int{404, 410, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			w.mollie.createErr = mollieAnswer(status)
			w.pass(renewalNow)
			if w.ob.RenewalRetries != 1 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(renewalNow.Add(24*time.Hour)) || w.ob.RenewalRetryClaimedAt != nil {
				t.Errorf("after a refusal: tries %d, retry_at %v, claimed %v; want 1, a day later, no claim open",
					w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryClaimedAt)
			}
		})
	}

	w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = 4 }))
	w.mollie.createErr = mollieAnswer(422)
	givenUp := renewalRetryCount(t, metrics.RenewalRetryGivenUp)
	w.pass(renewalNow)
	if w.ob.RenewalRetries != billing.RenewalRetryLimit || w.ob.RenewalRetryAt != nil || w.ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("a refused last try: tries %d, retry_at %v, status %s; want the tries over, still past due", w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.SubscriptionStatus)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryGivenUp) - givenUp; d != 1 {
		t.Errorf("given_up counted %v, want 1", d)
	}
}

// TestRetryRenewalChargesAKeyMollieRefusesUsesNoTry: a 401 or 403 says Mollie did not take the API key, nothing about
// the team, and a rotated key answers it for every team at once. Answered to the subscription read, it ends no tries;
// answered to the create, it created nothing, so the claim is given back, the try not counted and due as it was, and
// made at the next pass once the key is taken. Each is counted as an error, for a person to look at. A 429 is given back
// the same way and counted deferred: it passes by itself.
//
// MUTATION CHECK: read a 401 or 403 as a final answer (IsMollieRefusal, as the first version did), and the subscription
// cases end every try while the create cases count a failed try.
func TestRetryRenewalChargesAKeyMollieRefusesUsesNoTry(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprintf("the subscription read answers %d", status), func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = 2 }))
			due := *w.ob.RenewalRetryAt
			w.mollie.schedErr = mollieAnswer(status)
			errs, stopped := renewalRetryCount(t, metrics.RenewalRetryError), renewalRetryCount(t, metrics.RenewalRetryStopped)
			w.pass(renewalNow)
			if len(w.mollie.charges) != 0 || w.ob.RenewalRetries != 2 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(due) {
				t.Errorf("charges %d, tries %d, retry_at %v; want nothing charged and the tries as they were (2, due %s)",
					len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt, due)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryError) - errs; d != 1 {
				t.Errorf("error counted %v, want 1", d)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryStopped) - stopped; d != 0 {
				t.Errorf("stopped counted %v, want none", d)
			}
		})
	}
	for _, tc := range []struct {
		status  int
		outcome string
	}{{401, metrics.RenewalRetryError}, {403, metrics.RenewalRetryError}, {429, metrics.RenewalRetryDeferred}} {
		t.Run(fmt.Sprintf("the create answers %d", tc.status), func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = 2 }))
			due := *w.ob.RenewalRetryAt
			w.mollie.createErr = mollieAnswer(tc.status)
			counted := renewalRetryCount(t, tc.outcome)
			w.pass(renewalNow)
			if len(w.mollie.charges) != 1 || w.ob.RenewalRetries != 2 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(due) ||
				w.ob.RenewalRetryClaimedAt != nil || w.ob.RenewalRetryPaymentID != "" {
				t.Fatalf("asked %d, tries %d, retry_at %v, claimed %v, payment %q; want the claim given back: 2 tries, due %s, no claim",
					len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryClaimedAt, w.ob.RenewalRetryPaymentID, due)
			}
			if d := renewalRetryCount(t, tc.outcome) - counted; d != 1 {
				t.Errorf("%s counted %v, want 1", tc.outcome, d)
			}
			w.mollie.createErr = nil
			w.pass(renewalNow.Add(time.Hour))
			if len(w.mollie.charges) != 2 || w.mollie.charges[1].metadata["try"] != "3" || w.ob.RenewalRetries != 3 {
				t.Errorf("once Mollie takes it: asked %d, try %q, tries %d; want try 3", len(w.mollie.charges),
					w.mollie.charges[len(w.mollie.charges)-1].metadata["try"], w.ob.RenewalRetries)
			}
		})
	}
}

// TestRetryRenewalChargesAPendingUpgradeHoldsOnlyItsChargeInFlight: a pending upgrade holds a try only while its charge
// is at Mollie: open, pending or authorized (a direct debit takes days), or paid and not booked yet, which pays a period
// of the new plan of its own. Once that charge failed or expired, or when Mollie lists none, the try is made, named for
// the current plan as the renewal is, and the upgrade is left pending: its retries wait while the team is past due
// (screenUpgradeRetry), so a try held on the upgrade as well would hold both until day 14. A downgrade scheduled for the
// renewal holds nothing either: the try is made and named for it, as the renewal would be.
//
// MUTATION CHECK: hold the try while any upgrade is pending (the wait this replaced), and the failed, expired and
// unlisted cases are not charged; leave proration_upgrade out of billing.OpenAmountPaymentsAt, and the cases in flight are charged.
func TestRetryRenewalChargesAPendingUpgradeHoldsOnlyItsChargeInFlight(t *testing.T) {
	upgradeCharge := func(status string) []billing.MolliePaymentSummary {
		return []billing.MolliePaymentSummary{{ID: "tr_up", Status: status, CreatedAt: renewalDeclinedAt.Add(-time.Hour),
			Metadata: map[string]string{"org_id": "org-1", "type": billing.PaymentTypeProrationUpgrade}}}
	}
	for _, tc := range []struct {
		name    string
		charge  []billing.MolliePaymentSummary
		charged bool
	}{
		{"its charge failed", upgradeCharge("failed"), true},
		{"its charge expired", upgradeCharge("expired"), true},
		{"Mollie lists no charge of it", nil, true},
		{"its charge open", upgradeCharge("open"), false},
		{"its charge pending", upgradeCharge("pending"), false},
		{"its charge authorized", upgradeCharge("authorized"), false},
		{"its charge paid, not booked yet", upgradeCharge("paid"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Business 100,000 monthly (1,900) to Business 250,000 yearly (29,000): an upgrade waiting on its charge, whose
			// first charge failed; its retry is due, and waits while the team is past due.
			upgradeRetryAt := renewalNow.Add(-2 * time.Hour)
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) {
				ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval = "business", 250000, "year"
				ob.UpgradeRetries, ob.UpgradeRetryAt = 1, &upgradeRetryAt
			}))
			w.mollie.payments = append(w.mollie.payments, tc.charge...)
			due := *w.ob.RenewalRetryAt
			deferred := renewalRetryCount(t, metrics.RenewalRetryDeferred)
			w.pass(renewalNow)
			if !tc.charged {
				if len(w.mollie.charges) != 0 || w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(due) {
					t.Fatalf("charges %d, tries %d, retry_at %v; want nothing charged or used while the upgrade's charge is in flight",
						len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryAt)
				}
				for _, e := range w.log {
					if strings.HasPrefix(e, "claim") {
						t.Errorf("a try was claimed while the upgrade's charge is in flight: %q", e)
					}
				}
				if d := renewalRetryCount(t, metrics.RenewalRetryDeferred) - deferred; d != 1 {
					t.Errorf("deferred counted %v, want 1", d)
				}
				return
			}
			if len(w.mollie.charges) != 1 {
				t.Fatalf("charges %d, want the try made: a pending upgrade with no charge in flight holds nothing (log %v)", len(w.mollie.charges), w.log)
			}
			if c := w.mollie.charges[0]; c.amountCents != 1500 || c.description != "Pulse Analytics business month" || c.mandateID != "mdt_pinned" {
				t.Errorf("try %d cents %q on %q; want the open 1500 named for the current plan, on the declined renewal's mandate",
					c.amountCents, c.description, c.mandateID)
			}
			if w.ob.PendingPlanID != "business" || w.ob.PendingLimit != 250000 || w.ob.UpgradeRetries != 1 || w.ob.UpgradeRetryAt == nil {
				t.Errorf("pending %s/%d, upgrade retries %d at %v; want the upgrade left pending with its retry as it was",
					w.ob.PendingPlanID, w.ob.PendingLimit, w.ob.UpgradeRetries, w.ob.UpgradeRetryAt)
			}
		})
	}

	// Business 100,000 yearly (19,000) to Business 50,000 monthly (1,500): a downgrade, applied with the renewal.
	w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) {
		ob.BillingInterval = "year"
		ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval = "business", 50000, "month"
	}))
	w.pass(renewalNow)
	if len(w.mollie.charges) != 1 || w.mollie.charges[0].description != "Pulse Analytics business month" {
		t.Errorf("charges %+v, want one try named for the downgrade's plan", w.mollie.charges)
	}
}

// TestRetryRenewalChargesChargesNoOneItMustNot: who the pass never charges, and what it leaves behind.
//
// MUTATION CHECK: drop the status, cancelling or subscription condition from screenRenewalRetry, and a case here is
// charged.
func TestRetryRenewalChargesChargesNoOneItMustNot(t *testing.T) {
	later := renewalNow.Add(time.Hour)
	cases := []struct {
		name string
		ob   *database.OrganizationBilling
		// what the row holds afterwards
		retryKept bool
		retries   int
	}{
		{"active again", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusActive }), false, 0},
		{"no failure recorded", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.PaymentFailedAt = nil }), false, 0},
		{"cancelling", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }), false, billing.RenewalRetryLimit},
		{"no subscription", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.BillingSubscriptionID = "" }), false, billing.RenewalRetryLimit},
		{"not due", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetryAt = &later }), true, 0},
		{"no tries left", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.RenewalRetries = billing.RenewalRetryLimit }), false, billing.RenewalRetryLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(tc.ob)
			// The store lists only past-due teams; the screen still guards a row read after the list.
			for _, ob := range w.store.rows {
				ob := ob
				if lost, err := retryRenewalCharge(context.Background(), w.store, w.mollie, &config.Config{PulseAppURL: "https://pulse.test"}, ob.OrganizationID, renewalNow); err != nil || lost != nil {
					t.Fatalf("try: %v (a payment to settle: %v)", err, lost)
				}
			}
			if len(w.mollie.charges) != 0 {
				t.Fatalf("charged %d times, want never (log %v)", len(w.mollie.charges), w.log)
			}
			if got := w.ob.RenewalRetryAt != nil; got != tc.retryKept {
				t.Errorf("try kept = %v, want %v", got, tc.retryKept)
			}
			if w.ob.RenewalRetries != tc.retries {
				t.Errorf("tries = %d, want %d", w.ob.RenewalRetries, tc.retries)
			}
		})
	}
}

// TestRetryRenewalChargesNamesTheTeamsMandateAtTheClaim: a try charges the declined renewal's mandate, and its metadata
// names the payment method the team had stored when the try was claimed, which here is another one: the payment webhook
// compares it with the row when the try is paid, so a card the team sets while the try is at Mollie is never taken back
// by it. A team with none stored names "" (none), which is a name too.
//
// MUTATION CHECK: name the declined renewal's mandate in its place, and the stored-mandate case reads mdt_pinned.
func TestRetryRenewalChargesNamesTheTeamsMandateAtTheClaim(t *testing.T) {
	for _, tc := range []struct{ name, stored string }{{"another mandate stored", "mdt_stored"}, {"none stored", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.BillingMandateID = tc.stored }))
			w.pass(renewalNow)
			if len(w.mollie.charges) != 1 {
				t.Fatalf("charges = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
			}
			c := w.mollie.charges[0]
			if c.mandateID != "mdt_pinned" {
				t.Errorf("charged %q, want the declined renewal's mdt_pinned", c.mandateID)
			}
			if got, ok := billing.RenewalRetryTeamMandate(c.metadata); !ok || got != tc.stored {
				t.Errorf("metadata names the team's mandate %q (%v), want %q: the one stored when the try was claimed", got, ok, tc.stored)
			}
		})
	}
}

// TestRetryRenewalChargesChargesOnce: a try that was made is not due again, however many passes follow; and a second
// runner that read the row before the first claimed it (a second replica, a redelivered tick) is refused by the claim.
func TestRetryRenewalChargesChargesOnce(t *testing.T) {
	w := newRenewalWorld(dueRenewalTry(nil))
	w.pass(renewalNow)
	w.pass(renewalNow.Add(30 * time.Minute))
	w.pass(renewalNow.Add(3 * time.Hour))
	if len(w.mollie.charges) != 1 {
		t.Fatalf("tries over three passes = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
	}

	w = newRenewalWorld(dueRenewalTry(nil))
	stale, _ := w.store.GetOrganizationBilling(context.Background(), "org-1")
	cfg := &config.Config{PulseAppURL: "https://pulse.test"}
	for i := 0; i < 2; i++ {
		if err := chargeRenewalRetry(context.Background(), w.store, w.mollie, cfg, stale, renewalNow); err != nil {
			t.Fatalf("runner %d: %v", i, err)
		}
	}
	if len(w.mollie.charges) != 1 {
		t.Errorf("two runners on one stale read charged %d times, want 1 (log %v)", len(w.mollie.charges), w.log)
	}
}

// TestRetryRenewalChargesWithoutTheFailedRenewal: a try needs the failed renewal (its mandate, method and day). When
// Mollie lists no such charge, nothing is charged and the tries end, counted as an error a person looks at.
func TestRetryRenewalChargesWithoutTheFailedRenewal(t *testing.T) {
	w := newRenewalWorld(dueRenewalTry(nil))
	w.mollie.payments = []billing.MolliePaymentSummary{{ID: "tr_other_sub", Status: "failed", SubscriptionID: "sub_orphan", CreatedAt: renewalDeclinedAt}}
	errs := renewalRetryCount(t, metrics.RenewalRetryError)
	w.pass(renewalNow)
	if len(w.mollie.charges) != 0 || w.ob.RenewalRetryAt != nil || w.ob.RenewalRetries != billing.RenewalRetryLimit {
		t.Errorf("charges %d, retry_at %v, tries %d; want none and the tries ended", len(w.mollie.charges), w.ob.RenewalRetryAt, w.ob.RenewalRetries)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryError) - errs; d != 1 {
		t.Errorf("error counted %v, want 1", d)
	}
}

// TestRetryRenewalChargesAClaimWithNoRecordedPayment: the try was made but its payment never recorded (a crash between
// the two, here a failed write). The claim's lease keeps the pass away for an hour; after it, the pass asks Mollie first
// and charges nothing while that try is open, then makes the next try once Mollie says it failed.
func TestRetryRenewalChargesAClaimWithNoRecordedPayment(t *testing.T) {
	w := newRenewalWorld(dueRenewalTry(nil))
	w.store.failRecord = errors.New("connection reset")
	w.pass(renewalNow)
	if len(w.mollie.charges) != 1 || w.ob.RenewalRetries != 1 || w.ob.RenewalRetryPaymentID != "" || w.ob.RenewalRetryClaimedAt == nil {
		t.Fatalf("first pass: tries asked %d, tries %d, payment %q, claimed %v; want one, its payment unrecorded, its claim open",
			len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryPaymentID, w.ob.RenewalRetryClaimedAt)
	}
	if !billing.RenewalTryInFlight(w.ob) {
		t.Error("the open claim does not read as a try in flight: the card-change checkout could ask for the open amount too")
	}
	w.store.failRecord = nil
	w.pass(renewalNow.Add(30 * time.Minute)) // inside the lease
	open := billing.MolliePaymentSummary{ID: "tr_try_1", Status: "pending", Metadata: billing.RenewalRetryMetadata("org-1", 1, billing.FailedRenewal{PaymentID: "tr_renewal"}, "mdt_pinned")}
	w.mollie.payments = []billing.MolliePaymentSummary{declinedRenewal(), open}
	w.pass(renewalNow.Add(2 * time.Hour)) // after it, the try still open at Mollie
	if len(w.mollie.charges) != 1 {
		t.Fatalf("tries while the unrecorded one is open = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
	}
	open.Status = "failed"
	w.mollie.payments = []billing.MolliePaymentSummary{declinedRenewal(), open}
	w.pass(renewalNow.Add(3 * time.Hour))
	if len(w.mollie.charges) != 2 || w.ob.RenewalRetries != 2 || w.ob.RenewalRetryPaymentID != "tr_try_2" {
		t.Errorf("once Mollie says it failed: tries asked %d, tries %d, payment %q; want the next (2, 2, tr_try_2)",
			len(w.mollie.charges), w.ob.RenewalRetries, w.ob.RenewalRetryPaymentID)
	}
}

// ---------- a try whose webhook never came ----------

// heldTry is one of the team's tries as Mollie holds it (try n, made on the declined renewal's mandate), status, its
// outcome a minute after renewalNow.
func heldTry(paymentID, orgID, status string, try int) *billing.MolliePaymentAccessor {
	meta := map[string]interface{}{}
	for k, v := range billing.RenewalRetryMetadata(orgID, try, billing.FailedRenewal{PaymentID: "tr_renewal", DueOn: billing.ChargeDateFromTime(renewalDeclinedAt)}, "mdt_pinned") {
		meta[k] = v
	}
	p := &billing.MolliePaymentAccessor{ID: paymentID, Status: status, Metadata: meta, Amount: &mollie.Amount{Currency: "EUR", Value: "15.00"}}
	p.CustomerID, p.MandateID = "cst_1", "mdt_pinned"
	at := renewalNow.Add(time.Minute)
	switch status {
	case "paid":
		p.PaidAt = &at
	case "failed":
		p.FailedAt = &at
	case "expired":
		p.ExpiredAt = &at
	case "canceled":
		p.CanceledAt = &at
	}
	return p
}

// tryAtMollie is a team whose try n is at Mollie (tr_try_n, named), its lease over a minute before renewalNow.
func tryAtMollie(try int, f func(*database.OrganizationBilling)) *database.OrganizationBilling {
	return dueRenewalTry(func(ob *database.OrganizationBilling) {
		leaseEnd := renewalNow.Add(-time.Minute)
		ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID = try, &leaseEnd, fmt.Sprintf("tr_try_%d", try)
		if f != nil {
			f(ob)
		}
	})
}

// TestRetryRenewalChargesBooksAPaidTryWhoseWebhookNeverCame: the webhook of a paid try never comes. Inside its lease the
// pass leaves the try alone (nothing read); after it, the pass reads the payment back at Mollie, by the id the row
// names, and hands it, paid, to the payment webhook's own code once the team's billing lock is released (that code
// takes the lock itself), which restores the plan; the passes after it find nothing to do, and the payment is handed
// over once in all. Counted webhook_missed.
//
// MUTATION CHECK: drop the read-back from screenRenewalRetry, and the try is never read back (the claim refuses a row
// that names a payment, so nothing else happens either); hand the payment over inside the lock, and lockedAt reads
// org-1.
func TestRetryRenewalChargesBooksAPaidTryWhoseWebhookNeverCame(t *testing.T) {
	w := newRenewalWorld(dueRenewalTry(nil))
	missed := renewalRetryCount(t, metrics.RenewalRetryWebhookMissed)
	w.pass(renewalNow)
	if len(w.mollie.charges) != 1 || w.ob.RenewalRetryPaymentID != "tr_try_1" {
		t.Fatalf("first pass: charges %d, in flight %q; want try 1 made and named (log %v)", len(w.mollie.charges), w.ob.RenewalRetryPaymentID, w.log)
	}
	w.mollie.tryStatus = map[string]string{"tr_try_1": "paid"}

	w.pass(renewalNow.Add(30 * time.Minute)) // inside the lease: its webhook may still come
	if len(w.mollie.paymentReads) != 0 || len(w.webhook.handed) != 0 {
		t.Fatalf("inside the lease the pass read %v and handed over %v; want nothing", w.mollie.paymentReads, w.webhook.handed)
	}

	w.pass(renewalNow.Add(2 * time.Hour)) // after it, no webhook has come
	if strings.Join(w.mollie.paymentReads, " ") != "tr_try_1" {
		t.Fatalf("payments read back = %v, want tr_try_1, by the id the row names", w.mollie.paymentReads)
	}
	if strings.Join(w.webhook.handed, " ") != "tr_try_1" || w.webhook.lockedAt[0] != "" {
		t.Fatalf("handed to the webhook's code %v with the lock held by %q; want tr_try_1, outside the team's billing lock",
			w.webhook.handed, w.webhook.lockedAt)
	}
	if w.ob.SubscriptionStatus != billingstate.StatusActive || w.ob.PaymentFailedAt != nil || billing.RenewalRetriesJoined(w.ob) {
		t.Errorf("status %s, failure %v, tries %d/%v/%q; want the plan restored by the webhook's code", w.ob.SubscriptionStatus,
			w.ob.PaymentFailedAt, w.ob.RenewalRetries, w.ob.RenewalRetryAt, w.ob.RenewalRetryPaymentID)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryWebhookMissed) - missed; d != 1 {
		t.Errorf("webhook_missed counted %v, want 1", d)
	}

	w.pass(renewalNow.Add(3 * time.Hour))
	w.pass(renewalNow.Add(26 * time.Hour))
	if len(w.webhook.handed) != 1 || len(w.mollie.charges) != 1 {
		t.Errorf("after the plan was restored: handed over %v, charges %d; want the one hand-over and no other try", w.webhook.handed, len(w.mollie.charges))
	}
}

// TestRetryRenewalChargesSchedulesAfterAFailedTryWhoseWebhookNeverCame: the webhook of a try that failed, expired or
// was canceled never comes. After the lease the pass reads it back and hands it to the webhook's code, which schedules
// the next try a day after the failure, as the webhook would have: the try is no longer in flight (the checkout asks for
// the open amount again), and the next try is made when due.
//
// MUTATION CHECK: hand back only paid tries (readBackRenewalTry's settled statuses), and the three cases stay in flight
// with no next try.
func TestRetryRenewalChargesSchedulesAfterAFailedTryWhoseWebhookNeverCame(t *testing.T) {
	for _, status := range []string{"failed", "expired", "canceled"} {
		t.Run(status, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			w.pass(renewalNow)
			w.mollie.tryStatus = map[string]string{"tr_try_1": status}
			w.pass(renewalNow.Add(2 * time.Hour))
			next := renewalNow.Add(time.Minute).Add(24 * time.Hour)
			if strings.Join(w.webhook.handed, " ") != "tr_try_1" {
				t.Fatalf("handed over %v, want tr_try_1", w.webhook.handed)
			}
			if w.ob.RenewalRetries != 1 || w.ob.RenewalRetryPaymentID != "" || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(next) {
				t.Fatalf("tries %d, in flight %q, next %v; want 1 used, none in flight, the next a day after the failure (%s)",
					w.ob.RenewalRetries, w.ob.RenewalRetryPaymentID, w.ob.RenewalRetryAt, next)
			}
			if billing.RenewalTryInFlight(w.ob) {
				t.Error("the try still reads as in flight: the checkout would stay a plain card change until day 14")
			}
			w.pass(next.Add(time.Minute))
			if len(w.mollie.charges) != 2 || w.mollie.charges[1].metadata["try"] != "2" || w.ob.RenewalRetryPaymentID != "tr_try_2" {
				t.Errorf("at the next try's time: charges %d, try %q, in flight %q; want try 2 made", len(w.mollie.charges),
					w.mollie.charges[len(w.mollie.charges)-1].metadata["try"], w.ob.RenewalRetryPaymentID)
			}
		})
	}
}

// TestRetryRenewalChargesWaitsOnATryStillOpenAtMollie: a try Mollie still holds open after its lease (a direct debit
// takes days) is not handed over: it stays in flight, the checkout a plain card change, and the pass reads it again an
// hour later, not before.
//
// MUTATION CHECK: hand an open try to the webhook's code, and the handed list is not empty; skip the wait's write, and
// the pass inside the hour reads it again.
func TestRetryRenewalChargesWaitsOnATryStillOpenAtMollie(t *testing.T) {
	for _, status := range []string{"open", "pending", "authorized"} {
		t.Run(status, func(t *testing.T) {
			w := newRenewalWorld(tryAtMollie(1, nil))
			w.mollie.held = map[string]*billing.MolliePaymentAccessor{"tr_try_1": heldTry("tr_try_1", "org-1", status, 1)}
			deferred := renewalRetryCount(t, metrics.RenewalRetryDeferred)
			w.pass(renewalNow)
			again := renewalNow.Add(renewalRetryLookAgain)
			if len(w.webhook.handed) != 0 || len(w.mollie.charges) != 0 {
				t.Fatalf("handed over %v, charges %d; want neither while Mollie holds the try %s", w.webhook.handed, len(w.mollie.charges), status)
			}
			if w.ob.RenewalRetryPaymentID != "tr_try_1" || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(again) || !billing.RenewalTryInFlight(w.ob) {
				t.Errorf("in flight %q, read again at %v; want tr_try_1 kept in flight, read again at %s", w.ob.RenewalRetryPaymentID, w.ob.RenewalRetryAt, again)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryDeferred) - deferred; d != 1 {
				t.Errorf("deferred counted %v, want 1", d)
			}
			w.pass(renewalNow.Add(30 * time.Minute))
			if len(w.mollie.paymentReads) != 1 {
				t.Errorf("payments read %v; want one read, none again inside the hour", w.mollie.paymentReads)
			}
			w.mollie.held["tr_try_1"] = heldTry("tr_try_1", "org-1", "paid", 1)
			w.pass(again.Add(time.Minute))
			if strings.Join(w.webhook.handed, " ") != "tr_try_1" {
				t.Errorf("once Mollie holds it paid: handed over %v, want tr_try_1", w.webhook.handed)
			}
		})
	}
}

// TestRetryRenewalChargesReadsBackTheLastTryAfterItsDays: a try at Mollie is read back whatever else the row says of the
// tries: the last of the five, past the days for the tries. Its payment exists and its outcome is applied, never
// dropped by ending the tries over it.
//
// MUTATION CHECK: put the read-back below the window and limit checks in screenRenewalRetry, and the tries end with the
// paid try dropped (nothing handed over).
func TestRetryRenewalChargesReadsBackTheLastTryAfterItsDays(t *testing.T) {
	w := newRenewalWorld(tryAtMollie(billing.RenewalRetryLimit, func(ob *database.OrganizationBilling) {
		failed := renewalNow.Add(-7 * 24 * time.Hour)
		ob.PaymentFailedAt = &failed
	}))
	w.mollie.held = map[string]*billing.MolliePaymentAccessor{"tr_try_5": heldTry("tr_try_5", "org-1", "paid", billing.RenewalRetryLimit)}
	w.pass(renewalNow)
	if strings.Join(w.webhook.handed, " ") != "tr_try_5" {
		t.Fatalf("handed over %v, want the last try tr_try_5 (log %v)", w.webhook.handed, w.log)
	}
	if w.ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status %s, want the plan restored by the paid last try", w.ob.SubscriptionStatus)
	}
}

// TestRetryRenewalChargesAReadBackThatSettlesNothing: what the pass does when it cannot read the try back, or the
// webhook's code does not settle it. Mollie unreachable: deferred, the try left as it is for the next pass; a 401 or a
// 404: an error, left as it is; a payment that is not this team's try: an error, never handed over. The webhook's code
// failing: an error, the try still in flight and read back at the next pass; the webhook's code settling nothing: an
// error. No webhook's code wired: an error. In none of them is a try made.
//
// MUTATION CHECK: drop the check of the row after the hand-over, and the "settles nothing" case counts no error; drop
// the metadata check, and another team's payment is handed over.
func TestRetryRenewalChargesAReadBackThatSettlesNothing(t *testing.T) {
	cases := []struct {
		name       string
		held       *billing.MolliePaymentAccessor
		readErr    error
		webhookErr error
		inert      bool
		noWebhook  bool
		handed     int
		outcome    string
	}{
		{"Mollie cannot be reached", nil, errors.New("mollie get payment: dial tcp: i/o timeout"), nil, false, false, 0, metrics.RenewalRetryDeferred},
		{"Mollie answers 503", nil, mollieAnswer(503), nil, false, false, 0, metrics.RenewalRetryDeferred},
		{"Mollie answers 401", nil, mollieAnswer(401), nil, false, false, 0, metrics.RenewalRetryError},
		{"Mollie answers 404", nil, mollieAnswer(404), nil, false, false, 0, metrics.RenewalRetryError},
		{"another team's payment", heldTry("tr_try_1", "org-2", "paid", 1), nil, nil, false, false, 0, metrics.RenewalRetryError},
		{"the webhook's code fails", heldTry("tr_try_1", "org-1", "paid", 1), nil, errors.New("answered 500"), false, false, 1, metrics.RenewalRetryError},
		{"the webhook's code settles nothing", heldTry("tr_try_1", "org-1", "paid", 1), nil, nil, true, false, 1, metrics.RenewalRetryError},
		{"no webhook's code wired", heldTry("tr_try_1", "org-1", "paid", 1), nil, nil, false, true, 0, metrics.RenewalRetryError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(tryAtMollie(1, nil))
			due := *w.ob.RenewalRetryAt
			if tc.held != nil {
				w.mollie.held = map[string]*billing.MolliePaymentAccessor{"tr_try_1": tc.held}
			}
			w.mollie.getPaymentErr = tc.readErr
			w.webhook.err, w.webhook.inert = tc.webhookErr, tc.inert
			counted := renewalRetryCount(t, tc.outcome)
			if tc.noWebhook {
				RetryRenewalCharges(context.Background(), w.store, w.mollie, nil, &config.Config{PulseAppURL: "https://pulse.test"}, renewalNow,
					func() time.Time { return renewalNow })
			} else {
				w.pass(renewalNow)
			}
			if len(w.webhook.handed) != tc.handed || len(w.mollie.charges) != 0 {
				t.Fatalf("handed over %v, charges %d; want %d hand-overs and no try", w.webhook.handed, len(w.mollie.charges), tc.handed)
			}
			if w.ob.RenewalRetryPaymentID != "tr_try_1" || w.ob.RenewalRetries != 1 || w.ob.RenewalRetryAt == nil || !w.ob.RenewalRetryAt.Equal(due) {
				t.Errorf("in flight %q, tries %d, due %v; want the try left as it was (tr_try_1, 1, %s), read back at the next pass",
					w.ob.RenewalRetryPaymentID, w.ob.RenewalRetries, w.ob.RenewalRetryAt, due)
			}
			if d := renewalRetryCount(t, tc.outcome) - counted; d != 1 {
				t.Errorf("%s counted %v, want 1", tc.outcome, d)
			}
		})
	}

	// The webhook's code failed once: the next pass reads the try back again and hands it over again.
	w := newRenewalWorld(tryAtMollie(1, nil))
	w.mollie.held = map[string]*billing.MolliePaymentAccessor{"tr_try_1": heldTry("tr_try_1", "org-1", "paid", 1)}
	w.webhook.err = errors.New("answered 500")
	w.pass(renewalNow)
	w.webhook.err = nil
	w.pass(renewalNow.Add(time.Hour))
	if strings.Join(w.webhook.handed, " ") != "tr_try_1 tr_try_1" || w.ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("handed over %v, status %s; want it handed over again at the next pass and the plan restored", w.webhook.handed, w.ob.SubscriptionStatus)
	}
}

// ---------- joining: the payment webhook and the reconciler ----------

// TestJoinRenewalRetriesThroughTheReconciler: a team that was past due before the tries shipped (the 08-12 decline:
// Mollie ended its subscription at once and the reconciler cleared its date then) joins on the reconciler's next read of
// its subscription, for the tries left in its five days, without a manual step; it joins once; and the next pass makes
// its first try left. The reconciler leaves a live subscription, and a team that is not past due, alone. (The call from
// refreshSchedule itself is held by billing_renewal_retry_db_test.go.)
//
// MUTATION CHECK: count no passed days in billing.StartRenewalRetries, and the team gets all five tries; drop the
// Ended() condition in reconcileRenewalRetries, and the live case joins (the decision's own check is
// TestJoinRenewalRetriesNeverWhileLive).
func TestJoinRenewalRetriesThroughTheReconciler(t *testing.T) {
	failed := renewalDeclinedAt
	ob := &database.OrganizationBilling{
		OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1", BillingMandateID: "mdt_pinned",
		BillingCountry: "BE", PlanID: "business", BillingInterval: "month", PageviewLimit: 100000,
		SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed,
	}
	w := newRenewalWorld(ob)
	ended := billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled", AmountCents: 1500, Currency: "EUR"}
	joinedAt := renewalDeclinedAt.Add(31 * time.Hour) // the deploy, a day and a half after the decline
	scheduled := renewalRetryCount(t, metrics.RenewalRetryScheduled)

	subject := database.ReconcileSubject{OrganizationID: "org-1", BillingCustomerID: "cst_1", SubscriptionID: "sub_1",
		SubscriptionStatus: billingstate.StatusPastDue}
	// What the reconciler leaves alone: a live subscription (Mollie retries it), and a team that is not past due.
	reconcileRenewalRetries(context.Background(), w.store, w.mollie, subject, billing.MollieSchedule{SubscriptionID: "sub_1", Status: "active"}, joinedAt)
	active := subject
	active.SubscriptionStatus = billingstate.StatusActive
	reconcileRenewalRetries(context.Background(), w.store, w.mollie, active, ended, joinedAt)
	if len(w.log) != 0 || billing.RenewalRetriesJoined(ob) {
		t.Fatalf("the reconciler acted on a live subscription or an active team: %v, tries %d/%v", w.log, ob.RenewalRetries, ob.RenewalRetryAt)
	}

	reconcileRenewalRetries(context.Background(), w.store, w.mollie, subject, ended, joinedAt)
	if ob.RenewalRetries != 1 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(joinedAt) {
		t.Fatalf("after the reconciler: tries %d, due %v; want 1 day counted, the next try due at once (%s)", ob.RenewalRetries, ob.RenewalRetryAt, joinedAt)
	}
	if want := "lock:org-1 start:org-1:1 unlock:org-1"; strings.Join(w.log, " ") != want {
		t.Errorf("log = %q, want %q: the join under the team's billing lock", strings.Join(w.log, " "), want)
	}
	if len(w.mollie.mandateReads) != 0 {
		t.Errorf("joining read mandates %v; want none for a subscription that names no fixed mandate", w.mollie.mandateReads)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryScheduled) - scheduled; d != 1 {
		t.Errorf("scheduled counted %v, want 1", d)
	}

	reconcileRenewalRetries(context.Background(), w.store, w.mollie, subject, ended, joinedAt.Add(time.Hour))
	if ob.RenewalRetries != 1 || !ob.RenewalRetryAt.Equal(joinedAt) {
		t.Errorf("a second read joined again: tries %d, due %v", ob.RenewalRetries, ob.RenewalRetryAt)
	}

	w.pass(joinedAt.Add(time.Hour))
	if len(w.mollie.charges) != 1 || w.mollie.charges[0].metadata["try"] != "2" || w.mollie.charges[0].mandateID != "mdt_pinned" {
		t.Errorf("tries %+v, want one: try 2 of 5 on the card the renewal was declined on", w.mollie.charges)
	}
}

// TestJoinRenewalRetriesNeverWhileLive: the payment webhook asks at every failed renewal; while Mollie's subscription is
// live (it retries the renewal itself) the team does not join and nothing is written: never two parties charging one
// period. A failure older than five days does not join either.
func TestJoinRenewalRetriesNeverWhileLive(t *testing.T) {
	failed := renewalDeclinedAt
	newOB := func() *database.OrganizationBilling {
		return &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
			SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed}
	}
	ob := newOB()
	var log []string
	store := newRenewalStore(&log, ob)
	mollieRetries := renewalRetryCount(t, metrics.RenewalRetryMollieRetries)
	joined, err := JoinRenewalRetries(context.Background(), store, noMandateRead(t), ob, billing.MollieSchedule{SubscriptionID: "sub_1", Status: "active"}, renewalDeclinedAt.Add(time.Minute), "payment webhook")
	if err != nil || joined || billing.RenewalRetriesJoined(ob) || len(log) != 0 {
		t.Fatalf("joined %v (%v), state %d/%v, writes %v; want nothing while Mollie's subscription is live", joined, err, ob.RenewalRetries, ob.RenewalRetryAt, log)
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryMollieRetries) - mollieRetries; d != 1 {
		t.Errorf("mollie_retries counted %v, want 1", d)
	}

	ob = newOB()
	store = newRenewalStore(&log, ob)
	if joined, err := JoinRenewalRetries(context.Background(), store, noMandateRead(t), ob, billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled"},
		renewalDeclinedAt.Add(6*24*time.Hour), "reconciler"); err != nil || joined {
		t.Errorf("a failure six days old joined = %v (%v), want not", joined, err)
	}
	if joined, err := JoinRenewalRetries(context.Background(), store, noMandateRead(t), ob, billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled"},
		renewalDeclinedAt.Add(time.Minute), "payment webhook"); err != nil || !joined || ob.RenewalRetries != 0 || !ob.RenewalRetryAt.Equal(renewalDeclinedAt.Add(24*time.Hour)) {
		t.Errorf("joined at the decline = %v (%v), tries %d, due %v; want five tries, the first a day after", joined, err, ob.RenewalRetries, ob.RenewalRetryAt)
	}
}

// mandateReaderFunc is a MandateReader from a function.
type mandateReaderFunc func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error)

func (f mandateReaderFunc) GetMandate(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
	return f(ctx, customerID, mandateID)
}

// noMandateRead is a MandateReader that fails the test when it is asked: joining reads a mandate only for a subscription
// fixed to one.
func noMandateRead(t *testing.T) MandateReader {
	return mandateReaderFunc(func(_ context.Context, _, mandateID string) (billing.MollieMandate, error) {
		t.Errorf("read mandate %q; want no read for a subscription that names no fixed mandate", mandateID)
		return billing.MollieMandate{}, errors.New("no read expected")
	})
}

// fixedToRevokedMandate is the 08-12 decline on a subscription Pulse had pinned after a card change: Mollie ended it at
// the declined renewal and revoked the mandate it was fixed to (the world's Mollie holds no mdt_fixed: it answers 410).
func fixedToRevokedMandate() billing.MollieSchedule {
	return billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled", AmountCents: 1500, Currency: "EUR", MandateID: "mdt_fixed"}
}

// TestJoinRenewalRetriesFixedMandateGone: a team whose ended subscription was fixed to a mandate (Pulse pins one after a
// card change and after the dunning cure) joins only while Mollie says that mandate can still be charged. Revoked with
// the subscription (410), unknown (404) or invalid, and the team is recorded with no try at all: no next try for the
// Billing page or an email to name, nothing for the billing pass, counted no_mandate once, and a later read (the
// reconciler's hourly one, a webhook redelivery) changes nothing and reads nothing. A valid or pending fixed mandate
// joins as before (pending may still turn valid; each try reads the renewal's mandate again).
//
// MUTATION CHECK: drop the fixed-mandate read from JoinRenewalRetries, and the gone cases join with a next try due a day
// after the decline; read a pending mandate as gone (billing.MandateGoneForGood), and the pending case gets no try.
func TestJoinRenewalRetriesFixedMandateGone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mandates   map[string]billing.MollieMandate
		mandateErr error
		wantTry    bool
	}{
		{"revoked with the subscription (410)", nil, nil, false},
		{"never held (404)", nil, mollieAnswer(404), false},
		{"invalid", map[string]billing.MollieMandate{"mdt_fixed": {ID: "mdt_fixed", Method: "creditcard", Status: "invalid"}}, nil, false},
		{"valid", map[string]billing.MollieMandate{"mdt_fixed": validCard("mdt_fixed")}, nil, true},
		{"pending", map[string]billing.MollieMandate{"mdt_fixed": {ID: "mdt_fixed", Method: "directdebit", Status: "pending"}}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := renewalDeclinedAt
			ob := &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
				BillingMandateID: "mdt_fixed", PlanID: "business", BillingInterval: "month",
				SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed}
			w := newRenewalWorld(ob)
			w.mollie.mandates, w.mollie.mandateErr = tc.mandates, tc.mandateErr
			noMandate, scheduled := renewalRetryCount(t, metrics.RenewalRetryNoMandate), renewalRetryCount(t, metrics.RenewalRetryScheduled)

			joined, err := JoinRenewalRetries(context.Background(), w.store, w.mollie, ob, fixedToRevokedMandate(), renewalDeclinedAt.Add(time.Minute), "payment webhook")
			if err != nil || joined != tc.wantTry {
				t.Fatalf("joined = %v (%v), want %v", joined, err, tc.wantTry)
			}
			if strings.Join(w.mollie.mandateReads, " ") != "mdt_fixed" {
				t.Errorf("mandates read %v, want the fixed one once", w.mollie.mandateReads)
			}
			next, shown := billing.NextRenewalTry(ob)
			if tc.wantTry {
				if ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(renewalDeclinedAt.Add(24*time.Hour)) || !shown {
					t.Errorf("tries %d, due %v, next shown %v; want five tries, the first a day after the decline", ob.RenewalRetries, ob.RenewalRetryAt, shown)
				}
				if d := renewalRetryCount(t, metrics.RenewalRetryScheduled) - scheduled; d != 1 {
					t.Errorf("scheduled counted %v, want 1", d)
				}
				return
			}
			if ob.RenewalRetries != billing.RenewalRetryLimit || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryClaimedAt != nil {
				t.Errorf("tries %d, due %v, in flight %q, claimed %v; want no try left and none due",
					ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt)
			}
			if shown {
				t.Errorf("the Billing page would show a next try at %s that will never be made", next)
			}
			if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
				t.Errorf("status %s, failed %v; want still past due with its failure (Pay now and day 14 as before)", ob.SubscriptionStatus, ob.PaymentFailedAt)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryNoMandate) - noMandate; d != 1 {
				t.Errorf("no_mandate counted %v, want 1", d)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryScheduled) - scheduled; d != 0 {
				t.Errorf("scheduled counted %v, want 0", d)
			}
			if want := "skip:org-1"; strings.Join(w.log, " ") != want {
				t.Errorf("writes %q, want %q", strings.Join(w.log, " "), want)
			}

			// The reconciler's next read, and the billing pass: nothing read, written, charged or counted.
			reconcileRenewalRetries(context.Background(), w.store, w.mollie, database.ReconcileSubject{OrganizationID: "org-1",
				BillingCustomerID: "cst_1", SubscriptionID: "sub_1", SubscriptionStatus: billingstate.StatusPastDue}, fixedToRevokedMandate(),
				renewalDeclinedAt.Add(time.Hour))
			w.pass(renewalDeclinedAt.Add(25 * time.Hour))
			if len(w.mollie.mandateReads) != 1 || len(w.mollie.charges) != 0 || ob.RenewalRetryAt != nil {
				t.Errorf("after: mandates read %v, charges %d, due %v; want nothing more", w.mollie.mandateReads, len(w.mollie.charges), ob.RenewalRetryAt)
			}
			if want := "skip:org-1 lock:org-1 unlock:org-1"; strings.Join(w.log, " ") != want {
				t.Errorf("writes %q, want %q", strings.Join(w.log, " "), want)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryNoMandate) - noMandate; d != 1 {
				t.Errorf("no_mandate counted %v in all, want 1", d)
			}
		})
	}
}

// TestJoinRenewalRetriesFixedMandateUnanswered: when Mollie does not say whether the fixed mandate can be charged (no
// answer or a 5xx, counted deferred; a 401, counted error), the team does not join and nothing is written, so no try is
// promised on a guess; the reconciler's next read asks again and records the answer then.
//
// MUTATION CHECK: read any error on the fixed mandate as gone, and the 503 case is recorded with no try.
func TestJoinRenewalRetriesFixedMandateUnanswered(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"no answer", errors.New("mollie get mandate: dial tcp: i/o timeout"), metrics.RenewalRetryDeferred},
		{"503", mollieAnswer(503), metrics.RenewalRetryDeferred},
		{"401", mollieAnswer(401), metrics.RenewalRetryError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := renewalDeclinedAt
			ob := &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
				SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed}
			w := newRenewalWorld(ob)
			w.mollie.mandateErr = tc.err
			subject := database.ReconcileSubject{OrganizationID: "org-1", BillingCustomerID: "cst_1", SubscriptionID: "sub_1",
				SubscriptionStatus: billingstate.StatusPastDue}
			counted, noMandate := renewalRetryCount(t, tc.outcome), renewalRetryCount(t, metrics.RenewalRetryNoMandate)

			reconcileRenewalRetries(context.Background(), w.store, w.mollie, subject, fixedToRevokedMandate(), renewalDeclinedAt.Add(time.Hour))
			if billing.RenewalRetriesJoined(ob) || strings.Join(w.log, " ") != "lock:org-1 unlock:org-1" {
				t.Fatalf("tries %d/%v, writes %v; want nothing written while Mollie has not said", ob.RenewalRetries, ob.RenewalRetryAt, w.log)
			}
			if d := renewalRetryCount(t, tc.outcome) - counted; d != 1 {
				t.Errorf("%s counted %v, want 1", tc.outcome, d)
			}

			w.mollie.mandateErr = nil // Mollie answers the next read: the mandate is gone (410)
			reconcileRenewalRetries(context.Background(), w.store, w.mollie, subject, fixedToRevokedMandate(), renewalDeclinedAt.Add(2*time.Hour))
			if ob.RenewalRetries != billing.RenewalRetryLimit || ob.RenewalRetryAt != nil {
				t.Errorf("after the answer: tries %d, due %v; want recorded with no try", ob.RenewalRetries, ob.RenewalRetryAt)
			}
			if d := renewalRetryCount(t, metrics.RenewalRetryNoMandate) - noMandate; d != 1 {
				t.Errorf("no_mandate counted %v, want 1", d)
			}
		})
	}
}

// TestRenewalRetryPlan: a try is named for the plan the renewal billed: a downgrade scheduled for the renewal applies
// with it, an upgrade waiting on its prorated charge does not (the interval tells them apart here): the upgrade stays
// pending through the renewal, as the payment webhook's renewalPlanChange leaves it.
//
// MUTATION CHECK: name the try for any pending change, and the upgrade case reads "year".
func TestRenewalRetryPlan(t *testing.T) {
	store := newRenewalStore(new([]string))
	if p, iv, err := renewalRetryPlan(context.Background(), store, dueRenewalTry(nil)); err != nil || p != "business" || iv != "month" {
		t.Errorf("no pending change: %s %s (%v), want business month", p, iv, err)
	}
	// Business 100,000 yearly (19,000) to Business 50,000 monthly (1,500): a downgrade, applied with the renewal.
	down := dueRenewalTry(func(ob *database.OrganizationBilling) {
		ob.BillingInterval = "year"
		ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval = "business", 50000, "month"
	})
	if p, iv, err := renewalRetryPlan(context.Background(), store, down); err != nil || p != "business" || iv != "month" {
		t.Errorf("a downgrade scheduled for the renewal: %s %s (%v), want the pending business month", p, iv, err)
	}
	// Business 100,000 monthly (1,900) to Business 250,000 yearly (29,000): an upgrade waiting on its charge.
	up := dueRenewalTry(func(ob *database.OrganizationBilling) {
		ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval = "business", 250000, "year"
	})
	if p, iv, err := renewalRetryPlan(context.Background(), store, up); err != nil || p != "business" || iv != "month" {
		t.Errorf("an upgrade waiting on its charge: %s %s (%v), want the current business month", p, iv, err)
	}
}

// TestRetryRenewalChargesTheMethodSavedAfterTheFailure (ruled 11-12-2026, design 10-12-2026 question 6): when the team
// stored a payment method after its renewal failed (its billing_mandate_id is not the declined renewal's, and Mollie
// created it after payment_failed_at) and Mollie states it valid, the try charges that one; one set up before the
// failure, or not valid, leaves the declined renewal's own as before (R171), and a read Mollie does not answer waits.
//
// MUTATION CHECK: drop the CreatedAt condition from billing.RenewalRetrySavedMandateUsable, and the saved-before case
// charges mdt_new; drop the saved-mandate branch from renewalRetryMandate, and the saved-after case charges mdt_pinned.
func TestRetryRenewalChargesTheMethodSavedAfterTheFailure(t *testing.T) {
	saved := func(created time.Time, status string) billing.MollieMandate {
		return billing.MollieMandate{ID: "mdt_new", Method: "creditcard", Status: status, CreatedAt: created}
	}
	pinned := validCard("mdt_pinned")
	for _, tc := range []struct {
		name       string
		mandates   map[string]billing.MollieMandate
		mandateErr error
		want       string // the mandate charged; "" for no charge this pass
	}{
		{"saved after the failure, valid", map[string]billing.MollieMandate{"mdt_new": saved(renewalDeclinedAt.Add(2*time.Hour), "valid"), "mdt_pinned": pinned}, nil, "mdt_new"},
		{"saved before the failure", map[string]billing.MollieMandate{"mdt_new": saved(renewalDeclinedAt.Add(-48*time.Hour), "valid"), "mdt_pinned": pinned}, nil, "mdt_pinned"},
		{"saved after the failure, not valid", map[string]billing.MollieMandate{"mdt_new": saved(renewalDeclinedAt.Add(2*time.Hour), "invalid"), "mdt_pinned": pinned}, nil, "mdt_pinned"},
		{"saved after the failure, gone", map[string]billing.MollieMandate{"mdt_pinned": pinned}, nil, "mdt_pinned"},
		{"Mollie does not answer", nil, errors.New("mollie get mandate: 503"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) { ob.BillingMandateID = "mdt_new" }))
			w.mollie.mandates, w.mollie.mandateErr = tc.mandates, tc.mandateErr
			w.pass(renewalNow)
			switch {
			case tc.want == "" && len(w.mollie.charges) != 0:
				t.Fatalf("charged %+v; want nothing while Mollie does not say", w.mollie.charges)
			case tc.want == "":
				if w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil {
					t.Errorf("tries %d, next %v; want no try used and the try still due", w.ob.RenewalRetries, w.ob.RenewalRetryAt)
				}
			case len(w.mollie.charges) != 1 || w.mollie.charges[0].mandateID != tc.want:
				t.Fatalf("charges %+v, want one on %s", w.mollie.charges, tc.want)
			}
		})
	}
}

// TestJoinRenewalRetriesMarksTheTriesOverWhenMollieGaveUp (ruled 11-12-2026, design 10-12-2026 question 3): a past-due
// team whose subscription Mollie ended after the five days for Pulse's tries joins nothing, and the end of its tries is
// recorded once (database.MarkRenewalRetriesOver, counted mollie_gave_up), so the retries-ended email goes worded for
// retries Pulse did not make. A live subscription, a team cancelling, or one inside its five days records nothing.
//
// MUTATION CHECK: drop the DaysOver branch from JoinRenewalRetries, and the ended case records no end.
func TestJoinRenewalRetriesMarksTheTriesOverWhenMollieGaveUp(t *testing.T) {
	failed := renewalDeclinedAt
	newOB := func(f func(*database.OrganizationBilling)) *database.OrganizationBilling {
		ob := &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
			SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed}
		if f != nil {
			f(ob)
		}
		return ob
	}
	ended := billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled"}
	sixDays := renewalDeclinedAt.Add(6 * 24 * time.Hour)

	ob := newOB(nil)
	var log []string
	store := newRenewalStore(&log, ob)
	gaveUp := renewalRetryCount(t, metrics.RenewalRetryMollieGaveUp)
	for i := 0; i < 2; i++ {
		if joined, err := JoinRenewalRetries(context.Background(), store, noMandateRead(t), ob, ended, sixDays, "reconciler"); err != nil || joined {
			t.Fatalf("pass %d: joined %v (%v), want not: the five days are over", i, joined, err)
		}
	}
	if ob.RenewalRetriesEndedAt == nil || strings.Join(log, ",") != "over:org-1" || billing.RenewalRetriesJoined(ob) {
		t.Errorf("end %v, writes %v, joined %v; want the end recorded once and no tries", ob.RenewalRetriesEndedAt, log, billing.RenewalRetriesJoined(ob))
	}
	if d := renewalRetryCount(t, metrics.RenewalRetryMollieGaveUp) - gaveUp; d != 1 {
		t.Errorf("mollie_gave_up counted %v, want 1", d)
	}

	for _, tc := range []struct {
		name  string
		set   func(*database.OrganizationBilling)
		sched billing.MollieSchedule
		now   time.Time
	}{
		{"live", nil, billing.MollieSchedule{SubscriptionID: "sub_1", Status: "active"}, sixDays},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }, ended, sixDays},
		{"inside its five days", nil, ended, renewalDeclinedAt.Add(2 * 24 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ob := newOB(tc.set)
			var log []string
			store := newRenewalStore(&log, ob)
			if _, err := JoinRenewalRetries(context.Background(), store, noMandateRead(t), ob, tc.sched, tc.now, "reconciler"); err != nil {
				t.Fatal(err)
			}
			if ob.RenewalRetriesEndedAt != nil {
				t.Errorf("end recorded %v, want none (writes %v)", ob.RenewalRetriesEndedAt, log)
			}
		})
	}
}

// TestRetryRenewalTooLateIsDecidedByTheMethodCharged: a direct debit started after day 6 could still be settling when
// the team moves to the free plan, so no try starts one; the method that decides is the one the try would charge (a
// method the team saved after the failure, or the declined renewal's own), never the declined renewal's alone. A SEPA
// mandate saved after a declined card is not debited late in the window (the tries end); a card saved after a refused
// debit may still be charged. Both teams were taken over on day 5, so their days for the tries are not over.
//
// MUTATION CHECK: decide by failed.Method again, and the SEPA case debits mdt_sepa while the card case charges nothing.
func TestRetryRenewalTooLateIsDecidedByTheMethodCharged(t *testing.T) {
	late := renewalDeclinedAt.Add(6*24*time.Hour + time.Hour)
	takenOver := renewalDeclinedAt.Add(5 * 24 * time.Hour)
	savedAfter := renewalDeclinedAt.Add(3 * time.Hour)
	for _, tc := range []struct {
		name          string
		renewalMethod string
		saved         billing.MollieMandate
		want          string // the mandate charged; "" when the tries end with nothing charged
	}{
		{"a SEPA mandate saved after a declined card", "creditcard",
			billing.MollieMandate{ID: "mdt_sepa", Method: "directdebit", Status: "valid", CreatedAt: savedAfter}, ""},
		{"a card saved after a refused debit", "directdebit",
			billing.MollieMandate{ID: "mdt_card", Method: "creditcard", Status: "valid", CreatedAt: savedAfter}, "mdt_card"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(func(ob *database.OrganizationBilling) {
				ob.BillingMandateID = tc.saved.ID
				at := takenOver
				ob.RenewalTakeoverAt = &at
			}))
			w.mollie.mandates = map[string]billing.MollieMandate{
				tc.saved.ID:  tc.saved,
				"mdt_pinned": {ID: "mdt_pinned", Method: tc.renewalMethod, Status: "valid"},
			}
			renewal := declinedRenewal()
			renewal.Method = tc.renewalMethod
			w.mollie.payments = []billing.MolliePaymentSummary{renewal}
			w.pass(late)
			switch {
			case tc.want == "" && len(w.mollie.charges) != 0:
				t.Fatalf("charged %+v; want nothing: a direct debit started now could settle after the move to the free plan", w.mollie.charges)
			case tc.want == "" && (w.ob.RenewalRetryAt != nil || w.ob.RenewalRetries != billing.RenewalRetryLimit):
				t.Errorf("tries %d, next %v; want the tries ended", w.ob.RenewalRetries, w.ob.RenewalRetryAt)
			case tc.want != "" && (len(w.mollie.charges) != 1 || w.mollie.charges[0].mandateID != tc.want):
				t.Fatalf("charges %+v, want one on %s", w.mollie.charges, tc.want)
			}
		})
	}
}
