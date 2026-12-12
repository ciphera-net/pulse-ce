package matomo

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// browserOnlyStep is a one-day step whose only non-empty report is getBrowsers, read from testdata/inapp.
func browserOnlyStep(t *testing.T, file string) mappedStep {
	t.Helper()
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = json.RawMessage(`{"2026-09-26":[]}`)
	}
	raw[mBrowsers] = capture(t, "../inapp/"+file)
	d, err := decodeStep(raw, "2026-09-26", "2026-09-26")
	if err != nil {
		t.Fatalf("%s does not decode: %v", file, err)
	}
	return mapStep(d)
}

// 🔴 GATE 5 (M10-g) through the MAPPING, not the vocabulary table alone. getBrowsers writes a segment
// only for a browser whose stored code is one of DeviceDetector's two-letter codes; an in-app browser
// is stored under its app name, so its row carries NO segment (Matomo's DevicesDetection API,
// AddSegmentValue; measured live on 5.14.0, 28-09-2026: Facebook, Instagram, TikTok, … have no
// "segment" key). Reading "no segment" as the archive-cap summary row filed all ten of native's
// in-app browsers under (other) with a false "row cap" flag. testdata/inapp holds the real answer
// for the gate site's day, uncapped and with the archive cap lowered to 5.
//
// MUTATION CHECK: restore `case !ok: value = b.other()` in mapTechnology's browser loop and the
// in-app rows below are (other); stop reading the English "Others" label and the capped capture's
// summary row is imported as a browser named "Others".
func TestDataImportMatomoInAppBrowsersAreNotTheOtherRow(t *testing.T) {
	m := browserOnlyStep(t, "DevicesDetection_getBrowsers.json")
	if m.flags[FlagOtherRow] {
		t.Error("an uncapped day raised the (other) flag")
	}
	out, refusal := processRows(&stepScope{site: everythingSite(), loc: time.UTC, from: "2026-09-26", through: "2026-09-26", now: time.Now()}, m.rows)
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	stored := map[string]int{}
	for _, r := range out.Rows.Dimensions {
		if r.Dimension == "browser" {
			stored[r.Value] += r.Visitors
		}
	}
	for native, want := range map[string]int{
		"Facebook Browser": 2, "Instagram Browser": 2, "TikTok Browser": 2, "Threads Browser": 1,
		"Snapchat Browser": 1, "Twitter Browser": 1, "LinkedIn Browser": 1, "Pinterest Browser": 1,
		"WeChat Browser": 1, "Line Browser": 1,
	} {
		if stored[native] != want {
			t.Errorf("%s stored with %d visitors, want %d (all: %v)", native, stored[native], want, stored)
		}
	}
	if n := stored[database.DataImportOtherValue]; n != 0 {
		t.Errorf("%d visitors filed under (other) on a day no cap truncated", n)
	}

	capped := browserOnlyStep(t, "DevicesDetection_getBrowsers_capped.json")
	got := mappedDims(capped)
	if r, ok := got[dimKey{"2026-09-26", "browser", "", database.DataImportOtherValue}]; !ok || r.visitors != 34 || !capped.flags[FlagOtherRow] {
		t.Errorf("the capped day's summary row is not the (other) row of 34: %v, flags %v", got, capped.flags)
	}
	if _, ok := got[dimKey{"2026-09-26", "browser", "", "Others"}]; ok {
		t.Error("the summary row was imported as a browser named Others")
	}
}

// A getBrowsers row with no segment and the label "Unknown" is Matomo's Unknown for an empty stored
// code (getBrowserName), not a browser named Unknown and not the summary row.
func TestDataImportMatomoAnUnsegmentedUnknownBrowserIsUnknown(t *testing.T) {
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = json.RawMessage(`{"2026-09-26":[]}`)
	}
	raw[mBrowsers] = json.RawMessage(`{"2026-09-26":[{"label":"Unknown","nb_visits":2,"nb_uniq_visitors":2}]}`)
	d, err := decodeStep(raw, "2026-09-26", "2026-09-26")
	if err != nil {
		t.Fatal(err)
	}
	m := mapStep(d)
	if _, ok := mappedDims(m)[dimKey{"2026-09-26", "browser", "", "Unknown"}]; !ok || m.flags[FlagOtherRow] {
		t.Errorf("rows %v, flags %v", mappedDims(m), m.flags)
	}
}

// The summary row is told apart by its label, which Matomo translates into the token owner's language
// ("Andere", "Autres", measured live). So every report call asks for English (language=en, honoured
// by LanguagesManager::initLanguage from the root request, and so for a bulk call's nested reports too,
// measured on 5.14.0): the one language whose "Others" the mapping reads.
//
// MUTATION CHECK: drop language from report.params or fetchBulk's root fields and this fails.
func TestDataImportMatomoReportCallsAskForEnglish(t *testing.T) {
	step := dataimport.Step{Report: Report, Start: capFrom, End: capThrough}
	for _, limit := range []int{0, 5} {
		f := newFakeMatomo(t)
		f.bulkLimit = limit
		if _, err := f.adapter(&fakeSites{site: everythingSite()}).FetchStep(context.Background(), jobFor(f), step, 0); err != nil {
			t.Fatal(err)
		}
		for _, r := range f.recorded() {
			if r.form.Get("method") == "" {
				continue
			}
			if got := r.form.Get("language"); got != "en" {
				t.Errorf("bulk limit %d: %s was sent with language=%q, want en", limit, r.form.Get("method"), got)
			}
		}
	}
}

// A city Matomo located without a region keeps its name: getCity writes region "xx" whenever the
// label's region part is empty (getElementFromStringArray's default, UserCountry API 5.14.0), and
// city "xx" ONLY for its own Unknown row (city_name == General_Unknown). So the city row is Unknown by
// its city code alone, the region row by its region code alone.
//
// MUTATION CHECK: test the region code on the city row again and "Monaco" is stored as Unknown.
func TestDataImportMatomoACityWithNoRegionKeepsItsName(t *testing.T) {
	raw := map[string]json.RawMessage{}
	for _, r := range reports {
		raw[r.method] = json.RawMessage(`{"2026-09-27":[]}`)
	}
	raw[mCities] = json.RawMessage(`{"2026-09-27":[{"label":"Monaco, Monaco","nb_uniq_visitors":3,"nb_visits":3,"segment":"city==Monaco;regionCode==;countryCode==mc","city_name":"Monaco","region":"xx","country":"mc","country_name":"Monaco","region_name":"Unknown"}]}`)
	d, err := decodeStep(raw, "2026-09-27", "2026-09-27")
	if err != nil {
		t.Fatal(err)
	}
	out, refusal := processRows(&stepScope{site: everythingSite(), loc: time.UTC, from: "2026-09-27", through: "2026-09-27", now: time.Now()}, mapStep(d).rows)
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	stored := map[dimKey]int{}
	for _, r := range out.Rows.Dimensions {
		stored[dimKey{r.Date, r.Dimension, r.Parent, r.Value}] += r.Visitors
	}
	if stored[dimKey{"2026-09-27", "city", "MC", "Monaco"}] != 3 {
		t.Errorf("the region-less city was not stored under its name: %v", stored)
	}
}
