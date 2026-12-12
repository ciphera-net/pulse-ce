package upload

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// * Imported events (PULSE-120 M12; design §3.12m12b, the build contract): the create request's
// * event_map, the batch's `events` table and the pipeline's events stage.

func mapOf(pairs ...string) map[string]*string {
	m := map[string]*string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "\x00" {
			m[pairs[i]] = nil
			continue
		}
		m[pairs[i]] = str(pairs[i+1])
	}
	return m
}

// §3.12m12b.2: keys non-empty after cleaning, at most 200 characters, at most 10,000 entries; each
// value null or a name ImportTarget accepts. Any failure is 400 invalid_event_map.
//
// MUTATION CHECK: skip the eventname.ImportTarget call in ValidateEventMap and this goes red on every
// bad value.
func TestValidateEventMap(t *testing.T) {
	good := mapOf("Outbound Link: Click", "outbound_link", "File Download", "file_download", "404", "404",
		"Signup", "signup", "Signup (mobile)", "signup", "page_view", "\x00", strings.Repeat("é", 200), "long_one")
	m, r := ValidateEventMap(good)
	if r != nil || len(m) != 7 || *m["Signup (mobile)"] != "signup" || m["page_view"] != nil {
		t.Fatalf("valid map: %v %+v", m, r)
	}
	// * Keys are stored as the server cleans them, so a batch's cleaned source name finds its entry.
	m, r = ValidateEventMap(mapOf("  Sign​up  ", "signup"))
	if r != nil || m["Signup"] == nil {
		t.Fatalf("a key is stored cleaned: %v %+v", m, r)
	}
	if m, r = ValidateEventMap(map[string]*string{}); r != nil || m == nil || len(m) != 0 {
		t.Fatalf("an empty map is valid (events on, none mapped): %v %+v", m, r)
	}
	big := map[string]*string{}
	for i := 0; i <= 10000; i++ {
		big[strings.Repeat("x", 1+i%150)+string(rune('a'+i%26))+strings.Repeat("y", i/3900)+string(rune(0x4e00+i))] = nil
	}
	for name, bad := range map[string]map[string]*string{
		"an empty key":                 mapOf("", "signup"),
		"a key that cleans to nothing": mapOf("​ ‎", "signup"),
		"a 201-character key":          mapOf(strings.Repeat("x", 201), "signup"),
		"10,001 entries":               big,
		"a name with a space":          mapOf("Signup", "Sign up"),
		"an empty name":                mapOf("Signup", ""),
		"a 65-character name":          mapOf("Signup", strings.Repeat("a", 65)),
		"pageview":                     mapOf("Page view", "pageview"),
		"an autocapture name":          mapOf("Click", "pulse_click"),
		"a retired name":               mapOf("Rage", "rage_click"),
		"two keys cleaning to one":     mapOf("Signup", "signup", "Sign​up", "other_name"),
	} {
		if _, r := ValidateEventMap(bad); r == nil || r.Status != http.StatusBadRequest || r.Code != CodeInvalidEventMap {
			t.Errorf("%s: %+v, want 400 %s", name, r, CodeInvalidEventMap)
		}
	}
	if len(big) != 10001 {
		t.Fatalf("control: the oversized map holds %d entries", len(big))
	}
}

// §3.12m12b.2 and M12-c: an event_map present — even {} — records flags.upload.events = true and the
// map; absent, flags.upload is BYTE FOR BYTE what a pre-M12 create stored, so nothing about an
// events-less import changes.
//
// MUTATION CHECK: drop `omitempty` from uploadFlags.Events and the pre-M12 bytes assertion goes red.
func TestValidateCreateEventMap(t *testing.T) {
	valid := func() *CreateRequest {
		return &CreateRequest{Source: str("plausible"), SourceTimezone: str("UTC"), RangeStart: str("2025-01-01"),
			RangeEnd: str("2025-01-31"), Plan: []PlanStep{{Start: str("2025-01-01"), End: str("2025-01-31"), Parts: func() *int { v := 1; return &v }()}},
			Fingerprint: str(strings.Repeat("a1", 32)), Totals: &Totals{Rows: &TotalRows{Daily: n(31), Monthly: n(0), Dimensions: n(0), Acquisition: n(0)},
				Visitors: n(10), Pageviews: n(20)}, Skipped: map[string]int64{"bot_row": 2}, VisitsAreVisitors: no()}
	}
	// * The pre-M12 flags.upload, spelled out: its four keys, totals.rows with its four tables.
	const preM12 = `{"fingerprint":"` + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1" +
		`","totals":{"rows":{"daily":31,"monthly":0,"dimensions":0,"acquisition":0},"visitors":10,"pageviews":20},"skipped":{"bot_row":2},"visits_are_visitors":false}`
	c, r := ValidateCreate(valid())
	if r != nil || string(c.Upload) != preM12 {
		t.Fatalf("an events-less create stored\n%s\nwant (pre-M12, byte for byte)\n%s", c.Upload, preM12)
	}

	req := valid()
	empty := map[string]*string{}
	req.EventMap = &empty
	c, r = ValidateCreate(req)
	var flags struct {
		Events   *bool               `json:"events"`
		EventMap *map[string]*string `json:"event_map"`
	}
	if r != nil || json.Unmarshal(c.Upload, &flags) != nil || flags.Events == nil || !*flags.Events || flags.EventMap == nil || len(*flags.EventMap) != 0 {
		t.Fatalf("event_map {} must record events=true and the empty map: %s %+v", c.Upload, r)
	}

	req = valid()
	m := mapOf("Outbound Link: Click", "outbound_link", "Hidden", "\x00")
	req.EventMap = &m
	req.Totals.Rows.Events = n(12)
	c, r = ValidateCreate(req)
	if r != nil || !strings.Contains(string(c.Upload), `"events":true`) ||
		!strings.Contains(string(c.Upload), `"event_map":{"Hidden":null,"Outbound Link: Click":"outbound_link"}`) ||
		!strings.Contains(string(c.Upload), `"rows":{"daily":31,"monthly":0,"dimensions":0,"acquisition":0,"events":12}`) {
		t.Fatalf("stored %s (%+v)", c.Upload, r)
	}

	req = valid()
	bad := mapOf("Signup", "Sign up")
	req.EventMap = &bad
	if _, r = ValidateCreate(req); r == nil || r.Code != CodeInvalidEventMap || r.Status != http.StatusBadRequest {
		t.Fatalf("a bad map must be 400 invalid_event_map, got %+v", r)
	}
	req = valid()
	req.Totals.Rows.Events = n(-1)
	if _, r = ValidateCreate(req); r == nil || r.Code != CodeInvalidPlan {
		t.Fatalf("a negative events total must be invalid_plan, got %+v", r)
	}
}

func evt(date, source string, visitors *int64, count int64) EventRow {
	return EventRow{Date: str(date), SourceName: str(source), Visitors: visitors, Count: n(count)}
}

func eventScope(m map[string]*string) Scope {
	s := scope(everything())
	s.Events, s.EventMap = true, m
	return s
}

// The events stage (§3.12m12b.3): the stored map names each row; a null-mapped row is dropped as
// event_excluded; (other) needs no entry; two source events mapped to one name stay two rows (the
// read sums them); the window drops as for every table. The client never sends a Pulse name.
//
// MUTATION CHECKS: store a null-mapped row instead of dropping it → red on event_excluded; look the
// raw (uncleaned) source name up in the map → red on the zero-width key.
func TestEventsStageAppliesTheStoredMap(t *testing.T) {
	m, r := ValidateEventMap(mapOf("Outbound Link: Click", "outbound_link", "Signup", "signup", "Signup (mobile)", "signup",
		"Page view", "\x00"))
	if r != nil {
		t.Fatal(r)
	}
	s := eventScope(m)
	s.HistoryFloor, s.NativeDay = "2025-02-02", "2025-02-20"
	out, ref := Process(s, &BatchRows{Events: []EventRow{
		evt("2025-02-10", "Outbound Link: Click", n(3), 7),
		evt("2025-02-10", "Sign​up", nil, 2),
		evt("2025-02-10", "Signup (mobile)", n(1), 1),
		evt("2025-02-10", "Page view", n(9), 9),
		evt("2025-02-10", "(other)", n(4), 5),
		evt("2025-02-01", "Signup", n(1), 1), // before the history floor
		evt("2025-02-21", "Signup", n(1), 1), // Pulse measured it
	}})
	if ref != nil {
		t.Fatalf("refused: %+v", ref)
	}
	var got []string
	for _, e := range out.Rows.Events {
		v := "null"
		if e.Visitors != nil {
			v = string(rune('0' + *e.Visitors))
		}
		got = append(got, e.Date+" "+e.SourceName+" → "+e.Name+" "+v+" "+string(rune('0'+e.Count)))
	}
	want := []string{
		"2025-02-10 Outbound Link: Click → outbound_link 3 7",
		"2025-02-10 Signup → signup null 2",
		"2025-02-10 Signup (mobile) → signup 1 1",
		"2025-02-10 (other) → (other) 4 5",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
	if out.Kept.Events != 4 || !reflect.DeepEqual(out.Skipped, map[string]int{
		SkipEventExcluded: 1, SkipOutsideHistoryWindow: 1, SkipPulseMeasured: 1}) {
		t.Fatalf("kept %d, skipped %v", out.Kept.Events, out.Skipped)
	}
}

// Stage 2 for the events table: one bad row refuses the batch and names it.
//
// MUTATION CHECKS: drop the `!s.Events` refusal → red on "events on an import without them"; drop the
// unmapped-name refusal → red on row_outside_plan.
func TestEventsShapeRefusesTheBatch(t *testing.T) {
	m, _ := ValidateEventMap(mapOf("Signup", "signup"))
	for name, c := range map[string]struct {
		scope  Scope
		row    EventRow
		status int
		code   string
	}{
		"events on an import without them": {scope(everything()), evt("2025-02-10", "Signup", nil, 1), 400, CodeInvalidBatch},
		"an unmapped source name":          {eventScope(m), evt("2025-02-10", "Newsletter", nil, 1), 400, CodeRowOutsidePlan},
		"no source name":                   {eventScope(m), EventRow{Date: str("2025-02-10"), Count: n(1)}, 400, CodeInvalidBatch},
		"a name that cleans to nothing":    {eventScope(m), evt("2025-02-10", "​", nil, 1), 400, CodeInvalidBatch},
		"no count":                         {eventScope(m), EventRow{Date: str("2025-02-10"), SourceName: str("Signup")}, 400, CodeInvalidBatch},
		"a count past the maximum":         {eventScope(m), evt("2025-02-10", "Signup", nil, MaxCount+1), 400, CodeInvalidBatch},
		"negative visitors":                {eventScope(m), evt("2025-02-10", "Signup", n(-1), 1), 400, CodeInvalidBatch},
		"a bad day":                        {eventScope(m), evt("2025-02-30", "Signup", nil, 1), 400, CodeInvalidBatch},
		"a day outside the step":           {eventScope(m), evt("2025-03-01", "Signup", nil, 1), 422, CodeRowOutsideStep},
	} {
		_, r := Process(c.scope, &BatchRows{Events: []EventRow{evt("2025-02-09", "Signup", nil, 1), c.row}})
		if name == "events on an import without them" {
			_, r = Process(c.scope, &BatchRows{Events: []EventRow{c.row}})
		}
		if r == nil || r.Status != c.status || r.Code != c.code || r.Table != TableEvents {
			t.Errorf("%s: %+v, want %d %s on %s", name, r, c.status, c.code, TableEvents)
		}
	}
	// * A (date, source_name) twice is duplicate_row, as for every table; (other) needs no map entry.
	_, r := Process(eventScope(m), &BatchRows{Events: []EventRow{evt("2025-02-10", "Signup", nil, 1), evt("2025-02-10", "Sign​up", nil, 1)}})
	if r == nil || r.Code != CodeDuplicateRow || r.Index != 1 {
		t.Fatalf("a repeated key (after cleaning) = %+v, want duplicate_row at 1", r)
	}
	if _, r = Process(eventScope(map[string]*string{}), &BatchRows{Events: []EventRow{evt("2025-02-10", "(other)", nil, 1)}}); r != nil {
		t.Fatalf("(other) needs no map entry: %+v", r)
	}
}

// Count covers the fifth table: MaxImportBatchRows bounds every batch across all its tables.
func TestBatchRowsCountIncludesEvents(t *testing.T) {
	rows := &BatchRows{Daily: []DailyRow{{}}, Events: []EventRow{{}, {}}}
	if rows.Count() != 3 {
		t.Fatalf("Count = %d, want 3", rows.Count())
	}
}

// The events stage writes database.ImportedEvent rows keyed by the cleaned source name — the one the
// map is keyed by — so the stored row always names its own map entry.
func TestEventsStageStoresTheCleanedSourceName(t *testing.T) {
	m, _ := ValidateEventMap(mapOf("Signup", "signup"))
	out, r := Process(eventScope(m), &BatchRows{Events: []EventRow{evt("2025-02-10", " <Sign‎up> ", nil, 3)}})
	if r != nil || len(out.Rows.Events) != 1 || !reflect.DeepEqual(out.Rows.Events[0],
		database.ImportedEvent{Date: "2025-02-10", Name: "signup", SourceName: "Signup", Count: 3}) {
		t.Fatalf("stored %+v (%+v)", out, r)
	}
}
