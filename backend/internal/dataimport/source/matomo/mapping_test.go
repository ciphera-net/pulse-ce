package matomo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// The real capture's window: nine days, Europe/Brussels (testdata/README.md).
const capFrom, capThrough = "2026-09-19", "2026-09-27"

// capturedStep is the real capture as the eighteen answers of one step over its whole window.
func capturedStep(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = capture(t, strings.ReplaceAll(r.method, ".", "_")+".json")
	}
	return raw
}

func decodedCapture(t *testing.T) *stepReports {
	t.Helper()
	d, err := decodeStep(capturedStep(t), capFrom, capThrough)
	if err != nil {
		t.Fatalf("the real capture does not decode: %v", err)
	}
	return d
}

type dimRow struct {
	visitors          int64
	visits, pageviews *int64
}

func mappedDims(m mappedStep) map[dimKey]dimRow {
	out := map[dimKey]dimRow{}
	for _, r := range m.rows.Dimensions {
		out[dimKey{*r.Date, *r.Dimension, *r.Parent, *r.Value}] = dimRow{*r.Visitors, r.Visits, r.Pageviews}
	}
	return out
}

// 🔴 GATE 4 (M10-e), re-derived from the real capture rather than from the spec's description of it.
// §3.12m10 says 11 of getEntryPageUrls' 60 rows and 16 of getExitPageUrls' 64 carry counts that
// getPageUrls lacks. Measured row by row, they do not: those rows carry NO entry (exit) count in EITHER
// report — they were nobody's entry (exit) that day — while every counted row is identical in both
// (49 entry rows, 48 exit rows). So the gate is held to what is true: every counted row of the entry
// and exit reports is imported with its own count, a count-less row is not a row of the dimension, and
// each day's imported entries and exits add up to its visits, as every visit has one of each.
//
// MUTATION CHECK: import count-less rows (as 0) and the count-less assertion fails; drop the
// dedicated reports for getPageUrls' fields and nothing here changes on this small capture — which is
// why the dedicated reports stay: each is its own 500-row archive (see mapStep).
func TestDataImportMatomoEntryAndExitPagesComeFromTheirOwnReports(t *testing.T) {
	d := decodedCapture(t)
	m := mapStep(d)
	got := mappedDims(m)

	pages := map[[2]string]pageRow{}
	for date, rows := range d.pages {
		for _, r := range rows {
			pages[[2]string{date, r.Label.str()}] = r
		}
	}
	for _, side := range []struct {
		dimension          string
		days               map[string][]pageRow
		own, onPages       func(pageRow) *matomoNumber
		counted, countless int
	}{
		{"entry_page", d.entries, func(r pageRow) *matomoNumber { return r.EntryNbVisits },
			func(r pageRow) *matomoNumber { return r.EntryNbVisits }, 49, 11},
		{"exit_page", d.exits, func(r pageRow) *matomoNumber { return r.ExitNbVisits },
			func(r pageRow) *matomoNumber { return r.ExitNbVisits }, 48, 16},
	} {
		counted, countless := 0, 0
		perDay := map[string]int64{}
		for date, rows := range side.days {
			for _, r := range rows {
				row, imported := got[dimKey{date, side.dimension, "", r.Label.str()}]
				own := side.own(r)
				if own == nil {
					countless++
					if onPages := side.onPages(pages[[2]string{date, r.Label.str()}]); onPages != nil {
						t.Errorf("%s %s %q: count-less in its own report but %d on getPageUrls", side.dimension, date, r.Label.str(), *onPages)
					}
					if imported {
						t.Errorf("%s %s %q has no count and was imported", side.dimension, date, r.Label.str())
					}
					continue
				}
				counted++
				if !imported || row.visits == nil || *row.visits != int64(*own) {
					t.Errorf("%s %s %q: imported %v %+v, want the report's own %d", side.dimension, date, r.Label.str(), imported, row, *own)
					continue
				}
				if row.pageviews != nil {
					t.Errorf("%s %s %q: pageviews %d, want none (entry_nb_actions is not a pageview count)", side.dimension, date, r.Label.str(), *row.pageviews)
				}
				perDay[date] += *row.visits
			}
		}
		if counted != side.counted || countless != side.countless {
			t.Errorf("%s: %d counted and %d count-less rows, the capture holds %d and %d", side.dimension, counted, countless, side.counted, side.countless)
		}
		for date, s := range d.summary {
			if perDay[date] != int64(s.NbVisits) {
				t.Errorf("%s %s: %d imported, %d visits: every visit has exactly one", side.dimension, date, perDay[date], s.NbVisits)
			}
		}
	}
}

// The mapping's Matomo-specific rules, each on the real capture's own rows (M10-f).
func TestDataImportMatomoMappingOnTheRealCapture(t *testing.T) {
	m := mapStep(decodedCapture(t))
	got := mappedDims(m)

	// * Daily: visitors/visits from VisitsSummary.get, pageviews from Actions.get's nb_pageviews.
	var day19 *int64
	for _, r := range m.rows.Daily {
		if *r.Date == "2026-09-19" {
			if *r.Visitors != 8 || *r.Visits != 8 || *r.Pageviews != 21 || *r.SrcBounces != 1 || *r.SrcEngagementSeconds != 1577 {
				t.Errorf("2026-09-19 daily = %d/%d/%d bounces %d engaged %d, want 8/8/21, 1, 1577",
					*r.Visitors, *r.Visits, *r.Pageviews, *r.SrcBounces, *r.SrcEngagementSeconds)
			}
			day19 = r.Visits
		}
	}
	if day19 == nil || len(m.rows.Daily) != 9 {
		t.Fatalf("want 9 daily rows including 2026-09-19, got %d", len(m.rows.Daily))
	}

	for _, c := range []struct {
		key      dimKey
		visitors int64
	}{
		// * "xx", Matomo's no-language placeholder, is Unknown, not a language.
		{dimKey{"2026-09-19", "language", "", ingestnorm.Unknown}, 5},
		{dimKey{"2026-09-19", "language", "", "nl-be"}, 2},
		// * Device by its segment key; the unsegmented row is Matomo's "Unknown".
		{dimKey{"2026-09-19", "device", "", "desktop"}, 3},
		{dimKey{"2026-09-19", "device", "", "smartphone"}, 2},
		{dimKey{"2026-09-19", "device", "", "unknown"}, 1},
		// * Browser: UNK is Unknown by its code; the rest by DeviceDetector's name.
		{dimKey{"2026-09-19", "browser", "", ingestnorm.Unknown}, 1},
		{dimKey{"2026-09-19", "browser", "", "Chrome Mobile"}, 2},
		// * OS: the name without its version; iPadOS's IPA row is labelled iOS too and folds with it.
		{dimKey{"2026-09-19", "os", "", "Android"}, 2},
		{dimKey{"2026-09-19", "os", "", "GNU/Linux"}, 1},
		// * Places: a city's name as Matomo gives it (the pipeline cleans it), under its country.
		{dimKey{"2026-09-19", "city", "jp", "Fujisawa (Endō)"}, 2},
		{dimKey{"2026-09-19", "country", "", "jp"}, 2},
	} {
		if row, ok := got[c.key]; !ok || row.visitors != c.visitors {
			t.Errorf("%+v = %+v (present %v), want %d visitors", c.key, row, ok, c.visitors)
		}
	}
	// * getType's fourteen zero-visit categories are not rows.
	if _, ok := got[dimKey{"2026-09-19", "device", "", "camera"}]; ok {
		t.Error("a zero-visit device type was imported")
	}
	// * The Bot OS row is never imported under any value, and is counted.
	for k := range got {
		if k.dimension == "os" && strings.EqualFold(k.value, "bot") {
			t.Errorf("a Bot row was imported: %+v", k)
		}
	}
	if m.skipped[skipBotRow] == 0 || !m.flags[FlagBotRow] {
		t.Errorf("the Bot rows were not counted: skipped %v flags %v", m.skipped, m.flags)
	}

	acq := map[acqKey]int64{}
	utm := map[acqKey]string{}
	for _, r := range m.rows.Acquisition {
		k := acqKey{*r.Date, *r.Referrer, *r.SrcSource, *r.SrcMedium, *r.SrcCampaign}
		acq[k] = *r.Visits
		if r.UTMCampaign != nil {
			utm[k] = *r.UTMCampaign
		}
		if *r.Pageviews != 0 {
			t.Errorf("%+v carries pageviews %d: Matomo measures none per referrer", k, *r.Pageviews)
		}
	}
	for k, want := range map[acqKey]int64{
		{"2026-09-19", "", "", "", ""}:                                   1, // Direct Entry
		{"2026-09-19", "http://bing.com", "Bing", "", ""}:                2, // the row's own address first
		{"2026-09-21", "linkedin.com", "LinkedIn", "", ""}:               1,
		{"2026-09-20", "example-blog.test", "example-blog.test", "", ""}: 1, // Referrers_Website, not the label
		{"2026-09-19", "", "", "", "fall-launch"}:                        3, // a campaign: Direct, named
	} {
		if acq[k] != want {
			t.Errorf("acquisition %+v = %d, want %d (have %v)", k, acq[k], want, acq)
		}
	}
	if utm[acqKey{"2026-09-19", "", "", "", "fall-launch"}] != "fall-launch" {
		t.Error("a campaign row must carry its name as utm_campaign")
	}
	if len(m.flags) != 1 {
		t.Errorf("flags %v: the capture has no summary row and every uniques count", m.flags)
	}
}

// The whole step through the server pipeline, on the real capture, into what is stored: the rules
// Pulse applies to every source reach Matomo's rows too.
func TestDataImportMatomoStepThroughThePipeline(t *testing.T) {
	m := mapStep(decodedCapture(t))
	s := &stepScope{site: everythingSite(), loc: mustLoc(t, "Europe/Brussels"), from: capFrom, through: capThrough,
		now: time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)}
	out, refusal := processRows(s, m.rows)
	if refusal != nil {
		t.Fatalf("the pipeline refused the real capture: %s", refusal.Message)
	}
	stored := map[dimKey]int{}
	for _, r := range out.Rows.Dimensions {
		stored[dimKey{r.Date, r.Dimension, r.Parent, r.Value}] += r.Visitors
	}
	for k, want := range map[dimKey]int{
		{"2026-09-19", "city", "JP", "Fujisawa"}:           2, // geoip.CleanCityName, country upper-cased
		{"2026-09-19", "country", "", "JP"}:                2,
		{"2026-09-19", "language", "", "Unknown"}:          5,
		{"2026-09-19", "language", "", "nl-BE"}:            2,
		{"2026-09-19", "device", "", "desktop"}:            4, // desktop 3 + Matomo's Unknown 1
		{"2026-09-19", "device", "", "mobile"}:             2,
		{"2026-09-19", "browser", "", "Chrome"}:            4, // Chrome 2 + Chrome Mobile 2
		{"2026-09-19", "browser", "", "Safari"}:            2, // Mobile Safari
		{"2026-09-19", "os", "", "Linux"}:                  1,
		{"2026-09-19", "screen_resolution", "", "Unknown"}: 5, // Matomo's lower-case "unknown"
	} {
		if stored[k] != want {
			t.Errorf("stored %+v = %d, want %d", k, stored[k], want)
		}
	}
	referrers := map[string]int{}
	for _, r := range out.Rows.Acquisition {
		referrers[r.Referrer] += r.Visits
	}
	for _, host := range []string{"bing.com", "google.com", "facebook.com", "linkedin.com", "example-blog.test", "Direct"} {
		if referrers[host] == 0 {
			t.Errorf("no acquisition stored under %q: %v", host, referrers)
		}
	}
	// * Page paths are site-relative, the query dropped, the trailing slash trimmed.
	for _, r := range out.Rows.Dimensions {
		if (r.Dimension == "page" || r.Dimension == "entry_page") && (strings.Contains(r.Value, "?") || !strings.HasPrefix(r.Value, "/")) {
			t.Errorf("%s stored as %q", r.Dimension, r.Value)
		}
	}
}

// The pipeline's gates apply to a pulled step: a site that collects no page paths imports none.
func TestDataImportMatomoStepHonoursTheSitesCollectionSettings(t *testing.T) {
	site := everythingSite()
	site.CollectPagePaths, site.CollectGeoData = false, "country"
	m := mapStep(decodedCapture(t))
	s := &stepScope{site: site, loc: time.UTC, from: capFrom, through: capThrough, now: time.Now()}
	out, refusal := processRows(s, m.rows)
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	for _, r := range out.Rows.Dimensions {
		switch r.Dimension {
		case "page", "entry_page", "exit_page", "region", "city":
			t.Fatalf("%s was imported for a site that does not collect it", r.Dimension)
		}
	}
	if out.Skipped["collection_off"] == 0 {
		t.Error("the gated rows were not counted")
	}
}

// Matomo's archive-cap summary rows ("Others", "/blog/ - Others", no segment and no url, measured with
// the caps lowered on the live instance) are imported as the (other) row, never dropped as a path or
// read as a value.
func TestDataImportMatomoSummaryRowsAreTheOtherRow(t *testing.T) {
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = json.RawMessage(`{"2026-09-26":[]}`)
	}
	raw[mBrowsers] = json.RawMessage(`{"2026-09-26":[{"label":"Chrome","nb_visits":3,"nb_uniq_visitors":3,"segment":"browserCode==CH"},{"label":"Others","nb_visits":39,"nb_uniq_visitors":39}]}`)
	raw[mOSVersions] = json.RawMessage(`{"2026-09-26":[{"label":"Andere","nb_visits":25,"nb_uniq_visitors":25}]}`)
	raw[mPages] = json.RawMessage(`{"2026-09-26":[{"label":"/ua/ - Others","nb_visits":45,"nb_uniq_visitors":45,"nb_hits":45,"segment":"pageUrl=^https%253A"},{"label":"/ua/0","url":"https://x.test/ua/0","nb_visits":1,"nb_uniq_visitors":1,"nb_hits":1}]}`)
	raw[mSearch] = json.RawMessage(`{"2026-09-26":[{"label":"Others","nb_visits":4,"nb_uniq_visitors":4}]}`)
	d, err := decodeStep(raw, "2026-09-26", "2026-09-26")
	if err != nil {
		t.Fatal(err)
	}
	m := mapStep(d)
	got := mappedDims(m)
	for _, k := range []dimKey{
		{"2026-09-26", "browser", "", database.DataImportOtherValue},
		{"2026-09-26", "os", "", database.DataImportOtherValue},
		{"2026-09-26", "page", "", database.DataImportOtherValue},
	} {
		if _, ok := got[k]; !ok {
			t.Errorf("%+v missing: %v", k, got)
		}
	}
	found := false
	for _, r := range m.rows.Acquisition {
		found = found || *r.Referrer == database.DataImportOtherValue
	}
	if !found || !m.flags[FlagOtherRow] {
		t.Errorf("the search summary row is not the (other) acquisition row, or no flag: %v", m.flags)
	}
	out, refusal := processRows(&stepScope{site: everythingSite(), loc: time.UTC, from: "2026-09-26", through: "2026-09-26", now: time.Now()}, m.rows)
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	if out.Skipped["invalid_path"] != 0 {
		t.Error("a page summary row was dropped as an invalid path")
	}
}

// An instance that disabled day-level unique visitors reports visits alone: visitors are visits, and
// the step says so.
func TestDataImportMatomoVisitsStandInForMissingUniques(t *testing.T) {
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = json.RawMessage(`{"2026-09-26":[]}`)
	}
	raw[mVisitsSummary] = json.RawMessage(`{"2026-09-26":{"nb_visits":7,"bounce_count":1,"sum_visit_length":90}}`)
	raw[mCountries] = json.RawMessage(`{"2026-09-26":[{"label":"Belgium","code":"be","nb_visits":"7","segment":"countryCode==be"}]}`)
	d, err := decodeStep(raw, "2026-09-26", "2026-09-26")
	if err != nil {
		t.Fatal(err)
	}
	m := mapStep(d)
	if *m.rows.Daily[0].Visitors != 7 || !m.flags[FlagVisitorsAreVisits] {
		t.Fatalf("visitors %d, flags %v", *m.rows.Daily[0].Visitors, m.flags)
	}
}

// A report answering a day outside the step, or a key that is not a day, is not the report asked for.
func TestDataImportMatomoAReportOutsideTheStepIsRefused(t *testing.T) {
	for _, body := range []string{`{"2026-09-25":[]}`, `{"result":"error","message":"x"}`, `[1,2]`, `{"2026-9-1":[]}`} {
		raw := map[string]json.RawMessage{}
		for _, r := range reports {
			raw[r.method] = json.RawMessage(`{"2026-09-26":[]}`)
		}
		raw[mCountries] = json.RawMessage(body)
		if _, err := decodeStep(raw, "2026-09-26", "2026-09-26"); err == nil {
			t.Errorf("%s decoded", body)
		}
	}
}

// The OS name is the label without the version its segment names.
func TestDataImportMatomoOSName(t *testing.T) {
	for label, want := range map[string]string{
		"iOS 17.4|operatingSystemCode==IOS;operatingSystemVersion==17.4":             "iOS",
		"Nintendo Switch|operatingSystemCode==WII;operatingSystemVersion==Switch":    "Nintendo",
		"GNU/Linux|operatingSystemCode==LIN;operatingSystemVersion==":                "GNU/Linux",
		"Chrome OS 14541.0|operatingSystemCode==COS;operatingSystemVersion==14541.0": "Chrome OS",
		"Windows Phone 10.0|operatingSystemCode==WPH;operatingSystemVersion==10.0":   "Windows Phone",
	} {
		l, seg, _ := strings.Cut(label, "|")
		if got := osName(dimensionRow{Label: matomoString(l), Segment: &seg}); got != want {
			t.Errorf("osName(%q) = %q, want %q", l, got, want)
		}
	}
}

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// 🔴 GATE 3 (the decoder half): every count in every real capture — self-hosted and the public demo —
// decodes through matomoNumber to exactly the digits Matomo wrote, number or string, with zero errors;
// and every report file decodes into the adapter's own structs.
func TestDataImportMatomoEveryRealCaptureRoundTrips(t *testing.T) {
	counts := 0
	for _, dir := range []string{"self-hosted", "demo"} {
		files, _ := filepath.Glob(filepath.Join("testdata", dir, "*.json"))
		if len(files) == 0 {
			t.Fatalf("no captures in %s", dir)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var v any
			dec := json.NewDecoder(strings.NewReader(string(b)))
			dec.UseNumber()
			if err := dec.Decode(&v); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			walkCounts(t, f, v, &counts)
		}
	}
	if counts < 5000 {
		t.Fatalf("only %d counts round-tripped: the walk is not reading the captures", counts)
	}
	for _, r := range reports {
		name := strings.ReplaceAll(r.method, ".", "_") + ".json"
		raw := capture(t, name)
		var err error
		switch r.method {
		case mVisitsSummary:
			_, err = decodeObjects[visitsSummaryDay](r.method, raw, capFrom, capThrough)
		case mActions:
			_, err = decodeObjects[actionsDay](r.method, raw, capFrom, capThrough)
		case mPages, mEntryPages, mExitPages:
			_, err = decodeRows[pageRow](r.method, raw, capFrom, capThrough)
		default:
			_, err = decodeRows[dimensionRow](r.method, raw, capFrom, capThrough)
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"SitesManager_getSitesWithAtLeastViewAccess.json"} {
		var sites []siteRow
		if err := json.Unmarshal(capture(t, name), &sites); err != nil || len(sites) != 1 || sites[0].IDSite != 1 {
			t.Errorf("%s: %v %+v", name, err, sites)
		}
	}
}

// countFields are the captures' count fields the adapter could read; every one must round-trip.
func isCountField(k string) bool {
	return strings.HasPrefix(k, "nb_") || strings.HasPrefix(k, "entry_nb_") || strings.HasPrefix(k, "exit_nb_") ||
		k == "bounce_count" || k == "sum_visit_length" || k == "sum_time_spent" || k == "idsite" || k == "referrer_type" ||
		k == "entry_bounce_count" || k == "entry_sum_visit_length" || k == "max_actions" || k == "hits"
}

func walkCounts(t *testing.T, file string, v any, counts *int) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := x[k]
			if isCountField(k) {
				var text string
				switch c := child.(type) {
				case json.Number:
					text = c.String()
				case string:
					text = c
				default:
					walkCounts(t, file, child, counts)
					continue
				}
				if strings.ContainsAny(text, ".eE-") {
					// * A rate (nb_actions_per_visit 2.6) is not a count the adapter reads.
					continue
				}
				b, _ := json.Marshal(child)
				var n matomoNumber
				if err := json.Unmarshal(b, &n); err != nil {
					t.Errorf("%s: %s = %s does not decode: %v", file, k, b, err)
					continue
				}
				if strconv.FormatInt(int64(n), 10) != strings.TrimLeft(text, "0") && !(text == "0" && n == 0) {
					t.Errorf("%s: %s = %s decoded to %d", file, k, b, n)
				}
				*counts++
				continue
			}
			walkCounts(t, file, child, counts)
		}
	case []any:
		for _, c := range x {
			walkCounts(t, file, c, counts)
		}
	}
}

// Matomo's Unknown region and city rows carry NO segment, codes "xx" and a name translated into the
// token owner's language — the shapes a live 5.14.0 answered for a visit with no geolocation (27-09-2026).
// They are Unknown, not the (other) row and not a place named "Unbekannt"; the summary row, with no
// codes at all, stays (other).
func TestDataImportMatomoUnknownPlacesAreUnknown(t *testing.T) {
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = json.RawMessage(`{"2026-09-27":[]}`)
	}
	raw[mRegions] = json.RawMessage(`{"2026-09-27":[{"label":"Unbekannt","nb_uniq_visitors":1,"nb_visits":1,"region":"xx","country":"xx","country_name":"Unbekannt","region_name":"Unbekannt"},
		{"label":"Andere","nb_uniq_visitors":4,"nb_visits":4}]}`)
	raw[mCities] = json.RawMessage(`{"2026-09-27":[{"label":"Unbekannt","nb_uniq_visitors":1,"nb_visits":1,"city_name":"Unbekannt","city":"xx","region":"xx","country":"xx"}]}`)
	raw[mCountries] = json.RawMessage(`{"2026-09-27":[{"label":"Unbekannt","nb_uniq_visitors":1,"nb_visits":1,"code":"xx","segment":"countryCode==xx"}]}`)
	d, err := decodeStep(raw, "2026-09-27", "2026-09-27")
	if err != nil {
		t.Fatal(err)
	}
	m := mapStep(d)
	out, refusal := processRows(&stepScope{site: everythingSite(), loc: time.UTC, from: "2026-09-27", through: "2026-09-27", now: time.Now()}, m.rows)
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	stored := map[[2]string]int{}
	for _, r := range out.Rows.Dimensions {
		stored[[2]string{r.Dimension, r.Value}] += r.Visitors
	}
	for k, want := range map[[2]string]int{{"region", "Unknown"}: 1, {"city", "Unknown"}: 1, {"country", "Unknown"}: 1,
		{"region", database.DataImportOtherValue}: 4} {
		if stored[k] != want {
			t.Errorf("%v = %d, want %d (stored %v)", k, stored[k], want, stored)
		}
	}
	for k := range stored {
		if k[1] == "Unbekannt" {
			t.Errorf("a translated Unknown was stored as a place: %v", k)
		}
	}
}
