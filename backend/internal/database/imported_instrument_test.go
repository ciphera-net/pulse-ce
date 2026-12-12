package database

import (
	"encoding/json"
	"testing"
	"time"
)

// * Pure rules of the public contract's provenance (PULSE-103, M4; design §3.5a): the instrument of
// * a row and of a series bucket, and which reason a provenance gives. No database: the rules are Go.

// TestImportedSpanInstrumentDecidesByTheSpan pins M4-c's day rule on all three values: a bucket is
// imported when its days lie inside the span (whether or not the source reported a row for them),
// measured when they lie outside it, and mixed when a week or month bucket straddles its edge.
func TestImportedSpanInstrumentDecidesByTheSpan(t *testing.T) {
	span := &ImportedSpan{ImportID: "i", Source: "ga4", From: "2026-03-01", Through: "2026-03-14"}
	for _, tc := range []struct {
		first, last, want string
	}{
		{"2026-03-01", "2026-03-01", InstrumentImported}, // the first imported day
		{"2026-03-14", "2026-03-14", InstrumentImported}, // the last one
		{"2026-03-07", "2026-03-07", InstrumentImported}, // a day the source may have counted nobody on
		{"2026-02-28", "2026-02-28", InstrumentMeasured}, // before the span
		{"2026-03-15", "2026-03-15", InstrumentMeasured}, // the first Pulse-measured day
		{"2026-03-02", "2026-03-08", InstrumentImported}, // a week wholly inside
		{"2026-03-09", "2026-03-15", InstrumentMixed},    // a week across the native boundary
		{"2026-02-23", "2026-03-01", InstrumentMixed},    // a week across the span's first day
		{"2026-03-01", "2026-03-31", InstrumentMixed},    // a month holding both
		{"2026-04-01", "2026-04-30", InstrumentMeasured}, // a month after it
	} {
		if got := span.Instrument(tc.first, tc.last); got != tc.want {
			t.Errorf("Instrument(%s, %s) = %q, want %q", tc.first, tc.last, got, tc.want)
		}
	}
	var none *ImportedSpan
	if got := none.Instrument("2026-03-07", "2026-03-07"); got != InstrumentMeasured {
		t.Errorf("a read that merged nothing: %q, want measured", got)
	}
}

// TestRowSourcesZeroValueIsMeasured: every native-only row is measured by construction, because a
// leaf that merged nothing never sets its RowSources.
func TestRowSourcesZeroValueIsMeasured(t *testing.T) {
	for _, tc := range []struct {
		r    RowSources
		want string
	}{
		{RowSources{}, InstrumentMeasured},
		{RowSources{Imported: true}, InstrumentMixed},
		{RowSources{NoNative: true, Imported: true}, InstrumentImported},
	} {
		if got := tc.r.Instrument(); got != tc.want {
			t.Errorf("%+v.Instrument() = %q, want %q", tc.r, got, tc.want)
		}
	}
	// * The pair never reaches a JSON body: the dashboard's rows are unchanged (M4-d).
	b, _ := json.Marshal(TopPage{Path: "/", Sources: RowSources{NoNative: true, Imported: true}})
	if string(b) != `{"path":"/","pageviews":0,"visitors":0,"bounce_rate":null,"avg_duration":null}` {
		t.Errorf("TopPage serialises its sources: %s", b)
	}
}

// TestProvenanceReasonsAndTheirPrecedence: nothing to say is null (M4-a), and a surface that
// withholds the source wins over a filter (clearing the filter would not bring the days in there).
func TestProvenanceReasonsAndTheirPrecedence(t *testing.T) {
	native := time.Date(2026, 3, 15, 9, 0, 0, 0, time.UTC)
	scope := &ImportScope{SiteID: "s", Timezone: "UTC", now: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		Coverage: &ImportCoverage{ImportID: "i", Source: "ga4", RangeStart: "2026-01-01", Through: "2026-03-14", NativeStartAt: &native}}
	start, end := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 31, 23, 59, 59, 999999000, time.UTC)
	wire := func(p ImportedProvenance) string {
		b, _ := json.Marshal(p)
		return string(b)
	}
	for _, tc := range []struct {
		name     string
		excluded bool
		filtered bool
		want     string
	}{
		{"included", false, false, `{"included":true,"from":"2026-03-01","through":"2026-03-14","source":"ga4","reason":null}`},
		{"filtered", false, true, `{"included":false,"from":"2026-03-01","through":"2026-03-14","source":"ga4","reason":"filtered"}`},
		{"excluded", true, false, `{"included":false,"from":"2026-03-01","through":"2026-03-14","source":"ga4","reason":"surface_excluded"}`},
		{"excluded beats filtered", true, true, `{"included":false,"from":"2026-03-01","through":"2026-03-14","source":"ga4","reason":"surface_excluded"}`},
	} {
		scope.excluded = tc.excluded
		if got := wire(scope.Provenance(start, end, tc.filtered)); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}

	// * An excluded surface merges nothing, and so its series buckets are all measured.
	scope.excluded = true
	if span := scope.SeriesSpan(start, end, "day", false); span != nil {
		t.Errorf("an excluded surface's series merged %+v", span)
	}
	scope.excluded = false
	if span := scope.SeriesSpan(start, end, "day", false); span == nil || span.From != "2026-03-01" || span.Through != "2026-03-14" {
		t.Errorf("series span %+v, want 2026-03-01..14", span)
	}
	for _, iv := range []string{"hour", "minute"} {
		if span := scope.SeriesSpan(start, end, iv, false); span != nil {
			t.Errorf("an %s series merged %+v", iv, span)
		}
	}
	if span := scope.SeriesSpan(start, end, "day", true); span != nil {
		t.Errorf("a filtered series merged %+v", span)
	}

	// * A range the import does not reach: every string null, never "".
	after := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if got := wire(scope.Provenance(after, after.AddDate(0, 0, 7), false)); got != `{"included":false,"from":null,"through":null,"source":null,"reason":null}` {
		t.Errorf("no imported day in range: %s", got)
	}
}

// TestOnlyTheMCPSurfaceExcludes: the setting names sources for the MCP surface and nothing else.
func TestOnlyTheMCPSurfaceExcludes(t *testing.T) {
	c := &Client{}
	c.SetMCPExcludedImportSources([]string{"ga4"})
	if !c.excludes(ReadSurfaceMCP, "ga4") {
		t.Error("MCP must withhold an excluded source")
	}
	if c.excludes(ReadSurfaceMCP, "plausible") {
		t.Error("MCP withheld a source the setting does not name")
	}
	if c.excludes("", "ga4") {
		t.Error("the default surface (dashboard, REST, exports) withheld a source")
	}
	if (&Client{}).excludes(ReadSurfaceMCP, "ga4") {
		t.Error("with no setting, nothing is withheld")
	}
}
