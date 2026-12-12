package matomo

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// * Matomo's events (PULSE-120 M12; design §3.12m12b.5): the confirm step's preview
// * (Events.getName over the plan's range) and the step's Events.getName read, mapped through the
// * stored event map and the same pipeline an upload's events pass.
// *
// * ⚠️ SYNTHETIC ANSWERS. testdata/ holds real captures only, and the M10 gate instance recorded no
// * events, so these rows are written here in Events.getName's documented shape (label, nb_events,
// * nb_uniq_visitors on a day, a segment "eventName==…", Matomo's "Others" summary row with none). The
// * live contract run (M12 gate 2) is what measures them against a real instance.

// syntheticEventDays is Events.getName per day over the capture's window: a name mapped to a Pulse
// name, one the customer left out, one the preview never listed (so it has no map entry), a name
// with invisible characters (the map is keyed by the cleaned name), and the archive's "Others" row.
var syntheticEventDays = map[string]string{
	"2026-09-19": `[{"label":"Signup","nb_events":4,"nb_uniq_visitors":3,"nb_visits":3,"segment":"eventName==Signup"},
		{"label":"Outbound Link: Click","nb_events":"9","nb_uniq_visitors":5,"segment":"eventName==Outbound%2BLink%253A%2BClick"},
		{"label":"Scroll","nb_events":50,"nb_uniq_visitors":20,"segment":"eventName==Scroll"},
		{"label":"Brand new","nb_events":2,"nb_uniq_visitors":1,"segment":"eventName==Brand%2Bnew"},
		{"label":"Others","nb_events":7,"nb_uniq_visitors":6}]`,
	"2026-09-20": `[{"label":"Sign​up","nb_events":1,"nb_uniq_visitors":1,"segment":"eventName==Sign%E2%80%8Bup"}]`,
}

// eventMapFlags is data_imports.flags as a Matomo confirm with an event map stores it.
func eventMapFlags(t *testing.T, m map[string]*string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{"event_map": m})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sp(s string) *string { return &s }

// The preview: Events.getName ONCE, period=range over exactly the dates asked, every name keyed as
// the step will key it (cleaned, one entry per key, counts added), the archive's summary row left
// out — it is not an event the customer can name.
func TestDataImportMatomoListEventNames(t *testing.T) {
	f := newFakeMatomo(t)
	f.eventDays = syntheticEventDays
	a := f.adapter(&fakeSites{site: everythingSite()})
	got, err := a.ListEventNames(context.Background(), jobFor(f), capFrom, capThrough)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(got, func(i, j int) bool { return got[i].SourceName < got[j].SourceName })
	want := []dataimport.EventCount{{SourceName: "Brand new", Count: 2}, {SourceName: "Outbound Link: Click", Count: 9},
		{SourceName: "Scroll", Count: 50}, {SourceName: "Signup", Count: 5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preview = %+v, want %+v", got, want)
	}
	reqs := f.recorded()
	if len(reqs) != 1 || reqs[0].form.Get("method") != "Events.getName" || reqs[0].form.Get("period") != "range" ||
		reqs[0].form.Get("date") != capFrom+","+capThrough || reqs[0].form.Get("idSite") != "1" || reqs[0].form.Get("filter_limit") != "-1" {
		t.Fatalf("the preview asked %+v", reqs)
	}
	assertTokenOnlyInBodies(t, f)
}

// 🔑 A step reads Events.getName ONLY for an import confirmed with an event map: every Matomo import
// made before M12 — and one confirmed without a map — reads its eighteen reports exactly as before,
// and writes no event row.
//
// MUTATION CHECK: always add Events.getName to the step's reports and the eighteen goes red.
func TestDataImportMatomoStepReadsEventsOnlyWithAMap(t *testing.T) {
	f := newFakeMatomo(t)
	f.eventDays = syntheticEventDays
	a := f.adapter(&fakeSites{site: everythingSite()})
	step := dataimport.Step{Report: Report, Start: capFrom, End: capThrough}
	nested := func() int {
		n := 0
		for _, r := range f.recorded() {
			if r.form.Get("method") == "API.getBulkRequest" {
				for k, v := range r.form {
					if strings.HasPrefix(k, "urls[") {
						n++
						_ = v
					}
				}
			}
		}
		return n
	}
	res, err := a.FetchStep(context.Background(), jobFor(f), step, 0)
	if err != nil || len(res.Rows.Events) != 0 || nested() != 18 {
		t.Fatalf("without a map: %d event rows, %d reports (%v); want none and 18", len(res.Rows.Events), nested(), err)
	}

	f2 := newFakeMatomo(t)
	f2.eventDays = syntheticEventDays
	a = f2.adapter(&fakeSites{site: everythingSite()})
	job := jobFor(f2)
	job.Flags = eventMapFlags(t, map[string]*string{"Signup": sp("signup"), "Outbound Link: Click": sp("outbound_link"), "Scroll": nil})
	res, err = a.FetchStep(context.Background(), job, step, 0)
	if err != nil {
		t.Fatal(err)
	}
	f = f2
	if n := nested(); n != 19 {
		t.Fatalf("with a map the bulk call carried %d reports, want 19", n)
	}
	var got []string
	for _, e := range res.Rows.Events {
		v := "null"
		if e.Visitors != nil {
			v = fmt.Sprint(*e.Visitors)
		}
		got = append(got, fmt.Sprintf("%s %s → %s %s %d", e.Date, e.SourceName, e.Name, v, e.Count))
	}
	sort.Strings(got)
	// * Scroll was left out (event_excluded); "Brand new" has no map entry — the preview never listed
	// * it — so it adds to the day's (other) with Matomo's own summary row: kept, never lost.
	want := []string{
		"2026-09-19 (other) → (other) 7 9",
		"2026-09-19 Outbound Link: Click → outbound_link 5 9",
		"2026-09-19 Signup → signup 3 4",
		"2026-09-20 Signup → signup 1 1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
	if !res.Flags[FlagOtherRow] {
		t.Fatal("the (other) row was not flagged")
	}
}

// The per-day cap on a pulled step (§3.12m12b.3): at most 1,000 source names a day besides (other),
// the least counted folded into it, the day's own summary row included.
func TestDataImportMatomoEventsAreCappedPerDay(t *testing.T) {
	var rows []string
	m := map[string]*string{}
	for i := 0; i < 1003; i++ {
		name := fmt.Sprintf("E%04d", i)
		rows = append(rows, fmt.Sprintf(`{"label":%q,"nb_events":%d,"nb_uniq_visitors":1,"segment":"eventName==%s"}`, name, 2000-i, name))
		m[name] = sp("custom_event")
	}
	f := newFakeMatomo(t)
	f.eventDays = map[string]string{"2026-09-19": "[" + strings.Join(rows, ",") + "]"}
	a := f.adapter(&fakeSites{site: everythingSite()})
	job := jobFor(f)
	job.Flags = eventMapFlags(t, m)
	res, err := a.FetchStep(context.Background(), job, dataimport.Step{Report: Report, Start: capFrom, End: capThrough}, 0)
	if err != nil {
		t.Fatal(err)
	}
	named, other := 0, 0
	for _, e := range res.Rows.Events {
		if e.SourceName == database.DataImportOtherValue {
			other += e.Count
		} else {
			named++
		}
	}
	if named != 1000 || other != 1000+999+998 {
		t.Fatalf("%d names and (other) = %d; want 1,000 and %d", named, other, 1000+999+998)
	}
}

// The step keys each event by the cleaned label and looks the map up with that key — the key the
// preview gave the customer — so the preview and the step always agree on a name.
func TestDataImportMatomoEventKeyIsThePreviewsKey(t *testing.T) {
	for label, want := range map[string]string{
		"Signup": "Signup", " Sign​up ": "Signup", "<b>x</b>": "bx/b", strings.Repeat("é", 250): strings.Repeat("é", 200), "​": "",
	} {
		if got := eventKey(label); got != want {
			t.Errorf("eventKey(%q) = %q, want %q", label, got, want)
		}
	}
}
