package api

import (
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The notes' decisions: when each instrument boundary is named, how imported history is
// described per table, and that the approved sentences ship verbatim.

func TestExportInstrumentNoteWordingIsVerbatim(t *testing.T) {
	// R2 (the restatement, ruled 26-10-2026), R0 (the rule) and the engaged-time note (28-09-2026),
	// as ruled. A reworded note is a new wording round, not an edit; docs-frontend's
	// data-export.mdx quotes R2 byte for byte.
	if exportVisitorRestatementNote != "Visitor figures for 26 August to 26 October 2026 were restated on 27 October 2026. A figure that covers several days in that period now adds up each day’s unique visitors, as every other range Pulse measured does, so it reads higher than in an export made before that date." {
		t.Errorf("visitor restatement note changed: %q", exportVisitorRestatementNote)
	}
	if reportVisitorsRuleNote != "Visitors over a range add up each day’s unique visitors." {
		t.Errorf("visitors rule note changed: %q", reportVisitorsRuleNote)
	}
	if exportEngagedDurationNote != "Visit duration counts the time a visitor was active on the page. Before 4 September 2026 it is an upper-bound estimate." {
		t.Errorf("engaged duration note changed: %q", exportEngagedDurationNote)
	}
	if got := database.EngagedDurationEpoch; !got.Equal(time.Date(2026, 9, 4, 8, 59, 47, 0, time.UTC)) {
		t.Errorf("EngagedDurationEpoch = %v, want the tracker v1.2.0 CDN rollout 2026-09-04T08:59:47Z", got)
	}
}

func TestExportVisitorRestatementRidesOnTheRestatedDays(t *testing.T) {
	load := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return loc
	}
	brussels, auckland, losAngeles := load("Europe/Brussels"), load("Pacific/Auckland"), load("America/Los_Angeles")
	// A range as the export and the report build it: the first day's midnight to the last
	// microsecond of the last day, in the site's zone.
	span := func(loc *time.Location, from, to string) (time.Time, time.Time) {
		f, _ := time.ParseInLocation("2006-01-02", from, loc)
		l, _ := time.ParseInLocation("2006-01-02", to, loc)
		return f, l.AddDate(0, 0, 1).Add(-time.Microsecond)
	}
	cases := []struct {
		name     string
		loc      *time.Location
		from, to string
		want     bool
	}{
		{"wholly before", brussels, "2026-08-01", "2026-08-25", false},
		{"ends on the first restated day", brussels, "2026-08-20", "2026-08-26", true},
		{"inside", brussels, "2026-09-01", "2026-09-30", true},
		{"starts on the last restated day", brussels, "2026-10-26", "2026-11-02", true},
		{"wholly after", brussels, "2026-10-27", "2026-11-30", false},
		{"covers the whole period and more", brussels, "2026-01-01", "2026-12-31", true},
		// A site ahead of UTC: its 27 October begins on 26 October in UTC, which a UTC
		// reading would wrongly call a restated day.
		{"ahead of UTC, first day after", auckland, "2026-10-27", "2026-10-31", false},
		// A site behind UTC: its 25 August ends on 26 August in UTC.
		{"behind UTC, last day before", losAngeles, "2026-08-01", "2026-08-25", false},
		{"behind UTC, the first restated day", losAngeles, "2026-08-26", "2026-08-26", true},
	}
	for _, c := range cases {
		start, end := span(c.loc, c.from, c.to)
		got := exportInstrumentNotes(start, end, c.loc, true, false)
		if has := len(got) == 1 && got[0] == exportVisitorRestatementNote; has != c.want {
			t.Errorf("%s (%s, %s..%s): notes = %v, want restatement %v", c.name, c.loc, c.from, c.to, got, c.want)
		}
	}

	// A nil location reads the instants in UTC.
	start := time.Date(2026, 10, 26, 23, 0, 0, 0, time.UTC)
	if got := exportInstrumentNotes(start, start.Add(time.Hour), nil, true, false); len(got) != 1 {
		t.Errorf("nil location, 26 October UTC: notes = %v, want the restatement", got)
	}
	// The note rides on its column: no visitors column, no note.
	s, e := span(brussels, "2026-09-01", "2026-09-30")
	if got := exportInstrumentNotes(s, e, brussels, false, false); len(got) != 0 {
		t.Errorf("no visitors column: notes = %v, want none", got)
	}
}

func TestExportEngagedDurationNoteOnlyWhenTheRangeCrossesItsBoundary(t *testing.T) {
	engaged := database.EngagedDurationEpoch
	day := 24 * time.Hour
	cases := []struct {
		name       string
		start, end time.Time
		want       bool
	}{
		{"entirely before", engaged.Add(-30 * day), engaged.Add(-day), false},
		{"crosses", engaged.Add(-day), engaged.Add(day), true},
		{"entirely after", engaged.Add(day), engaged.Add(30 * day), false},
		// The boundary instant itself: a range ENDING on it contains it (it has data from
		// before and at the change); a range STARTING on it has nothing before it.
		{"one microsecond before the epoch to it", engaged.Add(-time.Microsecond), engaged, true},
		{"starts exactly at the epoch", engaged, engaged.Add(day), false},
	}
	for _, c := range cases {
		got := exportInstrumentNotes(c.start, c.end, time.UTC, false, true)
		if has := len(got) == 1 && got[0] == exportEngagedDurationNote; has != c.want {
			t.Errorf("%s: notes = %v, want engaged note %v", c.name, got, c.want)
		}
	}
	// The note rides on its column: a range that crosses the epoch, but no visit_duration column.
	if got := exportInstrumentNotes(engaged.Add(-day), engaged.Add(day), time.UTC, false, false); len(got) != 0 {
		t.Errorf("no visit_duration column: notes = %v, want none", got)
	}
}

func provenance(included bool, reason string) *database.ImportedProvenance {
	from, through, source := "2025-01-01", "2026-03-11", "ga4"
	p := &database.ImportedProvenance{Included: included, From: &from, Through: &through, Source: &source}
	if reason != "" {
		p.Reason = &reason
	}
	return p
}

func TestExportProvenanceNotes(t *testing.T) {
	daily, pages, exits, named := exportTableByName["daily"], exportTableByName["pages"], exportTableByName["exit_pages"], exportTableByName["named_events"]

	// No imported day in range: one line, not one per table.
	none := exportProvenanceNotes([]*exportTable{
		{Spec: daily, Imported: &database.ImportedProvenance{}},
		{Spec: pages, Imported: &database.ImportedProvenance{}},
		{Spec: named},
	})
	if len(none) != 1 || none[0] != "Imported history: none in this range. Every number was measured by Pulse." {
		t.Errorf("no import in range: %v", none)
	}

	got := exportProvenanceNotes([]*exportTable{
		{Spec: daily, Imported: provenance(true, "")},
		{Spec: pages, Imported: provenance(false, database.ImportedReasonFiltered)},
		{Spec: exits, Imported: provenance(false, database.ImportedReasonSurfaceUnsupported)},
		{Spec: named},
	})
	want := []string{
		"Daily: includes history imported from Google Analytics for 2025-01-01 to 2026-03-11. The instrument column marks each row.",
		"Pages: history imported from Google Analytics for 2025-01-01 to 2026-03-11 is not included, because a filter is applied and imported days hold totals, not the visits a filter selects from.",
		"Exit pages: history imported from Google Analytics for 2025-01-01 to 2026-03-11 is not included, because Google Analytics did not provide this breakdown.",
		"Named events: Pulse-measured only. Imported history holds no custom events.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("provenance notes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	hourly := exportProvenanceNotes([]*exportTable{{Spec: daily, Imported: provenance(false, database.ImportedReasonGranularity)}})
	if len(hourly) != 1 || !strings.HasSuffix(hourly[0], "because hourly rows are finer than the imported days.") {
		t.Errorf("hourly series: %v", hourly)
	}
}

func TestBuildExportNotesDescribeTheExport(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	e := &siteExport{
		Domain: "example.com", Timezone: "Europe/Brussels", Loc: brussels,
		Start:       time.Date(2026, 8, 1, 0, 0, 0, 0, brussels),
		End:         time.Date(2026, 9, 1, 0, 0, 0, 0, brussels).Add(-time.Microsecond),
		From:        "2026-08-01",
		To:          "2026-08-31",
		GeneratedAt: time.Date(2026, 9, 28, 23, 15, 0, 0, brussels),
		Filters: []database.DimensionFilter{
			{Dimension: "country", Operator: "is", Values: []string{"BE"}},
			{Dimension: "browser", Operator: "is_not", Values: []string{"Chrome", "Firefox"}},
		},
		Grain: "week", Limit: 1000,
		Tables: []*exportTable{
			{Spec: exportTableByName["daily"], Columns: []string{"date", "visitors", "visit_duration", "instrument"}, Imported: &database.ImportedProvenance{}},
			{Spec: exportTableByName["pages"], Columns: []string{"page", "visitors"}, Truncated: true, Imported: &database.ImportedProvenance{}},
		},
	}
	notes := buildExportNotes(e)
	text := strings.Join(notes, "\n")
	for _, want := range []string{
		"Pulse export for example.com.",
		"Range: 2026-08-01 to 2026-08-31, in the site's timezone (Europe/Brussels).",
		"Generated: 2026-09-28 23:15 (Europe/Brussels).",
		`Filters: country is "BE"; browser is none of "Chrome", "Firefox".`,
		"Daily table: one row per week, Monday to Sunday, dated by its first day. The first and last weeks may be partial.",
		"Rows per table: the top 1,000 of each table.",
		"Pages: more rows exist than the 1,000 shown.",
		"visit_duration: the average time a visit was active, in seconds.",
		"An empty cell means the value was not measured. It is never a zero.",
		"Imported history: none in this range.",
		// August includes restated days (26 to 31 August); it does not reach 4 September.
		exportVisitorRestatementNote,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("notes lack %q:\n%s", want, text)
		}
	}
	for _, absent := range []string{exportEngagedDurationNote, "bounce_rate:", "The event_name filter"} {
		if strings.Contains(text, absent) {
			t.Errorf("notes carry %q, which this export has no reason to say:\n%s", absent, text)
		}
	}
	if notes[0] != "Pulse export for example.com." {
		t.Errorf("first note = %q, want the site line", notes[0])
	}

	// No ranked table: no row-limit line at all (the series is never cut).
	e.Tables = e.Tables[:1]
	if text := strings.Join(buildExportNotes(e), "\n"); strings.Contains(text, "Rows per table") {
		t.Errorf("a daily-only export describes a row limit:\n%s", text)
	}
	// limit=all names the cap.
	e.Tables = append(e.Tables, &exportTable{Spec: exportTableByName["referrers"], Columns: []string{"referrer"}, Truncated: true, Imported: &database.ImportedProvenance{}})
	e.LimitAll, e.Limit = true, exportRowCap
	text = strings.Join(buildExportNotes(e), "\n")
	for _, want := range []string{"Rows per table: all, up to 50,000 per table.", "Referrers: stopped at the 50,000-row cap. More rows exist."} {
		if !strings.Contains(text, want) {
			t.Errorf("limit=all notes lack %q:\n%s", want, text)
		}
	}
	// The custom-event tables stop at their own read's cap: the dashboard's goals card rows.
	e.Tables = append(e.Tables, &exportTable{Spec: exportTableByName["events"], Columns: []string{"event_name"}, Truncated: true})
	text = strings.Join(buildExportNotes(e), "\n")
	if want := "Events: stopped at the 1,000-row cap. More rows exist."; !strings.Contains(text, want) {
		t.Errorf("limit=all notes lack %q:\n%s", want, text)
	}
	if describeExportFilters(nil, nil) != "none." {
		t.Errorf("no filters = %q", describeExportFilters(nil, nil))
	}
	// Event conditions follow the dimensions, in the same words.
	got := describeExportFilters([]database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
		[]database.EventCondition{
			{Match: database.EventMatchIs, Events: []string{"signup"}},
			{Match: database.EventMatchIs, Negate: true, Event: "signup", Key: "plan", Values: []string{"pro", "team"}},
			{Match: database.EventMatchContains, Event: "outbound_link", Key: "url", Values: []string{"github.com"}},
		})
	if want := `country is "BE"; event is "signup"; event "signup" with plan is none of "pro", "team"; event "outbound_link" with url contains "github.com".`; got != want {
		t.Errorf("filters with conditions = %q, want %q", got, want)
	}
	e.Events = []database.EventCondition{{Match: database.EventMatchIs, Negate: true, Events: []string{"signup"}}}
	text = strings.Join(buildExportNotes(e), "\n")
	for _, want := range []string{`event is not "signup"`, exportEventFilterNote} {
		if !strings.Contains(text, want) {
			t.Errorf("notes with an event condition lack %q:\n%s", want, text)
		}
	}
}

func TestFormatThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0", 100: "100", 1000: "1,000", 50000: "50,000", 1234567: "1,234,567"} {
		if got := formatThousands(n); got != want {
			t.Errorf("formatThousands(%d) = %q, want %q", n, got, want)
		}
	}
}
