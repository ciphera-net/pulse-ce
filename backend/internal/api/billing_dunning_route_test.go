//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/relay"
)

// The dunning email through Dittofeed (plan "The four direct billing emails through Dittofeed", 09-11-2026): the ask
// a failed payment makes, and the routed sender that sends the email when its journey hands it back.

type recordingRouter struct {
	answer bool
	asks   []string
}

func (r *recordingRouter) RouteSend(_ context.Context, key notifications.NotificationType, orgID, messageID string, request json.RawMessage) bool {
	r.asks = append(r.asks, strings.Join([]string{string(key), orgID, messageID, string(request)}, " | "))
	return r.answer
}

// 🔴 The dunning email is asked under its own send key and the payment, so the one failed payment the webhook claim
// lets through routes one email; the request carries the amount and the kind of payment, and no address.
func TestRouteDunningEmail_AsksUnderThePayment(t *testing.T) {
	r := &recordingRouter{}
	if routeDunningEmail(context.Background(), r, "org-1", "tr_9", 847, dunningKindRenewal) {
		t.Fatal("routed: answered send now, so the webhook would send it AND its journey would")
	}
	want := `billing_payment_failed_email | org-1 | billing_payment_failed_email:org-1:tr_9 | {"amount_cents":847,"kind":"renewal"}`
	if len(r.asks) != 1 || r.asks[0] != want {
		t.Errorf("asks %q, want [%q]", r.asks, want)
	}
	r.answer = true
	if !routeDunningEmail(context.Background(), r, "org-1", "tr_9", 847, dunningKindUpgrade) {
		t.Error("not routed: answered wait, so nothing would send it")
	}
	if want := `{"amount_cents":847,"kind":"upgrade"}`; !strings.HasSuffix(r.asks[1], want) {
		t.Errorf("the upgrade's ask %q, want it to carry %s", r.asks[1], want)
	}
}

// ownersByOrg names each team's owner the way database.Client.GetTeamOwner does: a team missing from the map does not
// exist (ErrNoSuchWorkspace), a nil entry has no owner. err, when set, fails every read. billing is each team's billing
// row (none: nil, as database.Client answers for a team with no row), billingErr fails every read of it.
type ownersByOrg struct {
	owners     map[string]*database.TeamOwner
	err        error
	billing    map[string]*database.OrganizationBilling
	billingErr error
}

func (o ownersByOrg) GetOrganizationBilling(_ context.Context, orgID string) (*database.OrganizationBilling, error) {
	if o.billingErr != nil {
		return nil, o.billingErr
	}
	ob, ok := o.billing[orgID]
	if !ok {
		return nil, nil
	}
	row := *ob
	return &row, nil
}

func (o ownersByOrg) GetTeamOwner(_ context.Context, orgID string) (*database.TeamOwner, error) {
	if o.err != nil {
		return nil, o.err
	}
	owner, ok := o.owners[orgID]
	if !ok {
		return nil, database.ErrNoSuchWorkspace
	}
	return owner, nil
}

// dunningOutcome reads one cell of the dunning email counter.
func dunningOutcome(outcome string) float64 {
	return testutil.ToFloat64(metrics.BillingDunningEmails.WithLabelValues(outcome))
}

// recordingIris records every request's path and body and answers with status/body.
func recordingIris(t *testing.T, status int, body string) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		reqs = append(reqs, recordedRequest{path: r.URL.Path, body: b})
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), reqs...)
	}
}

type recordedRequest struct {
	path string
	body map[string]any
}

// 🔴 The routed sender sends the dunning email to the TEAM'S OWNER, BY USER ID (ruling R141, 07-12-2026), as the
// team is when the journey hands it back: Iris's /v1/notify naming the owner's user id, on the dunning template with
// the amount, and no address of any kind. A request it cannot read is an error and sends nothing.
//
// MUST FAIL ON: a send to /v1/send or to an address, another user id, another template, a missing or wrong amount, or
// a count that does not move.
func TestRoutedDunningEmailSender_SendsTheHandedBackEmail(t *testing.T) {
	const owner = "5b3f2c10-7a4e-4c1d-8e2f-9a0b1c2d3e4f"
	srv, requests := recordingIris(t, http.StatusOK, `{"status":"sent"}`)
	send := RoutedDunningEmailSender(ownersByOrg{owners: map[string]*database.TeamOwner{
		"org-1": {UserID: owner, Owners: 1},
	}}, relay.New(srv.URL, "k", nil), "https://pulse.test")
	ctx := context.Background()
	before := dunningOutcome("sent")

	m := &database.DittofeedMessage{MessageID: "billing_payment_failed_email:org-1:tr_9", OrgID: "org-1",
		TypeKey: string(database.SendPaymentFailedEmail), Request: json.RawMessage(`{"amount_cents":847}`)}
	if err := send(ctx, m); err != nil {
		t.Fatalf("send: %v", err)
	}
	reqs := requests()
	if len(reqs) != 1 {
		t.Fatalf("%d sends, want 1", len(reqs))
	}
	b := reqs[0].body
	data, _ := b["data"].(map[string]any)
	if reqs[0].path != "/v1/notify" || b["user_id"] != owner || b["template"] != relay.TemplatePaymentFailed ||
		data["amount"] != "€8.47" || data["update_url"] != "https://pulse.test/settings/organization/billing" {
		t.Errorf("sent %s %v", reqs[0].path, b)
	}
	if _, present := b["email"]; present {
		t.Errorf("the request names an address (%v); the email goes by user id only", b["email"])
	}
	if d := dunningOutcome("sent") - before; d != 1 {
		t.Errorf("dunning emails sent moved by %v, want 1", d)
	}

	bad := &database.DittofeedMessage{MessageID: "billing_payment_failed_email:org-1:tr_2", OrgID: "org-1", Request: json.RawMessage(`not json`)}
	if err := send(ctx, bad); err == nil {
		t.Errorf("%s: no error, want one", bad.MessageID)
	}
	if n := len(requests()); n != 1 {
		t.Errorf("%d sends after the unreadable request, want still 1", n)
	}
}

// A team with no owner, or gone since the payment, sends nothing to anybody and is counted; so is a failed read of the
// owner (as a failure: there is no retry for a dunning email), and an owner Iris holds no address for (a state, not a
// failed delivery). None of them falls back to an address: Pulse holds none for this email.
//
// MUST FAIL ON: a send to anybody when there is no owner, a missing or wrong count, or an error handed back to the
// message path for an outcome the dunning counter already records.
func TestRoutedDunningEmailSender_WhenThereIsNoOwnerToSendTo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		owners  ownersByOrg
		status  int
		body    string
		outcome string
		sends   int
	}{
		{"the team has no owner", ownersByOrg{owners: map[string]*database.TeamOwner{"org-1": nil}}, http.StatusOK, `{"status":"sent"}`, dunningSkippedNoOwner, 0},
		{"the team is gone", ownersByOrg{owners: map[string]*database.TeamOwner{}}, http.StatusOK, `{"status":"sent"}`, dunningSkippedNoOwner, 0},
		{"the owner cannot be read", ownersByOrg{err: errors.New("connection refused")}, http.StatusOK, `{"status":"sent"}`, "failed", 0},
		{"Iris holds no address for the owner", ownersByOrg{owners: map[string]*database.TeamOwner{"org-1": {UserID: "u-1", Owners: 1}}},
			http.StatusNotFound, `{"error":"user not found"}`, dunningSkippedRecipientUnknown, 1},
		{"Iris fails", ownersByOrg{owners: map[string]*database.TeamOwner{"org-1": {UserID: "u-1", Owners: 1}}},
			http.StatusInternalServerError, `{"error":"internal error"}`, "failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, requests := recordingIris(t, tc.status, tc.body)
			send := RoutedDunningEmailSender(tc.owners, relay.New(srv.URL, "k", nil), "https://pulse.test")
			before, sentBefore := dunningOutcome(tc.outcome), dunningOutcome("sent")
			m := &database.DittofeedMessage{MessageID: "billing_payment_failed_email:org-1:tr_3", OrgID: "org-1",
				TypeKey: string(database.SendPaymentFailedEmail), Request: json.RawMessage(`{"amount_cents":100}`)}
			if err := send(context.Background(), m); err != nil {
				t.Errorf("send: %v, want nil: the dunning counter records this outcome", err)
			}
			if n := len(requests()); n != tc.sends {
				t.Errorf("%d requests to Iris, want %d", n, tc.sends)
			}
			if d := dunningOutcome(tc.outcome) - before; d != 1 {
				t.Errorf("%s moved by %v, want 1", tc.outcome, d)
			}
			if d := dunningOutcome("sent") - sentBefore; d != 0 {
				t.Errorf("sent moved by %v, want 0", d)
			}
		})
	}
}
