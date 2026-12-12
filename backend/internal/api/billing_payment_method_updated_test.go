//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/iris"
)

// The payment method email through the Mollie webhook: a card change that is stored tells everyone who can manage
// billing, and nobody else. DB-backed and named *Billing*, so CI's `-run 'Billing'` selection runs them against
// Postgres. Iris is a stub the chokepoint produces to, so each test reads the request that reached it.

// paymentMethodIris is the Iris the chokepoint produces to: it records every produced event and answers 201, or, once
// told to refuse, the terminal 422 Iris answers a producer bug with.
type paymentMethodIris struct {
	mu     sync.Mutex
	events []iris.CreateEventRequest
	refuse bool
}

func newPaymentMethodIris(t *testing.T, db *database.Client) *paymentMethodIris {
	t.Helper()
	s := &paymentMethodIris{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req iris.CreateEventRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("stub iris could not decode the produce body: %v", err)
		}
		s.mu.Lock()
		s.events = append(s.events, req)
		refuse := s.refuse
		s.mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(iris.ErrorBody{Error: iris.ErrorDetail{Code: "invalid_payload", Message: "refused by the test", Terminal: true}})
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(iris.CreateEventResponse{EventID: "evt-1", ReceiptsCreated: len(req.Recipients)})
	}))
	t.Cleanup(srv.Close)
	db.SetIrisProducer(iris.New(srv.URL, "secret"))
	return s
}

// refuseFromNow makes Iris answer a terminal 422 to every event from here on.
func (s *paymentMethodIris) refuseFromNow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse = true
}

func (s *paymentMethodIris) produced() []iris.CreateEventRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]iris.CreateEventRequest(nil), s.events...)
}

// paymentMethodTeam is a workspace with one member for each way a role can hold billing.manage, or not.
type paymentMethodTeam struct {
	org                                   string
	owner, manager, admin, member, viewer string
}

// seedPaymentMethodTeam seeds a workspace and its billing row (an active subscription whose stored mandate is
// previous). The default roles hold billing.manage only for the owner role; managers adds a member of it and one of a
// custom role that lists it, and without it nobody on the team can manage billing.
func seedPaymentMethodTeam(t *testing.T, db *database.Client, previous string, managers bool) paymentMethodTeam {
	t.Helper()
	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, org)
	for slug, perms := range map[string]string{"billing-manager": `ARRAY['billing.manage']`, "billing-viewer": `ARRAY['billing.view']`} {
		if _, err := db.DB().Exec(`INSERT INTO organization_roles (id, organization_id, name, slug, permissions)
			VALUES (gen_random_uuid(), $1, $2, $2, `+perms+`)`, org, slug); err != nil {
			t.Fatal(err)
		}
	}
	team := paymentMethodTeam{
		org:    org,
		admin:  dbtesting.SeedOrgMember(t, db, org, "admin"),
		member: dbtesting.SeedOrgMember(t, db, org, "member"),
		viewer: dbtesting.SeedOrgMember(t, db, org, "billing-viewer"),
	}
	if managers {
		team.owner = dbtesting.SeedOrgMember(t, db, org, "owner")
		team.manager = dbtesting.SeedOrgMember(t, db, org, "billing-manager")
	}
	seedWebhookBilling(t, db, org, "solo", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(24*time.Hour)))
	if previous != "" {
		if _, err := db.DB().Exec(`UPDATE organization_billing SET billing_mandate_id = $2 WHERE organization_id = $1`, org, previous); err != nil {
			t.Fatal(err)
		}
	}
	return team
}

// paymentMethodPaidAt is 10 November 00:30 at +01:00: 9 November 23:30 in UTC, so a day taken in any other zone than
// UTC reads wrong.
var paymentMethodPaidAt = time.Date(2026, 11, 10, 0, 30, 0, 0, time.FixedZone("CET", 3600))

const paymentMethodChangedOn = "2026-11-09"

// mandateUpdatePaidAt is mandateUpdatePayment with the instant Mollie says it was paid.
func mandateUpdatePaidAt(orgID, paymentID, mandateID string) func(ctx context.Context, id string) (*mollie.Payment, error) {
	base := mandateUpdatePayment(orgID, paymentID, mandateID)
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p, err := base(ctx, id)
		if err == nil {
			paid := paymentMethodPaidAt
			p.PaidAt = &paid
		}
		return p, err
	}
}

// curePaymentPaidAt is curePayment with the instant Mollie says it was paid.
func curePaymentPaidAt(orgID, paymentID, mandateID string) func(ctx context.Context, id string) (*mollie.Payment, error) {
	base := curePayment(orgID, paymentID, mandateID, "24.20")
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p, err := base(ctx, id)
		if err == nil {
			paid := paymentMethodPaidAt
			p.PaidAt = &paid
		}
		return p, err
	}
}

// producedRecipients is the people a produced event names, sorted.
func producedRecipients(e iris.CreateEventRequest) []string {
	ids := []string{}
	for _, r := range e.Recipients {
		if r.SubjectType != "ciphera_user" {
			ids = append(ids, r.SubjectType+":"+r.SubjectRef)
			continue
		}
		ids = append(ids, r.SubjectRef)
	}
	sort.Strings(ids)
	return ids
}

// wantPaymentMethodEmail checks the one event a card change must have produced: the type, the workspace, exactly the
// owner-role member and the custom billing role's member by name (never the team fan-out), the payment's key, the
// billing page, and no detail but the UTC day.
func wantPaymentMethodEmail(t *testing.T, events []iris.CreateEventRequest, team paymentMethodTeam, paymentID string) {
	t.Helper()
	if len(events) != 1 {
		t.Fatalf("produced %d events, want 1: %+v", len(events), events)
	}
	e := events[0]
	want := []string{team.owner, team.manager}
	sort.Strings(want)
	if e.TypeKey != "billing_payment_method_updated" || e.Product != "pulse" || e.OrgID == nil || *e.OrgID != team.org || e.SiteID != nil {
		t.Errorf("event %+v: want billing_payment_method_updated from pulse for the workspace, no site", e)
	}
	if e.FanOutOrg || !reflect.DeepEqual(producedRecipients(e), want) {
		t.Errorf("recipients %v (fan out %v), want exactly the owner-role member and the billing-role member %v by name; never the admin %s, the member %s or the viewer %s",
			producedRecipients(e), e.FanOutOrg, want, team.admin, team.member, team.viewer)
	}
	if e.DedupKey == nil || *e.DedupKey != "billing_payment_method_updated:"+team.org+":"+paymentID {
		t.Errorf("dedup key %v, want one per Mollie payment", e.DedupKey)
	}
	if e.LinkURL == nil || *e.LinkURL != "/settings/organization/billing" || e.LinkLabelKey == nil || *e.LinkLabelKey != "view_billing" {
		t.Errorf("link %v, label %v, want the billing page and view_billing", e.LinkURL, e.LinkLabelKey)
	}
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil || !reflect.DeepEqual(payload, map[string]any{"changed_on": paymentMethodChangedOn}) {
		t.Errorf("payload %s (%v), want only the UTC day %s", e.Payload, err, paymentMethodChangedOn)
	}
}

// failBillingWrites makes every UPDATE of orgID's billing row fail until the returned function runs (or the test ends):
// the apply of a card change is then refused after the claim and the subscription move have both gone through.
func failBillingWrites(t *testing.T, db *database.Client, orgID string) (restore func()) {
	t.Helper()
	name := "pm_refuse_" + strings.ReplaceAll(orgID, "-", "")
	if _, err := db.DB().Exec(`CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'billing writes refused by the test'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`CREATE TRIGGER ` + name + ` BEFORE UPDATE ON organization_billing FOR EACH ROW
		WHEN (NEW.organization_id = '` + orgID + `') EXECUTE FUNCTION ` + name + `()`); err != nil {
		t.Fatal(err)
	}
	done := false
	restore = func() {
		if done {
			return
		}
		done = true
		_, _ = db.DB().Exec(`DROP TRIGGER IF EXISTS ` + name + ` ON organization_billing`)
		_, _ = db.DB().Exec(`DROP FUNCTION IF EXISTS ` + name + `()`)
	}
	t.Cleanup(restore)
	return restore
}

// storedMandate is the mandate the workspace's billing row holds.
func storedMandate(t *testing.T, db *database.Client, orgID string) string {
	t.Helper()
	ob, err := db.GetOrganizationBilling(context.Background(), orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	return ob.BillingMandateID
}

// TestBillingWebhookMandateUpdate_TellsEveryoneWhoCanManageBilling: a stored card change produces one email, to the
// people whose role grants billing.manage by name, with the payment's key, and a redelivery produces nothing more.
//
// MUST FAIL ON: the team fan-out (no recipients named), the admin, the member or the viewer named, the owner role or the
// custom role left out, no key per payment, a second email on the redelivery, a day taken outside UTC.
func TestBillingWebhookMandateUpdate_TellsEveryoneWhoCanManageBilling(t *testing.T) {
	db := webhookTestDB(t)
	stub := newPaymentMethodIris(t, db)
	team := seedPaymentMethodTeam(t, db, "mdt_old", true)
	paymentID := "tr_pm_changed_" + team.org
	mock := &mockMollie{getPayment: mandateUpdatePaidAt(team.org, paymentID, "mdt_new")}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("mandate update: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if got := storedMandate(t, db, team.org); got != "mdt_new" {
		t.Errorf("mandate = %q, want mdt_new", got)
	}
	wantPaymentMethodEmail(t, stub.produced(), team, paymentID)

	// A redelivery is a duplicate of a claimed event: 200, and the team is not told twice.
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d, want 200", w.Code)
	}
	if n := len(stub.produced()); n != 1 {
		t.Errorf("after a redelivery %d events were produced, want 1", n)
	}
}

// TestBillingWebhookMandateUpdate_OnlyAChangeIsTold: another card and the first method on a team that had none are
// announced; the same mandate again and a payment that carries no mandate at all are not. In every case the delivery is
// acknowledged through the ledger.
//
// MUST FAIL ON: the change check removed (an email for the same card, or for no mandate).
func TestBillingWebhookMandateUpdate_OnlyAChangeIsTold(t *testing.T) {
	db := webhookTestDB(t)
	for _, tc := range []struct {
		name, previous, next string
		told                 bool
	}{
		{"another_card", "mdt_old", "mdt_new", true},
		{"the_first_method", "", "mdt_new", true},
		{"the_same_mandate_again", "mdt_same", "mdt_same", false},
		{"no_mandate_from_mollie", "mdt_old", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newPaymentMethodIris(t, db)
			team := seedPaymentMethodTeam(t, db, tc.previous, true)
			paymentID := "tr_pm_" + tc.name + "_" + team.org
			billing.SetMollieClientForTest(&mockMollie{getPayment: mandateUpdatePaidAt(team.org, paymentID, tc.next)})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			if done, err := db.HasCompletedClaim(context.Background(), paymentID); err != nil || !done {
				t.Errorf("claim completed = %v (%v), want true", done, err)
			}
			if tc.told {
				wantPaymentMethodEmail(t, stub.produced(), team, paymentID)
			} else if got := stub.produced(); len(got) != 0 {
				t.Errorf("produced %+v, want nothing: the payment method did not change", got)
			}
		})
	}
}

// TestBillingWebhookMandateUpdate_NobodyManagesBillingTellsNobody: a team with no owner-role member and no role that grants
// billing.manage is told nothing, and nothing goes to the team fan-out in its place; the card is stored and the
// delivery acknowledged all the same.
//
// MUST FAIL ON: an empty recipient list reaching the chokepoint (the fan-out), the delivery failing for want of anyone to tell.
func TestBillingWebhookMandateUpdate_NobodyManagesBillingTellsNobody(t *testing.T) {
	db := webhookTestDB(t)
	stub := newPaymentMethodIris(t, db)
	team := seedPaymentMethodTeam(t, db, "mdt_old", false)
	paymentID := "tr_pm_nobody_" + team.org
	billing.SetMollieClientForTest(&mockMollie{getPayment: mandateUpdatePaidAt(team.org, paymentID, "mdt_new")})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if got := storedMandate(t, db, team.org); got != "mdt_new" {
		t.Errorf("mandate = %q, want mdt_new stored", got)
	}
	if done, err := db.HasCompletedClaim(context.Background(), paymentID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if got := stub.produced(); len(got) != 0 {
		t.Errorf("produced %+v for a team nobody on can manage billing, want nothing (and never the team fan-out)", got)
	}
}

// TestBillingWebhookMandateUpdate_FailedApplySendsNothing: a card change that is not stored tells nobody, whether the
// subscription could not be moved or the apply itself was refused, and the redelivery that does store it tells the team
// once.
//
// MUST FAIL ON: the email produced before the card is stored (after the claim, or between the subscription move and the apply).
func TestBillingWebhookMandateUpdate_FailedApplySendsNothing(t *testing.T) {
	db := webhookTestDB(t)
	for _, tc := range []string{"mollie_down", "apply_refused"} {
		t.Run(tc, func(t *testing.T) {
			stub := newPaymentMethodIris(t, db)
			team := seedPaymentMethodTeam(t, db, "mdt_old", true)
			paymentID := "tr_pm_fail_" + tc + "_" + team.org
			down := tc == "mollie_down"
			mock := &mockMollie{
				getPayment: mandateUpdatePaidAt(team.org, paymentID, "mdt_new"),
				setSubscriptionMandate: func(context.Context, string, string, string) error {
					if down {
						return errors.New("connection reset by peer")
					}
					return nil
				},
			}
			billing.SetMollieClientForTest(mock)
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			restore := func() { down = false }
			if tc == "apply_refused" {
				restore = failBillingWrites(t, db, team.org)
			}
			router := newWebhookRouter(db)

			if w := postWebhook(router, paymentID); w.Code != http.StatusInternalServerError {
				t.Fatalf("code = %d, want 500 (so Mollie redelivers)", w.Code)
			}
			if got := storedMandate(t, db, team.org); got != "mdt_old" {
				t.Errorf("mandate = %q, want mdt_old kept", got)
			}
			if got := stub.produced(); len(got) != 0 {
				t.Fatalf("produced %+v for a card that was not stored, want nothing", got)
			}

			restore()
			if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
				t.Fatalf("redelivery: code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			wantPaymentMethodEmail(t, stub.produced(), team, paymentID)
		})
	}
}

// TestBillingWebhookMandateUpdate_RefusedEmailKeepsTheDelivery: Iris refusing the event for good (a terminal 422, the
// shape of a producer bug) is logged and nothing more: the webhook still answers 200, the card stays stored and the
// claim stays done, so Mollie does not redeliver and the payment method page reads the change as stored.
//
// MUST FAIL ON: the produce error failing the webhook (a 500, or a failed claim).
func TestBillingWebhookMandateUpdate_RefusedEmailKeepsTheDelivery(t *testing.T) {
	db := webhookTestDB(t)
	stub := newPaymentMethodIris(t, db)
	stub.refuseFromNow()
	team := seedPaymentMethodTeam(t, db, "mdt_old", true)
	paymentID := "tr_pm_refused_" + team.org
	dedupKey := "billing_payment_method_updated:" + team.org + ":" + paymentID
	// A terminal refusal parks the request as a dead letter in the outbox, which the cleanup takes away.
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM iris_outbox WHERE dedup_key = $1`, dedupKey) })
	billing.SetMollieClientForTest(&mockMollie{getPayment: mandateUpdatePaidAt(team.org, paymentID, "mdt_new")})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200: a refused email must not fail the webhook (body %s)", w.Code, w.Body.String())
	}
	if n := len(stub.produced()); n != 1 {
		t.Errorf("Iris was asked %d times, want 1 (a terminal refusal is not retried)", n)
	}
	if got := storedMandate(t, db, team.org); got != "mdt_new" {
		t.Errorf("mandate = %q, want mdt_new stored", got)
	}
	if done, err := db.HasCompletedClaim(context.Background(), paymentID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true: the delivery must stay acknowledged", done, err)
	}
}

// TestBillingWebhookDunningCure_TellsEveryoneWhoCanManageBilling: the card change that also pays a past-due
// workspace's open amount is announced like any other, whether the cure took (the plan is back) or came too late (the
// money booked and nothing restored), and not when the method is the one on file or the apply is refused.
//
// MUST FAIL ON: the dunning-cure path producing nothing, an email on a cure that was not stored, the same card told again.
func TestBillingWebhookDunningCure_TellsEveryoneWhoCanManageBilling(t *testing.T) {
	db := webhookTestDB(t)
	pastDue := func(t *testing.T, org string) { markPastDue(t, db, org, 9*24*time.Hour) }
	// The dunning expiry ran first: the workspace is on the free plan with its subscription canceled.
	expired := func(t *testing.T, org string) {
		if _, err := db.DB().Exec(`UPDATE organization_billing
			SET subscription_status = 'canceled', plan_id = 'free', pageview_limit = 5000, payment_failed_at = NOW() - interval '15 days'
			WHERE organization_id = $1`, org); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, previous, next string
		setup                func(*testing.T, string)
		mollie               string // the subscription's status at Mollie
		refuseApply          bool
		told                 bool
	}{
		{"cured", "mdt_old", "mdt_cure", pastDue, "active", false, true},
		{"too_late_nothing_restored", "mdt_old", "mdt_cure", expired, "canceled", false, true},
		{"the_same_card", "mdt_cure", "mdt_cure", pastDue, "active", false, false},
		{"apply_refused", "mdt_old", "mdt_cure", pastDue, "active", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newPaymentMethodIris(t, db)
			team := seedPaymentMethodTeam(t, db, tc.previous, true)
			tc.setup(t, team.org)
			paymentID := "tr_pm_cure_" + tc.name + "_" + team.org
			next := billing.ChargeDateFromTime(time.Now().Add(21 * 24 * time.Hour))
			billing.SetMollieClientForTest(&mockMollie{
				getPayment: curePaymentPaidAt(team.org, paymentID, tc.next),
				getSubscription: func(_ context.Context, _, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: tc.mollie, NextChargeOn: next, AmountCents: 2420, Currency: "EUR"}, nil
				},
			})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			if tc.refuseApply {
				failBillingWrites(t, db, team.org)
			}

			w := postWebhook(newWebhookRouter(db), paymentID)
			if want := map[bool]int{false: http.StatusOK, true: http.StatusInternalServerError}[tc.refuseApply]; w.Code != want {
				t.Fatalf("code = %d, want %d (body %s)", w.Code, want, w.Body.String())
			}
			if tc.told {
				wantPaymentMethodEmail(t, stub.produced(), team, paymentID)
			} else if got := stub.produced(); len(got) != 0 {
				t.Errorf("produced %+v, want nothing", got)
			}
		})
	}
}
