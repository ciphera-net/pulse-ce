package upload

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/geoip"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * GATE 3 (design §3.12b): every pipeline stage drops or refuses the right rows with the right
// * reason. The route-level half (the body cap, the live native day read from events) is in
// * internal/api's TestDataImportUpload* tests.

// TestMain builds the geo package's place-name index from its fixture MMDB before any test runs, as
// main does at boot (M6-j): Plausible's region and city resolve through it, and waiting on an index
// no one started would panic. The fixture holds documentation ranges only; "BE-VOV" is "Test Region
// VOV" and GeoNames id 2797656 is "Testville".
func TestMain(m *testing.M) {
	const fixture = "../../geoip/testdata/fixture.mmdb"
	geoip.StartPlaceIndexBuild(fixture, "")
	if geoip.WaitForPlaceIndex() == nil {
		fmt.Fprintln(os.Stderr, "upload: the place-name index did not build from "+fixture)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func str(s string) *string { return &s }
func n(v int64) *int64     { return &v }
func yes() *bool           { t := true; return &t }
func no() *bool            { f := false; return &f }

// everything is a site collecting every dimension, with page rules.
func everything() *database.Site {
	return &database.Site{
		ID: "site", Domain: "example.com", Timezone: "Europe/Brussels",
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true, CollectGeoData: "full",
		CollectScreenResolution: true, CollectAudienceData: true, AutoGroupDynamicPaths: true,
		PageRules: json.RawMessage(`[{"type":"exclude","pattern":"/admin/**"},{"type":"group","pattern":"/blog/*","label":"/blog/:slug"}]`),
	}
}

func scope(site *database.Site) Scope {
	return Scope{Site: site, Vocab: vocab.For(sourceid.Plausible), RangeStart: "2025-01-01", RangeEnd: "2025-03-31",
		StepStart: "2025-02-01", StepEnd: "2025-02-28"}
}

func day(date string, v int64) DailyRow {
	return DailyRow{Date: str(date), Visitors: n(v), Visits: n(v), Pageviews: n(v)}
}

func dim(date, dimension, value string) DimensionRow {
	return DimensionRow{Date: str(date), Dimension: str(dimension), Value: str(value), Visitors: n(1), Visits: n(1), Pageviews: n(2)}
}

func acq(date, referrer string) AcquisitionRow {
	return AcquisitionRow{Date: str(date), Referrer: str(referrer), SrcSource: str(referrer), SrcMedium: str(""),
		SrcCampaign: str(""), SrcChannelGroup: str(""), Visitors: n(1), Visits: n(1), Pageviews: n(1)}
}

// Stage 2: one bad row refuses the whole batch, and the refusal names its table and index.
func TestShapeRefusesTheBatch(t *testing.T) {
	s := scope(everything())
	type want struct {
		status int
		code   string
		table  string
		index  int
	}
	for name, c := range map[string]struct {
		rows BatchRows
		want want
	}{
		"a bad date":               {BatchRows{Daily: []DailyRow{day("2025-02-01", 1), day("2025-02-30", 1)}}, want{400, CodeInvalidBatch, TableDaily, 1}},
		"a loose date":             {BatchRows{Daily: []DailyRow{day("2025-2-1", 1)}}, want{400, CodeInvalidBatch, TableDaily, 0}},
		"a negative count":         {BatchRows{Daily: []DailyRow{day("2025-02-01", -1)}}, want{400, CodeInvalidBatch, TableDaily, 0}},
		"a count past 1e9":         {BatchRows{Daily: []DailyRow{day("2025-02-01", MaxCount+1)}}, want{400, CodeInvalidBatch, TableDaily, 0}},
		"a missing count":          {BatchRows{Daily: []DailyRow{{Date: str("2025-02-01"), Visitors: n(1), Visits: n(1)}}}, want{400, CodeInvalidBatch, TableDaily, 0}},
		"a day outside the step":   {BatchRows{Daily: []DailyRow{day("2025-01-31", 1)}}, want{422, CodeRowOutsideStep, TableDaily, 0}},
		"a date twice":             {BatchRows{Daily: []DailyRow{day("2025-02-01", 1), day("2025-02-01", 2)}}, want{422, CodeDuplicateRow, TableDaily, 1}},
		"a dimension off the enum": {BatchRows{Dimensions: []DimensionRow{dim("2025-02-01", "timezone", "UTC")}}, want{400, CodeInvalidBatch, TableDimensions, 0}},
		"referrer as a dimension":  {BatchRows{Dimensions: []DimensionRow{dim("2025-02-01", "referrer", "google.com")}}, want{400, CodeInvalidBatch, TableDimensions, 0}},
		"a missing value":          {BatchRows{Dimensions: []DimensionRow{{Date: str("2025-02-01"), Dimension: str("page"), Visitors: n(1)}}}, want{400, CodeInvalidBatch, TableDimensions, 0}},
		"a parent on a page": {BatchRows{Dimensions: []DimensionRow{func() DimensionRow {
			r := dim("2025-02-01", "page", "/")
			r.Parent = str("BE")
			return r
		}()}}, want{400, CodeInvalidBatch, TableDimensions, 0}},
		"a dimension key twice": {BatchRows{Dimensions: []DimensionRow{dim("2025-02-01", "page", "/a"), dim("2025-02-01", "page", "/b"),
			dim("2025-02-01", "page", "/a")}}, want{422, CodeDuplicateRow, TableDimensions, 2}},
		"a dimension outside the step": {BatchRows{Dimensions: []DimensionRow{dim("2025-03-01", "page", "/")}}, want{422, CodeRowOutsideStep, TableDimensions, 0}},
		"an acquisition key twice": {BatchRows{Acquisition: []AcquisitionRow{acq("2025-02-01", "Google"), acq("2025-02-01", "Google")}},
			want{422, CodeDuplicateRow, TableAcquisition, 1}},
		"a missing src_source": {BatchRows{Acquisition: []AcquisitionRow{func() AcquisitionRow {
			r := acq("2025-02-01", "Google")
			r.SrcSource = nil
			return r
		}()}}, want{400, CodeInvalidBatch, TableAcquisition, 0}},
		"a month not on its first day": {BatchRows{Monthly: []MonthlyRow{{Month: str("2025-02-02"), Visitors: n(1), FullMonth: yes()}}},
			want{400, CodeInvalidBatch, TableMonthly, 0}},
		"a full month outside the range": {BatchRows{Monthly: []MonthlyRow{{Month: str("2024-12-01"), Visitors: n(1), FullMonth: yes()}}},
			want{400, CodeInvalidBatch, TableMonthly, 0}},
		"a month outside the step": {BatchRows{Monthly: []MonthlyRow{{Month: str("2025-03-01"), Visitors: n(1), FullMonth: yes()}}},
			want{422, CodeRowOutsideStep, TableMonthly, 0}},
		"a month twice": {BatchRows{Monthly: []MonthlyRow{{Month: str("2025-02-01"), Visitors: n(1), FullMonth: yes()},
			{Month: str("2025-02-01"), Visitors: n(2), FullMonth: yes()}}}, want{422, CodeDuplicateRow, TableMonthly, 1}},
	} {
		_, r := Process(s, &c.rows)
		if r == nil {
			t.Errorf("%s: accepted, want %v", name, c.want)
			continue
		}
		if got := (want{r.Status, r.Code, r.Table, r.Index}); got != c.want || !r.Row {
			t.Errorf("%s: refused %+v, want %+v", name, got, c.want)
		}
	}
	// * The client key is the key AS SENT: two rows normalisation will merge are not duplicates.
	out, r := Process(s, &BatchRows{Dimensions: []DimensionRow{dim("2025-02-01", "page", "/a"), dim("2025-02-01", "page", "/a/")}})
	if r != nil || out.Kept.Dimensions != 2 {
		t.Fatalf("two client keys that normalise alike: %+v, %+v", out, r)
	}
	// * An empty batch is valid (it advances the cursor).
	if out, r := Process(s, nil); r != nil || len(out.Skipped) != 0 {
		t.Fatalf("an empty batch: %+v %+v", out, r)
	}
}

// Stage 3: the history window and the first day Pulse measured, for every table.
func TestWindowDropsDaysOutsideTheHistoryAndOnPulseMeasuredDays(t *testing.T) {
	s := scope(everything())
	s.HistoryFloor, s.NativeDay = "2025-02-05", "2025-02-20"
	out, r := Process(s, &BatchRows{
		Daily:       []DailyRow{day("2025-02-04", 1), day("2025-02-05", 1), day("2025-02-19", 1), day("2025-02-20", 1), day("2025-02-28", 1)},
		Dimensions:  []DimensionRow{dim("2025-02-01", "page", "/"), dim("2025-02-10", "page", "/"), dim("2025-02-25", "page", "/")},
		Acquisition: []AcquisitionRow{acq("2025-02-01", "Google"), acq("2025-02-10", "Google"), acq("2025-02-21", "Google")},
		Monthly:     []MonthlyRow{{Month: str("2025-02-01"), Visitors: n(9), FullMonth: yes()}},
	})
	if r != nil {
		t.Fatal(r)
	}
	if want := map[string]int{SkipOutsideHistoryWindow: 4, SkipPulseMeasured: 4}; !reflect.DeepEqual(out.Skipped, want) {
		t.Fatalf("skipped = %v, want %v", out.Skipped, want)
	}
	if out.Kept != (TableCounts{Daily: 2, Dimensions: 1, Acquisition: 1}) {
		t.Fatalf("kept = %+v", out.Kept)
	}
	var days []string
	for _, d := range out.Rows.Daily {
		days = append(days, d.Date)
	}
	if !reflect.DeepEqual(days, []string{"2025-02-05", "2025-02-19"}) {
		t.Fatalf("kept days %v", days)
	}
	// * A month is dropped once any day of it the import covers is clipped: a unique count cannot be split.
	s.HistoryFloor, s.NativeDay = "", ""
	if out, _ = Process(s, &BatchRows{Monthly: []MonthlyRow{{Month: str("2025-02-01"), Visitors: n(9), FullMonth: yes()}}}); out.Kept.Monthly != 1 {
		t.Fatal("an unclipped month must be kept")
	}
}

// Stage 4: each of the seven collection mappings drops its dimension when the setting is off.
func TestEachCollectionGate(t *testing.T) {
	rows := BatchRows{
		Dimensions: []DimensionRow{
			dim("2025-02-01", "page", "/"), dim("2025-02-01", "entry_page", "/"), dim("2025-02-01", "exit_page", "/"),
			dim("2025-02-01", "country", "BE"), dim("2025-02-01", "device", "Desktop"), dim("2025-02-01", "browser", "Chrome"),
			dim("2025-02-01", "os", "Mac"), dim("2025-02-01", "language", "en"), dim("2025-02-01", "screen_resolution", "1920x1080"),
		},
		Acquisition: []AcquisitionRow{acq("2025-02-01", "Google")},
	}
	for name, c := range map[string]struct {
		off     func(*database.Site)
		dropped int
	}{
		"collect_page_paths":        {func(s *database.Site) { s.CollectPagePaths = false }, 3},
		"collect_referrers":         {func(s *database.Site) { s.CollectReferrers = false }, 1},
		"collect_geo_data none":     {func(s *database.Site) { s.CollectGeoData = "none" }, 1},
		"collect_device_info":       {func(s *database.Site) { s.CollectDeviceInfo = false }, 3},
		"collect_audience_data":     {func(s *database.Site) { s.CollectAudienceData = false }, 1},
		"collect_screen_resolution": {func(s *database.Site) { s.CollectScreenResolution = false }, 1},
	} {
		site := everything()
		c.off(site)
		out, r := Process(scope(site), &rows)
		if r != nil {
			t.Fatal(r)
		}
		if out.Skipped[SkipCollectionOff] != c.dropped {
			t.Errorf("%s off: %d dropped collection_off, want %d (%v)", name, out.Skipped[SkipCollectionOff], c.dropped, out.Skipped)
		}
	}
	// * Region and city need "full"; with "country" the country is still collected.
	site := everything()
	site.CollectGeoData = "country"
	region := dim("2025-02-01", "region", "BE-VOV")
	region.Parent = str("BE")
	city := dim("2025-02-01", "city", "2797656")
	city.Parent = str("BE")
	out, _ := Process(scope(site), &BatchRows{Dimensions: []DimensionRow{region, city, dim("2025-02-01", "country", "BE")}})
	if out.Skipped[SkipCollectionOff] != 2 || out.Kept.Dimensions != 1 {
		t.Fatalf("geo country only: %v kept %+v", out.Skipped, out.Kept)
	}
	// * With "full", Plausible's region code and GeoNames id resolve through the place-name index
	// * to the names native ingest stores, each under its country (M6).
	out, _ = Process(scope(everything()), &BatchRows{Dimensions: []DimensionRow{region, city}})
	if len(out.Skipped) != 0 || out.Kept.Dimensions != 2 {
		t.Fatalf("region and city: skipped %v, kept %+v", out.Skipped, out.Kept)
	}
	for i, want := range [][2]string{{"Test Region VOV", "BE"}, {"Testville", "BE"}} {
		if got := out.Rows.Dimensions[i]; got.Value != want[0] || got.Parent != want[1] {
			t.Errorf("%s stored as %q under %q, want %q under %q", got.Dimension, got.Value, got.Parent, want[0], want[1])
		}
	}
}

// 🔑 M6-d: a region code or city id resolves through the place-name index; a real one it does not
// hold is stored as Unknown and tallied as a miss, never skipped; and a source's own "no value" —
// empty, "(not set)", or Plausible's city "0" — is Unknown WITHOUT a miss, or the metric would
// count routine non-data instead of a drifted geo database. The pipeline only tallies: the counter
// moves when the route has written the batch (RecordPlaceNameMisses), so Process must leave it be.
func TestDataImportPlaceNamesResolveOrStoreUnknown(t *testing.T) {
	s := scope(everything())
	type want struct {
		value, parent string
		miss          bool
	}
	cases := []struct {
		dimension, value, parent string
		want                     want
	}{
		{"region", "BE-VOV", "BE", want{"Test Region VOV", "BE", false}},
		{"region", "be-vov", "be", want{"Test Region VOV", "BE", false}},    // * any case, both halves
		{"region", "BE-VOV", "", want{"Test Region VOV", "Unknown", false}}, // * the code names its own country
		{"region", "FR-07", "FR", want{"Coarse Region", "FR", false}},
		{"region", "IT-72", "IT", want{"Test Region 72", "IT", false}}, // * a numeric subdivision code
		{"region", "NL-XY", "NL", want{"XY", "NL", false}},             // * no English name: the bare code, as native stores it
		{"city", "2797656", "BE", want{"Testville", "BE", false}},
		{"city", "3169070", "IT", want{"Numerica", "IT", false}},
		// * A resolved name is cleaned like every other stored string (stage 5): the geo database's
		// * text is not the pipeline's to trust. The fixture's ES-ZZ carries a bidi override, a
		// * zero-width space, angle brackets and a tab; its city 9990001 an invalid UTF-8 byte.
		{"region", "ES-ZZ", "ES", want{"Test Region ZZ", "ES", false}},
		{"city", "9990001", "ES", want{"Dirtyville\ufffd", "ES", false}},
		// * A real code or id the index does not hold: Unknown, and a miss.
		{"region", "FR-99", "FR", want{"Unknown", "FR", true}}, // * a second-level subdivision is never a region
		{"region", "BE-ZZZ", "BE", want{"Unknown", "BE", true}},
		{"region", "VOV", "BE", want{"Unknown", "BE", true}}, // * no country prefix
		{"city", "123", "BE", want{"Unknown", "BE", true}},
		{"city", "2960316", "LU", want{"Unknown", "LU", true}}, // * a city with no English name
		{"city", "Ghent", "BE", want{"Unknown", "BE", true}},   // * not an id
		// * A name that cleans to nothing (the fixture's PT-YY and 9990002 are invisible characters
		// * only) leaves nothing to store: Unknown, and a miss, never an empty or invisible value.
		{"region", "PT-YY", "PT", want{"Unknown", "PT", true}},
		{"city", "9990002", "PT", want{"Unknown", "PT", true}},
		// * The source's own "no value": Unknown, never a miss.
		{"city", "0", "US", want{"Unknown", "US", false}},
		{"city", "", "US", want{"Unknown", "US", false}},
		{"city", "(not set)", "US", want{"Unknown", "US", false}},
		{"region", "", "US", want{"Unknown", "US", false}},
		{"region", "(not set)", "", want{"Unknown", "Unknown", false}},
	}
	for i, c := range cases {
		r := dim("2025-02-01", c.dimension, c.value)
		r.Date = str(fmt.Sprintf("2025-02-%02d", i+1))
		r.Parent = str(c.parent)
		before := testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues(c.dimension))
		out, rf := Process(s, &BatchRows{Dimensions: []DimensionRow{r}})
		if rf != nil {
			t.Fatalf("%s %q: refused %+v", c.dimension, c.value, rf)
		}
		if moved := testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues(c.dimension)) - before; moved != 0 {
			t.Errorf("%s %q: Process moved the miss counter by %v; only a written batch may", c.dimension, c.value, moved)
		}
		missed := out.PlaceNameMisses[c.dimension]
		if len(out.Skipped) != 0 || len(out.Rows.Dimensions) != 1 {
			t.Errorf("%s %q: skipped %v, kept %d rows; want one row kept", c.dimension, c.value, out.Skipped, len(out.Rows.Dimensions))
			continue
		}
		got := want{out.Rows.Dimensions[0].Value, out.Rows.Dimensions[0].Parent, missed == 1}
		if got != c.want || (missed != 0 && missed != 1) || len(out.PlaceNameMisses) > 1 {
			t.Errorf("%s %q under %q: stored %q under %q, misses %v; want %q under %q, miss %v",
				c.dimension, c.value, c.parent, got.value, got.parent, out.PlaceNameMisses, c.want.value, c.want.parent, c.want.miss)
		}
	}

	// * RecordPlaceNameMisses is the one place the counter moves: each dimension by its tally.
	out, _ := Process(s, &BatchRows{Dimensions: []DimensionRow{
		dim("2025-02-01", "region", "BE-ZZZ"), dim("2025-02-02", "region", "FR-99"), dim("2025-02-01", "city", "123"),
		dim("2025-02-01", "region", "BE-VOV"), dim("2025-02-02", "city", "0"),
	}})
	region, city := testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("region")),
		testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("city"))
	out.RecordPlaceNameMisses()
	if dr, dc := testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("region"))-region,
		testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("city"))-city; dr != 2 || dc != 1 {
		t.Errorf("recording tallies %v moved region by %v and city by %v, want 2 and 1", out.PlaceNameMisses, dr, dc)
	}
}

// A source whose table has no place-name resolver but does name its places keeps the name as sent;
// a source with no way to name places at all still has its region and city skipped (M6-g).
func TestDataImportPlaceNamesWithoutAResolver(t *testing.T) {
	s := scope(everything())
	s.Vocab = &vocab.Table{PlaceNames: true}
	city := dim("2025-02-01", "city", "Ghent")
	city.Parent = str("BE")
	out, _ := Process(s, &BatchRows{Dimensions: []DimensionRow{city}})
	if len(out.Rows.Dimensions) != 1 || out.Rows.Dimensions[0].Value != "Ghent" || out.Rows.Dimensions[0].Parent != "BE" {
		t.Fatalf("a named city: %+v, skipped %v", out.Rows.Dimensions, out.Skipped)
	}
	for _, v := range []*vocab.Table{nil, {}} {
		s.Vocab = v
		out, _ = Process(s, &BatchRows{Dimensions: []DimensionRow{city, dim("2025-02-01", "region", "BE-VOV")}})
		if want := map[string]int{SkipNeedsPlaceNames: 2}; !reflect.DeepEqual(out.Skipped, want) {
			t.Errorf("vocabulary %+v: skipped %v, want %v", v, out.Skipped, want)
		}
	}
}

// 🔑 M7 gate 5 (design §3.12m7 §4): Fathom's own region and city hooks work through the real
// pipeline, unedited by this milestone, even though UploadEnabled stays false (M7-o) — vocab.For has
// no enablement gate of its own, so vocab.For(sourceid.Fathom) is reachable the moment the table
// lands. A city with a parenthetical suffix is stored cleaned (M7-i's geoip.CleanCityName hook); a
// region passes through unchanged (M7-i's identity passthrough, the nil-regionFn default proven nil-
// safe above); and an empty value of either is Unknown, exactly as it already is for every source
// (normalisePlace's own IsNotSet branch, which this milestone does not touch).
func TestDataImportFathomPlaceNames(t *testing.T) {
	s := scope(everything())
	s.Vocab = vocab.For(sourceid.Fathom)
	if s.Vocab == nil {
		t.Fatal("Fathom has no vocabulary")
	}
	city := dim("2025-02-01", "city", "Islamabad (H 9/1)")
	city.Parent = str("PK")
	region := dim("2025-02-02", "region", "Punjab")
	region.Parent = str("PK")
	out, rf := Process(s, &BatchRows{Dimensions: []DimensionRow{city, region}})
	if rf != nil {
		t.Fatalf("refused: %+v", rf)
	}
	if len(out.Skipped) != 0 || len(out.Rows.Dimensions) != 2 {
		t.Fatalf("city and region: skipped %v, kept %+v", out.Skipped, out.Rows.Dimensions)
	}
	for i, want := range [][2]string{{"Islamabad", "PK"}, {"Punjab", "PK"}} {
		if got := out.Rows.Dimensions[i]; got.Value != want[0] || got.Parent != want[1] {
			t.Errorf("%s stored as %q under %q, want %q under %q", got.Dimension, got.Value, got.Parent, want[0], want[1])
		}
	}
	emptyCity := dim("2025-02-03", "city", "")
	emptyCity.Parent = str("PK")
	emptyRegion := dim("2025-02-04", "region", "")
	emptyRegion.Parent = str("PK")
	out, rf = Process(s, &BatchRows{Dimensions: []DimensionRow{emptyCity, emptyRegion}})
	if rf != nil {
		t.Fatalf("refused: %+v", rf)
	}
	if len(out.Skipped) != 0 || len(out.Rows.Dimensions) != 2 {
		t.Fatalf("empty city and region: skipped %v, kept %+v", out.Skipped, out.Rows.Dimensions)
	}
	for _, got := range out.Rows.Dimensions {
		if got.Value != "Unknown" || got.Parent != "PK" {
			t.Errorf("%s: empty value stored as %q under %q, want Unknown under PK", got.Dimension, got.Value, got.Parent)
		}
	}
}

// Stages 5 and 6: every normaliser stores what native ingest stores.
func TestEachNormaliser(t *testing.T) {
	s := scope(everything())
	values := func(dimension string, in ...string) []string {
		var rows []DimensionRow
		for i, v := range in {
			r := dim("2025-02-01", dimension, v)
			r.Date = str("2025-02-" + string(rune('0'+i/9+1)) + string(rune('0'+i%9+1)))
			rows = append(rows, r)
		}
		out, r := Process(s, &BatchRows{Dimensions: rows})
		if r != nil {
			t.Fatalf("%s: %+v", dimension, r)
		}
		var got []string
		for _, d := range out.Rows.Dimensions {
			got = append(got, d.Value)
		}
		return got
	}
	check := func(dimension string, in []string, want []string) {
		t.Helper()
		if got := values(dimension, in...); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q -> %q, want %q", dimension, in, got, want)
		}
	}
	check("page", []string{"/pricing/", "/a%20b?utm_source=x", "/blog/hello", "/orders/12345", " /x\u200b "},
		[]string{"/pricing", "/a b", "/blog/:slug", "/orders/:id", "/x"})
	check("entry_page", []string{"/blog/hi"}, []string{"/blog/:slug"})
	check("country", []string{"be", "(not set)", "", "ZZ"}, []string{"BE", "Unknown", "Unknown", "Unknown"})
	check("device", []string{"Laptop", "Mobile", "(not set)", "Smart TV"}, []string{"desktop", "mobile", "Unknown", "Smart TV"})
	check("browser", []string{"Microsoft Edge", "Samsung Browser", "", "<Weird> Browser"}, []string{"Edge", "Samsung Internet", "Unknown", "Weird Browser"})
	check("os", []string{"Mac", "GNU/Linux", "iPadOS"}, []string{"macOS", "Linux", "iOS"})
	check("language", []string{"en_us", "EN", "english", ""}, []string{"en-US", "en", "Unknown", "Unknown"})
	check("screen_resolution", []string{"1920x1080", "Desktop", "(not set)"}, []string{"1920x1080", "Unknown", "Unknown"})

	// * Pages that are not site-relative, and pages a rule excludes, are dropped with their reason.
	out, _ := Process(s, &BatchRows{Dimensions: []DimensionRow{
		dim("2025-02-01", "page", "https://evil.example/x"), dim("2025-02-02", "exit_page", "//evil.example"),
		dim("2025-02-03", "page", "/a/../b"), dim("2025-02-04", "page", "(not set)"), dim("2025-02-05", "page", "/admin/users"),
	}})
	if want := map[string]int{SkipInvalidPath: 4, SkipPageRuleExcluded: 1}; !reflect.DeepEqual(out.Skipped, want) {
		t.Fatalf("pages: skipped %v, want %v", out.Skipped, want)
	}

	// * Referrers: Plausible's labels through its vocabulary, then Pulse's convention.
	var rows []AcquisitionRow
	for i, ref := range []string{"Direct / None", "Google", "www.example.com", "Twitter", "news.example.org", "", "linkedin", "Mastodon", "newsletter"} {
		r := acq("2025-02-01", ref)
		r.SrcSource = str(string(rune('a' + i)))
		rows = append(rows, r)
	}
	out, _ = Process(s, &BatchRows{Acquisition: rows})
	var refs []string
	for _, a := range out.Rows.Acquisition {
		refs = append(refs, a.Referrer)
	}
	if want := []string{"Direct", "google.com", "Direct", "t.co", "news.example.org", "Direct", "linkedin.com", "Mastodon", "Newsletter"}; !reflect.DeepEqual(refs, want) {
		t.Fatalf("referrers %q, want %q", refs, want)
	}

	// * UTM tags: a placeholder is no tag; the medium is normalised; src_* stay the source's own words.
	r := acq("2025-02-01", "Google")
	r.UTMSource, r.UTMMedium, r.UTMCampaign = str("newsletter"), str("Paid Social"), str("(not set)")
	r.SrcSource, r.SrcMedium = str("Google"), str("Paid Social")
	out, _ = Process(s, &BatchRows{Acquisition: []AcquisitionRow{r}})
	a := out.Rows.Acquisition[0]
	if *a.UTMSource != "newsletter" || *a.UTMMedium != "paid_social" || a.UTMCampaign != nil || a.SrcSource != "Google" || a.SrcMedium != "Paid Social" {
		t.Fatalf("utm: %+v", a)
	}
}

// TestDataImportTheCapBucketIsNotAValue pins that the browser's (other) row — the cardinality cap's
// bucket (M2-k), not a value of its dimension — is stored as itself for every dimension. The live
// contract run on 27-09-2026 caught the page normaliser dropping it as invalid_path ("(other)" does not
// start with "/"), which lost the folded visitors of every day with more than 1,000 pages, and
// country/screen/language would have merged it into Unknown. Region and city are no exception
// (PULSE-113, M6-i): their bucket was dropped as needs_place_names, and once a place-name resolver
// reads them it would have merged into Unknown. So it holds with a place-name vocabulary, and with
// none at all.
func TestDataImportTheCapBucketIsNotAValue(t *testing.T) {
	for name, vocabulary := range map[string]*vocab.Table{"plausible": vocab.For(sourceid.Plausible), "no vocabulary": nil} {
		s := scope(everything())
		s.Vocab = vocabulary
		for _, dimension := range database.ImportedDimensionNames {
			out, r := Process(s, &BatchRows{Dimensions: []DimensionRow{dim("2025-02-01", dimension, database.DataImportOtherValue)}})
			if r != nil {
				t.Fatalf("%s, %s: refused %+v", name, dimension, r)
			}
			if len(out.Rows.Dimensions) != 1 || out.Rows.Dimensions[0].Value != database.DataImportOtherValue ||
				out.Rows.Dimensions[0].Parent != "" || len(out.Skipped) != 0 {
				t.Errorf("%s, %s: (other) stored as %+v, skipped %v; want one (other) row", name, dimension, out.Rows.Dimensions, out.Skipped)
			}
		}
	}
	s := scope(everything())
	out, _ := Process(s, &BatchRows{Acquisition: []AcquisitionRow{acq("2025-02-01", database.DataImportOtherValue)}})
	if len(out.Rows.Acquisition) != 1 || out.Rows.Acquisition[0].Referrer != database.DataImportOtherValue {
		t.Errorf("acquisition: (other) stored as %+v, skipped %v", out.Rows.Acquisition, out.Skipped)
	}
}

// Stage 6: the length caps apply after normalisation, cut at a rune boundary.
func TestCapsCutAtARuneBoundary(t *testing.T) {
	s := scope(everything())
	s.Site.AutoGroupDynamicPaths = false
	long := "/" + strings.Repeat("é", 1500) // 3001 bytes
	browser := strings.Repeat("é", 150)     // 300 bytes
	r := acq("2025-02-01", "Google")
	r.UTMCampaign = str(strings.Repeat("c", 250))
	r.SrcCampaign = str(strings.Repeat("é", 150))
	out, rf := Process(s, &BatchRows{Dimensions: []DimensionRow{dim("2025-02-01", "page", long), dim("2025-02-01", "browser", browser)},
		Acquisition: []AcquisitionRow{r}})
	if rf != nil {
		t.Fatal(rf)
	}
	for _, d := range out.Rows.Dimensions {
		limit := 200
		if d.Dimension == "page" {
			limit = 2048
		}
		if len(d.Value) > limit || !utf8.ValidString(d.Value) {
			t.Errorf("%s capped to %d bytes (limit %d) or split a rune", d.Dimension, len(d.Value), limit)
		}
		if len(d.Value) < limit-1 {
			t.Errorf("%s cut short: %d bytes", d.Dimension, len(d.Value))
		}
	}
	a := out.Rows.Acquisition[0]
	if len(*a.UTMCampaign) != 200 || len(a.SrcCampaign) != 200 {
		t.Fatalf("utm_campaign %d bytes, src_campaign %d bytes, want 200", len(*a.UTMCampaign), len(a.SrcCampaign))
	}
}

// 🔴 Stage 6: a referrer that is a URL is stored as its host, or as Unknown — never as the URL. The
// red team (PULSE-107) had "http://[::1]/path" stored as "Http://[::1]/path": the port-stripper read
// the last ":" inside an IPv6 literal's brackets as a port, refused the host, and the whole URL fell
// through to the label rule. The same fall-through stored any URL whose host was not a hostname — an
// underscore, or a user:password — scheme, path, query and credentials included.
func TestDataImportReferrerURLIsItsHostOrUnknown(t *testing.T) {
	s := scope(everything())
	want := map[string]string{
		// * IPv6 literals: the host, canonical and bracketed, port and path gone.
		"http://[::1]/path":              "[::1]",
		"http://[::1]:8080/path":         "[::1]",
		"https://[2001:db8::1]/a?b=c":    "[2001:db8::1]",
		"https://[2001:DB8:0:0::1]:443/": "[2001:db8::1]",
		"[2001:db8::1]/landing":          "[2001:db8::1]",
		"http://[::ffff:192.0.2.1]/":     "[::ffff:192.0.2.1]",
		"http://192.0.2.1:8080/x?y=z":    "192.0.2.1",
		// * Not a host: Unknown, never the value as sent.
		"http://[fe80::1%25eth0]/":           "Unknown", // a zone is an interface name
		"http://[192.0.2.1]/":                "Unknown", // IPv4 is never bracketed
		"http://[::1]:99999/":                "Unknown", // not a port
		"http://[zzz]/":                      "Unknown",
		"https://bad_host.com/p?token=x":     "Unknown",
		"https://user:secret@evil.com/x":     "Unknown", // credentials are never stored
		"https://google.com@evil.com/":       "Unknown",
		"ftp:///no-host":                     "Unknown",
		"bad_host.com/reset?token=secret":    "Unknown", // a host and a path, no scheme
		"https://www.google.com/search?q=hi": "google.com",
		"https://example.com/":               "Direct", // the site's own host
	}
	var rows []AcquisitionRow
	for in := range want {
		r := acq("2025-02-01", in)
		r.SrcSource = str(in) // * one tuple per input: src_source is in the key
		rows = append(rows, r)
	}
	out, rf := Process(s, &BatchRows{Acquisition: rows})
	if rf != nil {
		t.Fatalf("refused: %+v", rf)
	}
	if len(out.Rows.Acquisition) != len(want) {
		t.Fatalf("%d rows stored, want %d (skipped %v)", len(out.Rows.Acquisition), len(want), out.Skipped)
	}
	for _, a := range out.Rows.Acquisition {
		in := a.SrcSource
		if a.Referrer != want[in] {
			t.Errorf("referrer %q stored as %q, want %q", in, a.Referrer, want[in])
		}
		if strings.Contains(a.Referrer, "://") || strings.ContainsAny(a.Referrer, "@?#/") {
			t.Errorf("referrer %q stored as %q: a URL's scheme, credentials, path or query reached the column", in, a.Referrer)
		}
		// * A stored value, normalised again, is itself: the column holds only the convention's values.
		if again := s.normaliseReferrer(a.Referrer); again != a.Referrer {
			t.Errorf("stored %q normalises again to %q", a.Referrer, again)
		}
	}
}

// The create request's shape and source (M2-h(1), M2-r).
func TestValidateCreate(t *testing.T) {
	valid := func() *CreateRequest {
		return &CreateRequest{Source: str("plausible"), SourceTimezone: str("Europe/Brussels"), RangeStart: str("2025-01-01"),
			RangeEnd: str("2025-01-31"), Plan: []PlanStep{{Start: str("2025-01-01"), End: str("2025-01-31"), Parts: func() *int { v := 1; return &v }()}},
			Fingerprint: str(strings.Repeat("a1", 32)), Totals: &Totals{Rows: &TotalRows{Daily: n(31), Monthly: n(0), Dimensions: n(0), Acquisition: n(0)},
				Visitors: n(10), Pageviews: n(20)}, Skipped: map[string]int64{"bot_row": 2}, VisitsAreVisitors: no()}
	}
	c, r := ValidateCreate(valid())
	if r != nil || c.Kind != sourceid.KindUploadAggregate || len(c.Steps) != 1 || c.Steps[0].Parts != 1 {
		t.Fatalf("valid: %+v %+v", c, r)
	}
	var flags map[string]any
	if err := json.Unmarshal(c.Upload, &flags); err != nil || flags["fingerprint"] != strings.Repeat("a1", 32) ||
		flags["visits_are_visitors"] != false || flags["skipped"].(map[string]any)["bot_row"] != float64(2) {
		t.Fatalf("flags.upload = %s", c.Upload)
	}
	for name, c := range map[string]struct {
		mut    func(*CreateRequest)
		status int
		code   string
	}{
		"no plan":              {func(r *CreateRequest) { r.Plan = nil }, 400, CodeInvalidPlan},
		"no totals":            {func(r *CreateRequest) { r.Totals = nil }, 400, CodeInvalidPlan},
		"no skipped":           {func(r *CreateRequest) { r.Skipped = nil }, 400, CodeInvalidPlan},
		"no visits_are":        {func(r *CreateRequest) { r.VisitsAreVisitors = nil }, 400, CodeInvalidPlan},
		"fathom (not enabled)": {func(r *CreateRequest) { r.Source = str("fathom") }, 422, CodeSourceNotEnabled},
		"ga4 (not an upload)":  {func(r *CreateRequest) { r.Source = str("ga4") }, 422, CodeSourceNotEnabled},
		"an unknown source":    {func(r *CreateRequest) { r.Source = str("shinystat") }, 422, CodeSourceNotEnabled},
		"a range backwards":    {func(r *CreateRequest) { r.RangeStart, r.RangeEnd = str("2025-02-01"), str("2025-01-01") }, 400, CodeInvalidPlan},
		"a bad day":            {func(r *CreateRequest) { r.RangeEnd = str("2025-02-30") }, 400, CodeInvalidPlan},
		"an upper-case print":  {func(r *CreateRequest) { r.Fingerprint = str(strings.Repeat("A1", 32)) }, 400, CodeInvalidPlan},
		"a short print":        {func(r *CreateRequest) { r.Fingerprint = str("abc") }, 400, CodeInvalidPlan},
		"a skip key":           {func(r *CreateRequest) { r.Skipped = map[string]int64{"Bad-Key": 1} }, 400, CodeInvalidPlan},
		"33 skip keys": {func(r *CreateRequest) {
			r.Skipped = map[string]int64{}
			for i := 0; i < 33; i++ {
				r.Skipped["r"+strings.Repeat("x", i)] = 1
			}
		}, 400, CodeInvalidPlan},
		"a negative skip":      {func(r *CreateRequest) { r.Skipped = map[string]int64{"bot_row": -1} }, 400, CodeInvalidPlan},
		"a negative total":     {func(r *CreateRequest) { r.Totals.Visitors = n(-1) }, 400, CodeInvalidPlan},
		"a step with no parts": {func(r *CreateRequest) { r.Plan[0].Parts = nil }, 400, CodeInvalidPlan},
	} {
		req := valid()
		c.mut(req)
		_, r := ValidateCreate(req)
		if r == nil || r.Status != c.status || r.Code != c.code {
			t.Errorf("%s: %+v, want %d %s", name, r, c.status, c.code)
		}
	}
}

func TestCheckSourceTimezone(t *testing.T) {
	site := &database.Site{Timezone: "Europe/Brussels"}
	for tz, ok := range map[string]bool{"America/New_York": true, "UTC": true, "": false, "Local": false, "Mars/Olympus": false} {
		loc, r := CheckSourceTimezone(tz, sourceid.KindUploadAggregate, site)
		if ok != (r == nil) || (ok && loc.String() != tz) {
			t.Errorf("aggregate %q: %v %+v", tz, loc, r)
		}
		if r != nil && (r.Status != http.StatusUnprocessableEntity || r.Code != CodeBadSourceTimezone) {
			t.Errorf("%q: %+v", tz, r)
		}
	}
	if _, r := CheckSourceTimezone("America/New_York", sourceid.KindUploadRaw, site); r == nil || r.Code != CodeBadSourceTimezone {
		t.Error("a raw upload's days are the site's: another zone must be refused")
	}
	if _, r := CheckSourceTimezone("Europe/Brussels", sourceid.KindUploadRaw, site); r != nil {
		t.Errorf("the site's zone: %+v", r)
	}
	if _, r := CheckSourceTimezone("UTC", sourceid.KindUploadRaw, &database.Site{}); r != nil {
		t.Errorf("an unset site zone is UTC: %+v", r)
	}
}

// The window: the history floor, and the day before Pulse first measured on the SOURCE's calendar.
func TestComputeWindow(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	now := time.Date(2026, 9, 27, 3, 0, 0, 0, time.UTC) // still the 26th in New York
	site := &database.Site{Timezone: "UTC", DataRetentionMonths: 6}
	w := ComputeWindow(site, ny, now, nil)
	if w.From == nil || *w.From != "2026-03-27" || w.Through == nil || *w.Through != "2026-09-25" {
		t.Fatalf("no native: %v %v", deref(w.From), deref(w.Through))
	}
	native := time.Date(2026, 5, 1, 2, 0, 0, 0, time.UTC) // 30 April in New York
	if w = ComputeWindow(site, ny, now, &native); *w.Through != "2026-04-29" {
		t.Fatalf("through = %s, want the day before 30 April", *w.Through)
	}
	if !w.Contains("2026-03-27", "2026-04-29") || w.Contains("2026-03-26", "2026-04-01") || w.Contains("2026-04-01", "2026-04-30") {
		t.Fatal("Contains")
	}
	early := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if w = ComputeWindow(site, ny, now, &early); w.From != nil || w.Through != nil || w.Contains("2025-01-01", "2025-01-01") {
		t.Fatalf("nothing importable must be null/null: %v %v", deref(w.From), deref(w.Through))
	}
	forever := &database.Site{Timezone: "UTC"}
	if w = ComputeWindow(forever, ny, now, nil); w.From != nil || w.Through == nil || !w.Contains("2001-01-01", "2026-09-25") {
		t.Fatalf("keep forever: %v %v", deref(w.From), deref(w.Through))
	}
	if NativeDay(&native, ny) != "2026-04-30" || NativeDay(nil, ny) != "" {
		t.Fatal("NativeDay")
	}
}

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// Every dimension of migration 195's enum has a collection gate and a normaliser, so the stage-6
// switch can never meet one it does not handle.
func TestEveryDimensionHasAGateAndANormaliser(t *testing.T) {
	s := scope(everything())
	s.Vocab = nil
	for _, d := range database.ImportedDimensionNames {
		if dimensionCollected[d] == nil {
			t.Errorf("dimension %q has no collection gate", d)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("dimension %q has no normaliser: %v", d, r)
				}
			}()
			s.normaliseDimension(d, "/x", "")
		}()
	}
}
