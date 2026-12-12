package notifications

import (
	"encoding/json"
	"testing"
	"time"
)

// The Warden broadcast has never once worked. Warden marshals gin.H{"title",
// "body"} and ValidatePayload rejected it with `json: unknown field "body"`,
// while the handler still answered 201 and the console showed a green toast.
//
// These tests pin the wire Warden actually speaks. The first one is the whole
// bug, stated as an assertion.

// exactly what Warden puts on the wire — built the same way it builds it, since
// key ORDER is what produced `unknown field "body"` rather than "title".
func wardenBody(t *testing.T, extra map[string]any) []byte {
	t.Helper()
	m := map[string]any{"title": "Scheduled API deprecation", "body": "The v0 export endpoint retires on 1 October."}
	for k, v := range extra {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func TestValidatePayload_AcceptsWhatWardenSends(t *testing.T) {
	for _, typ := range []NotificationType{SystemAnnouncement, SystemMaintenance} {
		t.Run(string(typ), func(t *testing.T) {
			if err := ValidatePayload(typ, wardenBody(t, nil)); err != nil {
				t.Fatalf("ValidatePayload(%s, {title,body}) = %v, want nil — this is the exact body Warden posts", typ, err)
			}
		})
	}
}

// 🔴 The regression guard for the pointer types. With `time.Time` +
// `omitempty` the zero value re-encodes as "0001-01-01T00:00:00Z" (omitempty
// does not apply to structs), so ValidatePayload's field-COUNT check sees 4
// fields out against 2 in and rejects with "payload missing required fields" —
// a different error on the same dead path. Anyone "simplifying" the pointers
// away breaks the broadcast again, silently, and this is what stops them.
func TestSystemMaintenance_WindowIsOptional(t *testing.T) {
	if err := ValidatePayload(SystemMaintenance, wardenBody(t, nil)); err != nil {
		t.Fatalf("maintenance without a window = %v, want nil (are StartsAt/EndsAt still *time.Time?)", err)
	}

	// And a payload that DOES carry a window still validates.
	start := time.Date(2026, 4, 20, 2, 0, 0, 0, time.UTC).Format(time.RFC3339)
	end := time.Date(2026, 4, 20, 4, 0, 0, 0, time.UTC).Format(time.RFC3339)
	full := wardenBody(t, map[string]any{"starts_at": start, "ends_at": end})
	if err := ValidatePayload(SystemMaintenance, full); err != nil {
		t.Fatalf("maintenance with a window = %v, want nil", err)
	}
}

// The content must survive the round trip, or the renderer has nothing to draw.
func TestSystemAnnouncement_ContentRoundTrips(t *testing.T) {
	raw := wardenBody(t, nil)
	var p SystemAnnouncementPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if p.Title == "" || p.Body == "" {
		t.Fatalf("title/body did not survive decoding: %+v", p)
	}
}

// The old shape must NOT quietly keep working — otherwise a stale caller sends
// announcement_id, validates fine, and produces a contentless notification
// again. DisallowUnknownFields gives us this for free; the test says so out loud.
func TestValidatePayload_RejectsTheOldAnnouncementIDShape(t *testing.T) {
	if err := ValidatePayload(SystemAnnouncement, []byte(`{"announcement_id":"ann-10"}`)); err == nil {
		t.Fatal("the retired announcement_id shape still validates — a stale caller would silently produce a contentless announcement")
	}
}
