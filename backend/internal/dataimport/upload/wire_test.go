package upload

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// 🔑 GATE 4, M2-q: NO RAW ROW CAN REACH PULSE. The batch types are walked from BatchRequest down,
// and every JSON field they declare must be on this allowlist — per type, exactly. A field that
// could carry an event (a timestamp finer than a day, a session, visit or visitor id, an address, a
// user agent, a title) is not on it, so adding one fails here, and the decoder refuses any field
// the types do not declare (TestDecodeStrictRefusesAnUndeclaredField).
//
// MUTATION CHECK: add `Timestamp *string `json:"timestamp"“ to DailyRow and this goes red twice
// (off the allowlist, and on the denylist).
func TestTheBatchCarriesNoFieldThatCouldHoldARawRow(t *testing.T) {
	allow := map[string][]string{
		"BatchRequest": {"fingerprint", "part", "rows", "step"},
		// * "events" is the AGGREGATE events table (PULSE-120 M12, §3.12m12b.3), allowed deliberately:
		// * one row per (day, the source's event name) with its count and its unique visitors — a
		// * per-day total like every other table here, never one visitor's event. Its row type below is
		// * held to the same denylist; a raw event (a timestamp, a session, a page, a property) still
		// * has no field to travel in.
		"BatchRows":      {"acquisition", "daily", "dimensions", "events", "monthly"},
		"DailyRow":       {"date", "pageviews", "src_bounces", "src_engagement_seconds", "visitors", "visits"},
		"MonthlyRow":     {"full_month", "month", "visitors"},
		"DimensionRow":   {"date", "dimension", "pageviews", "parent", "value", "visitors", "visits"},
		"AcquisitionRow": {"date", "pageviews", "referrer", "src_campaign", "src_channel_group", "src_medium", "src_source", "utm_campaign", "utm_medium", "utm_source", "visitors", "visits"},
		"EventRow":       {"count", "date", "source_name", "visitors"},
	}
	deny := regexp.MustCompile(`(?i)(session|visit_?id|visitor_?id|uuid|(^|_)ip($|_)|address|user_?agent|(^|_)ua($|_)|title|timestamp|(^|_)time($|_)|hour|minute|url|cookie|fingerprint_?id)`)

	seen := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seen[typ.Name()] {
			return
		}
		seen[typ.Name()] = true
		want, ok := allow[typ.Name()]
		if !ok {
			t.Errorf("%s is reachable from a batch but on no allowlist", typ.Name())
			return
		}
		var got []string
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				t.Errorf("%s.%s has no JSON name: every field of a batch type is part of the wire contract", typ.Name(), f.Name)
				continue
			}
			got = append(got, name)
			if deny.MatchString(name) {
				t.Errorf("%s.%s (%q) could carry a raw row's data", typ.Name(), f.Name, name)
			}
			if (name == "date" || name == "month") && f.Type.String() != "*string" {
				t.Errorf("%s.%s must be a day string (YYYY-MM-DD), not %s: nothing finer than a day", typ.Name(), name, f.Type)
			}
			walk(f.Type)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s declares %v, the allowlist says %v", typ.Name(), got, want)
		}
	}
	walk(reflect.TypeOf(BatchRequest{}))
	for name := range allow {
		if !seen[name] {
			t.Errorf("the allowlist names %s, which a batch no longer reaches", name)
		}
	}
	for _, probe := range []string{"session_id", "visitor_id", "timestamp", "user_agent", "ip", "title", "url"} {
		if !deny.MatchString(probe) {
			t.Fatalf("the denylist misses %q: the guard above could not fail", probe)
		}
	}
	for _, ok := range []string{"visitors", "visits", "pageviews", "date", "src_engagement_seconds"} {
		if deny.MatchString(ok) {
			t.Fatalf("the denylist catches the legitimate %q", ok)
		}
	}
}

func TestDecodeStrictRefusesAnUndeclaredField(t *testing.T) {
	var req BatchRequest
	if err := DecodeStrict(strings.NewReader(`{"step":0,"part":0,"fingerprint":"x","rows":{"daily":[{"date":"2025-01-01","visitors":1,"visits":1,"pageviews":1}]}}`), &req); err != nil {
		t.Fatalf("a valid batch: %v", err)
	}
	for name, body := range map[string]string{
		"a session id on a row":  `{"step":0,"part":0,"fingerprint":"x","rows":{"daily":[{"date":"2025-01-01","session_id":"s"}]}}`,
		"a timestamp at the top": `{"step":0,"part":0,"fingerprint":"x","timestamp":"2025-01-01T10:00:00Z"}`,
		// * "events" is the aggregate events table since M12 (declared, so it decodes); an undeclared
		// * table name still does not.
		"a raw table":          `{"step":0,"part":0,"fingerprint":"x","rows":{"raw_events":[]}}`,
		"a raw event's fields": `{"step":0,"part":0,"fingerprint":"x","rows":{"events":[{"date":"2025-01-01","source_name":"Signup","count":1,"session_id":"s"}]}}`,
		"a Pulse name":         `{"step":0,"part":0,"fingerprint":"x","rows":{"events":[{"date":"2025-01-01","source_name":"Signup","name":"signup","count":1}]}}`,
		"a fraction":           `{"step":0.5,"part":0,"fingerprint":"x"}`,
		"a string count":       `{"step":0,"part":0,"fingerprint":"x","rows":{"daily":[{"visitors":"1"}]}}`,
		"trailing data":        `{"step":0,"part":0,"fingerprint":"x"} {"step":1}`,
		"not JSON":             `step=0`,
	} {
		var req BatchRequest
		if err := DecodeStrict(strings.NewReader(body), &req); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	// * The body cap's error comes back as itself, for the 413.
	w := httptest.NewRecorder()
	body := http.MaxBytesReader(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"step":`+strings.Repeat(" ", 100)+`0}`)).Body, 16)
	var mbe *http.MaxBytesError
	if err := DecodeStrict(body, &req); !errors.As(err, &mbe) {
		t.Fatalf("an over-cap body must surface *http.MaxBytesError, got %v", err)
	}
}
