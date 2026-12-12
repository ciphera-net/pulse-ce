//go:build !community

package database

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The chokepoint's Dittofeed branch, the parts that need no database (they run in the `unit` step, with a stub
// Iris): a type that is not routed now goes to Iris as before, and a routed message's stored request is produced
// exactly as its producer built it. The routed branch itself writes Postgres: TestDittofeedChokepointRoutes.

type fakeRouter struct{ wave, route bool }

func (f fakeRouter) HasWave(notifications.NotificationType) bool           { return f.wave }
func (f fakeRouter) RouteViaDittofeed(notifications.NotificationType) bool { return f.route }

func TestChokepointProducesToIrisWhenATypeIsNotRouted(t *testing.T) {
	for name, r := range map[string]DittofeedRouter{
		"no router (no Dittofeed)":       nil,
		"a moved type, its wave not out": fakeRouter{wave: true},
		"a type that never moves":        fakeRouter{},
	} {
		c, last := produceCapture(t)
		c.SetDittofeedRouter(r)
		if _, _, err := c.CreateAndFanoutEvent(context.Background(), "org-1", notifications.SiteAdded, sitePayload(t), nil, nil,
			iris.ProduceOpts{DedupKey: "k1"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if req := last(); req == nil || req.DedupKey == nil || *req.DedupKey != "k1" {
			t.Errorf("%s: Iris got %+v, want the produce with dedup key k1", name, req)
		}
	}
}

// 🔴 What the producer built is what Iris gets: payload, link, label, recipients, site and dedup key, untouched by the
// detour through Dittofeed.
func TestProduceRoutedMessageIsTheProducersRequest(t *testing.T) {
	c, last := produceCapture(t)
	org, site, link, label := "org-1", "site-1", "/sites/site-1/settings?tab=import", "view_import"
	dedup := "site_import_completed:imp-1"
	built := iris.CreateEventRequest{
		TypeKey: string(notifications.SiteImportCompleted), Product: "pulse", OrgID: &org, SiteID: &site,
		Payload: json.RawMessage(`{"domain":"example.com","source":"ga4"}`), LinkURL: &link, LinkLabelKey: &label,
		DedupKey: &dedup, Recipients: []iris.Subject{{SubjectType: "ciphera_user", SubjectRef: "user-1"}},
	}
	raw, err := json.Marshal(built)
	if err != nil {
		t.Fatal(err)
	}
	m := &DittofeedMessage{MessageID: dedup, TypeKey: built.TypeKey, OrgID: org, Request: raw}
	if err := c.ProduceRoutedMessage(context.Background(), m); err != nil {
		t.Fatalf("ProduceRoutedMessage: %v", err)
	}
	got := last()
	if got == nil {
		t.Fatal("nothing reached Iris")
	}
	gotRaw, _ := json.Marshal(got)
	if string(gotRaw) != string(raw) {
		t.Errorf("Iris got\n  %s\nwant the producer's request\n  %s", gotRaw, raw)
	}
	// * A stored request under another key is refused: its dedup key is what makes it exactly-once.
	other := *m
	other.MessageID = "another-key"
	if err := c.ProduceRoutedMessage(context.Background(), &other); err == nil {
		t.Error("a request stored under another dedup key was produced")
	}
}
