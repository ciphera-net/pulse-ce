//go:build !community

package database

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ProduceRequestedEvent (the setup link a person asks for on a phone): one named person, never the team, never a spool.
// These run in the `unit` step: they need no database, only a stub Iris. A Client with no database is the proof that no
// outbox row is ever written: spooling would reach for one.

type requestedStub struct {
	mu     sync.Mutex
	bodies []iris.CreateEventRequest
	answer func(w http.ResponseWriter)
}

func (s *requestedStub) calls() []iris.CreateEventRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]iris.CreateEventRequest(nil), s.bodies...)
}

func requestedClient(t *testing.T, answer func(w http.ResponseWriter)) (*Client, *requestedStub) {
	t.Helper()
	stub := &requestedStub{answer: answer}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got iris.CreateEventRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("stub iris could not decode the produce body: %v", err)
		}
		stub.mu.Lock()
		stub.bodies = append(stub.bodies, got)
		stub.mu.Unlock()
		stub.answer(w)
	}))
	t.Cleanup(srv.Close)
	c := &Client{}
	c.SetIrisProducer(iris.New(srv.URL, "secret"))
	return c, stub
}

func created(w http.ResponseWriter) {
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(iris.CreateEventResponse{EventID: "ev-1", RecipientsResolved: 1, ReceiptsCreated: 1})
}

func setupLinkPayload(t *testing.T) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(notifications.IdentitySetupLinkPayload{Domain: "example.com", Platform: "Next.js"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var requestedPerson = iris.Subject{SubjectType: iris.SubjectTypeUser, SubjectRef: "11111111-1111-4111-8111-111111111111"}

// TestProduceRequestedEventAddressesThePersonOnly: the request names the one person, files the event under the team and
// the site, carries the link and the payload as given, and carries a dedup key minted before the first attempt.
func TestProduceRequestedEventAddressesThePersonOnly(t *testing.T) {
	c, stub := requestedClient(t, created)
	site := "22222222-2222-4222-8222-222222222222"
	id, err := c.ProduceRequestedEvent(context.Background(), "org-1", notifications.IdentitySetupLink, setupLinkPayload(t),
		"https://pulse.example/sites/"+site, iris.ProduceOpts{SiteID: &site, Recipients: []iris.Subject{requestedPerson}})
	if err != nil || id != "ev-1" {
		t.Fatalf("ProduceRequestedEvent = %q, %v; want ev-1, nil", id, err)
	}
	calls := stub.calls()
	if len(calls) != 1 {
		t.Fatalf("%d produce calls, want 1", len(calls))
	}
	req := calls[0]
	if req.FanOutOrg || len(req.Recipients) != 1 || req.Recipients[0] != requestedPerson {
		t.Errorf("audience fan_out_org=%v recipients=%v, want exactly %v", req.FanOutOrg, req.Recipients, requestedPerson)
	}
	if req.TypeKey != "identity_setup_link" || req.Product != "pulse" {
		t.Errorf("type %q product %q", req.TypeKey, req.Product)
	}
	if req.OrgID == nil || *req.OrgID != "org-1" || req.SiteID == nil || *req.SiteID != site {
		t.Errorf("org_id %v site_id %v, want org-1 and %s", req.OrgID, req.SiteID, site)
	}
	if req.LinkURL == nil || *req.LinkURL != "https://pulse.example/sites/"+site {
		t.Errorf("link_url %v", req.LinkURL)
	}
	if string(req.Payload) != `{"domain":"example.com","platform":"Next.js"}` {
		t.Errorf("payload %s", req.Payload)
	}
	if req.DedupKey == nil || *req.DedupKey == "" {
		t.Error("no dedup key: an in-line retry could send twice")
	}
}

// TestProduceRequestedEventNeverFansOutOrValidatesLate: no recipients, or a payload the registry refuses, reach Iris not
// at all.
func TestProduceRequestedEventNeverFansOutOrValidatesLate(t *testing.T) {
	c, stub := requestedClient(t, created)
	if _, err := c.ProduceRequestedEvent(context.Background(), "org-1", notifications.IdentitySetupLink, setupLinkPayload(t),
		"https://pulse.example/sites/x", iris.ProduceOpts{}); !errors.Is(err, ErrRequestedEventNoRecipients) {
		t.Errorf("no recipients: err %v, want ErrRequestedEventNoRecipients", err)
	}
	if _, err := c.ProduceRequestedEvent(context.Background(), "org-1", notifications.IdentitySetupLink,
		json.RawMessage(`{"domain":"example.com","team":"Northwind Studio"}`), "https://pulse.example/sites/x",
		iris.ProduceOpts{Recipients: []iris.Subject{requestedPerson}}); err == nil {
		t.Error("a payload with a key Iris does not know was produced")
	}
	if n := len(stub.calls()); n != 0 {
		t.Errorf("%d request(s) reached Iris; want none", n)
	}
}

// TestProduceRequestedEventAnswersAFailureAndNeverSpools: a transient failure is retried in line with the SAME dedup key
// and then returned as an error (a Client with no database would panic on a spool, so returning at all proves none was
// tried); a terminal refusal is returned after one attempt.
func TestProduceRequestedEventAnswersAFailureAndNeverSpools(t *testing.T) {
	down, stub := requestedClient(t, func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
	if _, err := down.ProduceRequestedEvent(context.Background(), "org-1", notifications.IdentitySetupLink,
		setupLinkPayload(t), "https://pulse.example/sites/x", iris.ProduceOpts{Recipients: []iris.Subject{requestedPerson}}); !errors.Is(err, iris.ErrUnavailable) {
		t.Errorf("Iris down: err %v, want iris.ErrUnavailable", err)
	}
	calls := stub.calls()
	if len(calls) != 2 || calls[0].DedupKey == nil || calls[1].DedupKey == nil || *calls[0].DedupKey != *calls[1].DedupKey {
		t.Errorf("%d attempts; want 2 with one dedup key", len(calls))
	}

	refused, stub := requestedClient(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(iris.ErrorBody{Error: iris.ErrorDetail{Code: "payload_invalid", Message: "no", Terminal: true}})
	})
	_, err := refused.ProduceRequestedEvent(context.Background(), "org-1", notifications.IdentitySetupLink,
		setupLinkPayload(t), "https://pulse.example/sites/x", iris.ProduceOpts{Recipients: []iris.Subject{requestedPerson}})
	var apiErr *iris.APIError
	if !errors.As(err, &apiErr) || !apiErr.Terminal() {
		t.Errorf("terminal refusal: err %v, want the typed terminal error", err)
	}
	if n := len(stub.calls()); n != 1 {
		t.Errorf("%d attempts after a terminal refusal; want 1", n)
	}
}

// TestProduceRequestedEventDuplicateIsSuccess: Iris answering duplicate (an earlier attempt landed) is the event held.
func TestProduceRequestedEventDuplicateIsSuccess(t *testing.T) {
	c, _ := requestedClient(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(iris.CreateEventResponse{EventID: "ev-0", Duplicate: true})
	})
	id, err := c.ProduceRequestedEvent(context.Background(), "org-1", notifications.IdentitySetupLink, setupLinkPayload(t),
		"https://pulse.example/sites/x", iris.ProduceOpts{Recipients: []iris.Subject{requestedPerson}})
	if err != nil || id != "ev-0" {
		t.Errorf("duplicate: %q, %v; want ev-0, nil", id, err)
	}
}
