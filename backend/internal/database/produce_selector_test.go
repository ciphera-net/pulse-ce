//go:build !community

package database

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// Iris accepts exactly one audience selector and 400s on both or on neither
// (`malformed_request`). The chokepoint is the only place that choice is made,
// and nothing pinned it until the lifecycle nudge needed the other branch —
// so its own producer's design ("addressed to the owner") and its behaviour
// (fan out to everyone) had silently disagreed.
//
// These run in the `unit` step: they need no database, only a stub Iris.
func produceCapture(t *testing.T) (*Client, func() *iris.CreateEventRequest) {
	t.Helper()
	var last *iris.CreateEventRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got iris.CreateEventRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("stub iris could not decode the produce body: %v", err)
		}
		last = &got
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(iris.CreateEventResponse{EventID: "e1", ReceiptsCreated: 1})
	}))
	t.Cleanup(srv.Close)

	c := &Client{}
	c.SetIrisProducer(iris.New(srv.URL, "secret"))
	return c, func() *iris.CreateEventRequest { return last }
}

func sitePayload(t *testing.T) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(notifications.SiteAddedPayload{SiteID: "11111111-1111-1111-1111-111111111111"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// The default, and what every producer before the lifecycle nudge relies on.
func TestProduceFansOutToTheOrgWhenNoRecipientsAreNamed(t *testing.T) {
	c, last := produceCapture(t)
	if _, _, err := c.CreateAndFanoutEvent(context.Background(), "org-1",
		notifications.SiteAdded, sitePayload(t), nil, nil,
		iris.ProduceOpts{DedupKey: "k1"}); err != nil {
		t.Fatalf("CreateAndFanoutEvent: %v", err)
	}
	req := last()
	if req == nil {
		t.Fatal("nothing reached Iris")
	}
	if !req.FanOutOrg {
		t.Error("fan_out_org is false with no recipients named — the event would reach nobody")
	}
	if len(req.Recipients) != 0 {
		t.Errorf("recipients sent alongside the fan-out: %v — Iris 400s on both selectors", req.Recipients)
	}
}

// The branch the lifecycle nudge needs: one named person, and NO fan-out
// riding along with them.
func TestProduceAddressesNamedRecipientsInsteadOfTheOrg(t *testing.T) {
	c, last := produceCapture(t)
	owner := iris.Subject{SubjectType: "ciphera_user", SubjectRef: "user-42"}
	if _, _, err := c.CreateAndFanoutEvent(context.Background(), "org-1",
		notifications.SiteAdded, sitePayload(t), nil, nil,
		iris.ProduceOpts{DedupKey: "k2", Recipients: []iris.Subject{owner}}); err != nil {
		t.Fatalf("CreateAndFanoutEvent: %v", err)
	}
	req := last()
	if req == nil {
		t.Fatal("nothing reached Iris")
	}
	if req.FanOutOrg {
		t.Error("fan_out_org is true alongside named recipients — Iris rejects a request carrying both")
	}
	if len(req.Recipients) != 1 || req.Recipients[0] != owner {
		t.Errorf("recipients = %v, want exactly %v", req.Recipients, owner)
	}
	// The org id still rides along: it is what files the event under the
	// workspace, independently of who is told about it.
	if req.OrgID == nil || *req.OrgID != "org-1" {
		t.Errorf("org_id = %v, want org-1 — a named audience must not un-file the event", req.OrgID)
	}
}
