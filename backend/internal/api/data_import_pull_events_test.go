package api

// Matomo's events preview and the confirm's event map through the routes (PULSE-120 M12; design
// §3.12m12b.5), against a real Postgres and the scripted adapter. The real adapter's Events.getName
// reads are internal/dataimport/source/matomo's to prove.

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// scriptedEvents is what the scripted Matomo's ListEventNames answers, and the range it was asked.
var scriptedEvents = struct {
	events []dataimport.EventCount
	err    error
	from   string
	to     string
}{}

func (s *scriptedMatomo) ListEventNames(_ context.Context, job dataimport.Job, from, through string) ([]dataimport.EventCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scriptedEvents.from, scriptedEvents.to = from, through
	if job.PropertyID == "" || string(job.Credential) == "" {
		return nil, fmt.Errorf("the preview was not handed the property and the stored token")
	}
	return append([]dataimport.EventCount(nil), scriptedEvents.events...), scriptedEvents.err
}

// 🔑 §3.12m12b.5: the preview lists the property's event names over the range the plan will cover,
// most counted first, with confirm's guards and errors; confirm takes an optional event_map, validated
// like an upload's (400 invalid_event_map, nothing stored), stored as flags.event_map, and the status
// object's upload.events follows it.
func TestDataImportMatomoEventsPreviewAndConfirmMap(t *testing.T) {
	f := newPullFixture(t)
	scriptedEvents.events = []dataimport.EventCount{{SourceName: "Download", Count: 3}, {SourceName: "Signup", Count: 90},
		{SourceName: "Outbound Link: Click", Count: 90}, {SourceName: "Newsletter", Count: 12}}
	t.Cleanup(func() { scriptedEvents.events, scriptedEvents.err = nil, nil })

	_, body := f.connect(t, map[string]any{"base_url": "https://m.example.test", "token": "the-token"})
	id := body["id"].(string)
	preview := f.path("/" + id + "/events-preview")

	if w := send(f.asMember, http.MethodPost, preview, map[string]any{"property_id": "1"}); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage previewed: %d", w.Code)
	}
	for _, bad := range []any{map[string]any{}, map[string]any{"property_id": "1", "extra": true}} {
		if w := send(f.asAdmin, http.MethodPost, preview, bad); w.Code != http.StatusBadRequest || uploadBody(t, w)["code"] != "invalid_request" {
			t.Errorf("%v = %d %s", bad, w.Code, w.Body.String())
		}
	}
	w := send(f.asAdmin, http.MethodPost, preview, map[string]any{"property_id": "99"})
	if b := uploadBody(t, w); w.Code != http.StatusUnprocessableEntity || b["code"] != "property_not_found" {
		t.Fatalf("an unknown property = %d %v", w.Code, b)
	}
	w = send(f.asAdmin, http.MethodPost, preview, map[string]any{"property_id": "1"})
	b := uploadBody(t, w)
	if w.Code != http.StatusOK || fmt.Sprint(b["events"]) != "[map[count:90 source_name:Outbound Link: Click] map[count:90 source_name:Signup] "+
		"map[count:12 source_name:Newsletter] map[count:3 source_name:Download]]" {
		t.Fatalf("preview = %d %v", w.Code, b)
	}
	if scriptedEvents.from != ago(40) || scriptedEvents.to != ago(2) {
		t.Fatalf("the preview read %s..%s, want the plan's range %s..%s", scriptedEvents.from, scriptedEvents.to, ago(40), ago(2))
	}
	if st := uploadBody(t, send(f.asMember, http.MethodGet, f.path("/"+id), nil)); st["status"] != "awaiting_property" {
		t.Fatalf("a preview moved the import: %v", st)
	}

	// * The map is validated as an upload's: a bad one is refused and stores nothing.
	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1",
		"event_map": map[string]any{"Signup": "Sign up"}})
	if b = uploadBody(t, w); w.Code != http.StatusBadRequest || b["code"] != "invalid_event_map" {
		t.Fatalf("a bad map = %d %v", w.Code, b)
	}
	if st := uploadBody(t, send(f.asMember, http.MethodGet, f.path("/"+id), nil)); st["status"] != "awaiting_property" {
		t.Fatalf("a refused confirm moved the import: %v", st)
	}
	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1",
		"event_map": map[string]any{"Signup": "signup", "Outbound Link: Click": "outbound_link", "Download": nil}})
	if b = uploadBody(t, w); w.Code != http.StatusOK || b["status"] != "pending" || fmt.Sprint(b["upload"]) != "map[events:true]" {
		t.Fatalf("confirm with a map = %d %v", w.Code, b)
	}
	var stored string
	if err := f.db.DB().QueryRow(`SELECT flags -> 'event_map' FROM data_imports WHERE id = $1`, id).Scan(&stored); err != nil ||
		stored != `{"Signup": "signup", "Download": null, "Outbound Link: Click": "outbound_link"}` {
		t.Fatalf("flags.event_map = %s (%v)", stored, err)
	}
	// * Confirmed: the preview is no longer available, as confirm is not.
	w = send(f.asAdmin, http.MethodPost, preview, map[string]any{"property_id": "1"})
	if b = uploadBody(t, w); w.Code != http.StatusConflict || b["code"] != "import_not_active" {
		t.Fatalf("a preview after confirm = %d %v", w.Code, b)
	}
}

// A confirm with no event_map reads no events, as every pre-M12 confirm did: nothing is stored under
// flags.event_map and the status object says upload.events = false. The preview fails as confirm
// fails when the planner refuses.
func TestDataImportMatomoConfirmWithoutAMapReadsNoEvents(t *testing.T) {
	f := newPullFixture(t)
	_, body := f.connect(t, map[string]any{"base_url": "https://m.example.test", "token": "the-token"})
	id := body["id"].(string)

	f.adapter.plan = func(dataimport.PlanRequest) (*dataimport.Plan, error) {
		return nil, dataimport.Terminal(dataimport.CodeNoDataInRange, fmt.Errorf("x"))
	}
	w := send(f.asAdmin, http.MethodPost, f.path("/"+id+"/events-preview"), map[string]any{"property_id": "1"})
	if b := uploadBody(t, w); w.Code != http.StatusUnprocessableEntity || b["code"] != "no_data_in_range" {
		t.Fatalf("a preview the planner refuses = %d %v", w.Code, b)
	}
	f.adapter.plan = nil

	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"})
	if b := uploadBody(t, w); w.Code != http.StatusOK || fmt.Sprint(b["upload"]) != "map[events:false]" {
		t.Fatalf("confirm = %d %v", w.Code, b)
	}
	var has bool
	if err := f.db.DB().QueryRow(`SELECT flags ? 'event_map' FROM data_imports WHERE id = $1`, id).Scan(&has); err != nil || has {
		t.Fatalf("a confirm with no map stored one (%v, %v)", has, err)
	}
}
