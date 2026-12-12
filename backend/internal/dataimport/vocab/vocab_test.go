package vocab

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// Plausible's labels map case-insensitively; an unknown label comes back exactly as it went in.
func TestPlausibleVocabulary(t *testing.T) {
	v := For(sourceid.Plausible)
	if v == nil {
		t.Fatal("Plausible, M2's reference consumer, has no vocabulary")
	}
	for in, want := range map[string]string{"Laptop": "desktop", "Desktop": "desktop", "Mobile": "mobile", "Tablet": "tablet",
		"Smart TV": "Smart TV"} {
		if got := v.Device(in); got != want {
			t.Errorf("Device(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Microsoft Edge": "Edge", "Samsung Browser": "Samsung Internet", "Chrome": "Chrome",
		"DuckDuckGo Privacy Browser": "DuckDuckGo", "Internet Explorer": "Internet Explorer", "Mobile App": "Mobile App"} {
		if got := v.Browser(in); got != want {
			t.Errorf("Browser(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Mac": "macOS", "GNU/Linux": "Linux", "Chrome OS": "ChromeOS", "iPadOS": "iOS",
		"Windows Phone": "Windows Phone"} {
		if got := v.OS(in); got != want {
			t.Errorf("OS(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Direct / None": "Direct", "Google": "google.com", "google": "google.com",
		"Twitter": "t.co", "example.com": "example.com", "Mastodon": "Mastodon"} {
		if got := v.Referrer(in); got != want {
			t.Errorf("Referrer(%q) = %q, want %q", in, got, want)
		}
	}
	// * Plausible's region and city are codes and GeoNames ids, resolved through the geo database's
	// * place-name index (M6). Only the wiring is asserted here: calling v.Region or v.City would wait
	// * on an index this package never builds (internal/dataimport/upload's tests resolve for real).
	if !v.PlaceNames || v.regionFn == nil || v.cityFn == nil {
		t.Error("Plausible's region and city must resolve through the place-name index (M6)")
	}
	if For("fake") != nil {
		t.Error("an unknown source has no vocabulary")
	}
	var none *Table
	if none.Browser("Firefox") != "Firefox" {
		t.Error("a source with no vocabulary keeps its labels")
	}
}

// Fathom's labels map case-insensitively; an unknown label comes back exactly as it went in. Unlike
// Plausible's, Fathom's browser and OS columns carry no version to fold across, and its referrer
// column is already a hostname (M7-j).
func TestFathomVocabulary(t *testing.T) {
	v := For(sourceid.Fathom)
	if v == nil {
		t.Fatal("Fathom has no vocabulary")
	}
	for in, want := range map[string]string{"Desktop": "desktop", "Laptop": "desktop", "Mobile": "mobile", "Tablet": "tablet",
		"Smart TV": "Smart TV"} {
		if got := v.Device(in); got != want {
			t.Errorf("Device(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Chrome": "Chrome", "Firefox": "Firefox", "Safari": "Safari", "Edge": "Edge",
		"Opera": "Opera", "Samsung Internet": "Samsung Internet", "Brave": "Brave", "Vivaldi": "Vivaldi",
		"UC Browser": "UC Browser", "Internet Explorer": "Internet Explorer"} {
		if got := v.Browser(in); got != want {
			t.Errorf("Browser(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"OS X": "macOS", "macOS": "macOS", "Windows": "Windows", "Android": "Android",
		"iOS": "iOS", "iPadOS": "iOS", "Linux": "Linux", "Chrome OS": "ChromeOS", "Chromium OS": "ChromeOS",
		"Windows Phone": "Windows Phone"} {
		if got := v.OS(in); got != want {
			t.Errorf("OS(%q) = %q, want %q", in, got, want)
		}
	}
	// * Fathom's referrer_hostname column is already the stored convention: nothing to translate, so
	// * every label — a hostname included — is returned unchanged for ingestnorm.ImportReferrer to
	// * normalise (M7-j).
	for _, in := range []string{"example.com", "Direct", ""} {
		if got := v.Referrer(in); got != in {
			t.Errorf("Referrer(%q) = %q, want it unchanged: Fathom has no referrer table", in, got)
		}
	}
	// * Region has no cleaning convention: Table.Region's nil-safe default IS the identity passthrough
	// * (M7-i). City cleans through geoip.CleanCityName, the one place that stays true whichever
	// * spelling GeoLite2 and Fathom happen to agree on.
	if !v.PlaceNames || v.regionFn != nil || v.cityFn == nil {
		t.Error("Fathom's region must pass through unchanged and its city must clean through geoip.CleanCityName (M7-i)")
	}
	if name, ok := v.Region("Punjab"); !ok || name != "Punjab" {
		t.Errorf("Region(%q) = %q, %v; want the value kept", "Punjab", name, ok)
	}
	if name, ok := v.City("Islamabad (H 9/1)"); !ok || name != "Islamabad" {
		t.Errorf("City(%q) = %q, %v; want %q cleaned", "Islamabad (H 9/1)", name, ok, "Islamabad")
	}
}

// Every key is lower case (lookups lower-case the label), and every referrer target is already in
// the convention ingestnorm.ImportReferrer stores, so the mapped value survives it unchanged. Runs
// over every source that has a table (not just Plausible, M2's reference consumer): a mis-cased key
// can be invisible to a table's own unit test when the input happens to equal the unmapped fallback
// (e.g. Browser("Chrome") == "Chrome" whether "chrome" matched or the label merely passed through),
// so this is the one place that actually proves every table's keys can match at all.
func TestVocabularyKeysAndReferrerTargets(t *testing.T) {
	for _, source := range sourceid.All() {
		v := For(source)
		if v == nil {
			continue
		}
		t.Run(source, func(t *testing.T) {
			for name, m := range map[string]map[string]string{"devices": v.devices, "browsers": v.browsers, "oses": v.oses, "referrers": v.referrers} {
				for k := range m {
					if k != strings.ToLower(strings.TrimSpace(k)) {
						t.Errorf("%s key %q is not lower case: it can never match", name, k)
					}
				}
			}
			for _, target := range v.ReferrerTargets() {
				if got := ingestnorm.ImportReferrer(target, "site.example"); got != target {
					t.Errorf("referrer target %q is stored as %q: map to the stored convention", target, got)
				}
			}
		})
	}
}

// Region and City are nil-safe the way Device, Browser, OS and Referrer are: a nil table, or a table
// with no resolver, keeps the value as it is (a source whose values already are names); a resolver's
// answer, a miss included, is returned as it is. Stub resolvers: no geo database is involved.
func TestPlaceNameResolversAreNilSafe(t *testing.T) {
	var none *Table
	for _, tbl := range []*Table{none, {}, {PlaceNames: true}} {
		if name, ok := tbl.Region("Flanders"); !ok || name != "Flanders" {
			t.Errorf("%+v: Region = %q, %v; want the value kept", tbl, name, ok)
		}
		if name, ok := tbl.City("Ghent"); !ok || name != "Ghent" {
			t.Errorf("%+v: City = %q, %v; want the value kept", tbl, name, ok)
		}
	}
	var asked []string
	stub := &Table{PlaceNames: true,
		regionFn: func(v string) (string, bool) {
			asked = append(asked, "region:"+v)
			return map[string]string{"BE-VOV": "East Flanders"}[v], v == "BE-VOV"
		},
		cityFn: func(v string) (string, bool) {
			asked = append(asked, "city:"+v)
			return map[string]string{"2797656": "Ghent"}[v], v == "2797656"
		},
	}
	for _, c := range []struct {
		f      func(string) (string, bool)
		in     string
		name   string
		ok     bool
		wanted string
	}{
		{stub.Region, "BE-VOV", "East Flanders", true, "region:BE-VOV"},
		{stub.Region, "BE-XXX", "", false, "region:BE-XXX"},
		{stub.City, "2797656", "Ghent", true, "city:2797656"},
		{stub.City, "42", "", false, "city:42"},
	} {
		asked = nil
		if name, ok := c.f(c.in); name != c.name || ok != c.ok || len(asked) != 1 || asked[0] != c.wanted {
			t.Errorf("%q: %q, %v (asked %v); want %q, %v from %s", c.in, name, ok, asked, c.name, c.ok, c.wanted)
		}
	}
}

// Simple Analytics has no session, visit or region/city (design §3.12m9 M9-h): its labels map
// case-insensitively, an unknown label (a documented-but-unobserved bucket, the undocumented in-app
// webview, or the literal-quote data-quality anomaly) comes back exactly as it went in, and it has no
// referrer-database table at all — a raw URL or empty passes straight through to ingestnorm.
func TestSimpleAnalyticsVocabulary(t *testing.T) {
	v := For(sourceid.SimpleAnalytics)
	if v == nil {
		t.Fatal("Simple Analytics, M9's source, has no vocabulary")
	}
	for in, want := range map[string]string{"Desktop": "desktop", "Mobile": "mobile", "Tablet": "tablet",
		"tv": "tv"} {
		if got := v.Device(in); got != want {
			t.Errorf("Device(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Google Chrome": "Chrome", "Chrome Mobile": "Chrome", "Chrome for Android": "Chrome",
		"Safari": "Safari", "iOS Safari": "Safari", "Safari Mobile": "Safari",
		"Firefox": "Firefox", "Firefox Mobile": "Firefox",
		"Microsoft Edge": "Edge", "Microsoft Edge Mobile": "Edge", "Microsoft Edge WebView2": "Edge",
		"Opera": "Opera", "Opera GX": "Opera", "OperaMobile": "Opera", "Opera Touch Mobile": "Opera", "Opera Mini Android": "Opera",
		"Brave": "Brave", "DuckDuckGo": "DuckDuckGo", "Vivaldi": "Vivaldi",
		"Yandex": "Yandex Browser", "Yandex Browser Mobile": "Yandex Browser", "UC Browser Mobile": "UC Browser",
		"WeChat": "WeChat Browser",
		// * Real, disclosed gaps (M9-h/M9-i): kept as their own distinct, unmapped row.
		"Google Search": "Google Search", "Google Search Mobile": "Google Search Mobile",
	} {
		if got := v.Browser(in); got != want {
			t.Errorf("Browser(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"macOS": "macOS", "Windows": "Windows", "iOS": "iOS",
		"Android": "Android", "Linux": "Linux", "Chrome OS": "ChromeOS",
		// * The measured literal-quote data-quality anomaly: quote characters travel verbatim, not
		// * stripped, because it never matches the unquoted "windows"/"linux" keys (M9-h).
		`"Windows"`: `"Windows"`, `"Linux"`: `"Linux"`,
	} {
		if got := v.OS(in); got != want {
			t.Errorf("OS(%q) = %q, want %q", in, got, want)
		}
	}
	// * No referrer-database table at all (nil): a raw URL or empty must come back exactly as it went
	// * in, for ingestnorm.ImportReferrer/M9-g's client-side Direct/Shared-Link derivation to normalise.
	for _, in := range []string{"http://dashboard.simpleanalytics.com/", "https://www.google.com/search", "", "Direct", "Shared Link"} {
		if got := v.Referrer(in); got != in {
			t.Errorf("Referrer(%q) = %q, want unchanged (no referrer table)", in, got)
		}
	}
	if v.PlaceNames {
		t.Error("Simple Analytics collects country only, on every plan and surface: no region or city ever (M9-f)")
	}
	if v.referrers != nil {
		t.Error("Simple Analytics gives a raw URL or empty, never a platform label: the referrers table must be nil, not empty")
	}
	if len(v.ReferrerTargets()) != 0 {
		t.Error("a nil referrers table must have no targets")
	}
	for name, m := range map[string]map[string]string{"devices": v.devices, "browsers": v.browsers, "oses": v.oses} {
		for k := range m {
			if k != strings.ToLower(strings.TrimSpace(k)) {
				t.Errorf("%s key %q is not lower case: it can never match", name, k)
			}
		}
	}
}

func TestUTMTags(t *testing.T) {
	for in, want := range map[string]bool{"newsletter": true, "": false, "(not set)": false, "(Organic)": false, "(launch)": true} {
		if got := IsRealTag(in); got != want {
			t.Errorf("IsRealTag(%q) = %v", in, got)
		}
	}
	for in, want := range map[string]string{"Paid Social": "paid_social", "social-cpc": "paid_social", "e-mail": "email",
		"paid search": "cpc", "cpc": "cpc", "Newsletter": "Newsletter", "banner": "banner"} {
		if got := NormaliseUTMMedium(in); got != want {
			t.Errorf("NormaliseUTMMedium(%q) = %q, want %q", in, got, want)
		}
	}
}

// Umami's labels map case-insensitively onto the values native ingest stores (PULSE-115, M8; design
// §3.12m8 M8-i/j/k/l). TestImportVocabularyTargetsAreWhatNativeIngestStores (internal/api) proves
// every TARGET this table can produce is one native ingest's parsers actually yield; this test proves
// the other direction — that Umami's own LABELS reach the right target — since a typo in a map key or
// value here is invisible to a test that only walks Targets().
func TestUmamiVocabulary(t *testing.T) {
	v := For(sourceid.Umami)
	if v == nil {
		t.Fatal("Umami, M8, has no vocabulary")
	}
	for in, want := range map[string]string{"desktop": "desktop", "Laptop": "desktop", "mobile": "mobile", "Tablet": "tablet"} {
		if got := v.Device(in); got != want {
			t.Errorf("Device(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"chrome": "Chrome", "Chromium-Webview": "Chrome", "crios": "Safari", "fxios": "Safari", "ios": "Safari",
		"safari": "Safari", "firefox": "Firefox", "edge": "Edge", "Edge-Chromium": "Edge", "edge-ios": "Edge",
		"opera": "Opera", "opera-mini": "Opera", "samsung": "Samsung Internet", "yandexbrowser": "Yandex Browser",
		"facebook": "Facebook Browser", "Instagram": "Instagram Browser", "some-unknown-browser": "some-unknown-browser",
	} {
		if got := v.Browser(in); got != want {
			t.Errorf("Browser(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"ios": "iOS", "Android OS": "Android", "chrome os": "ChromeOS", "linux": "Linux", "Mac OS": "macOS",
		"windows 10": "Windows", "windows xp": "Windows", "windows mobile": "Windows", "open bsd": "OpenBSD",
	} {
		if got := v.OS(in); got != want {
			t.Errorf("OS(%q) = %q, want %q", in, got, want)
		}
	}
	// * Umami's region and city resolve through the geo database's place-name index (M8-l), exercised
	// * for real in internal/dataimport/upload's TestUmamiPlaceNamesResolveOrMiss; only the wiring is
	// * asserted here, as TestPlausibleVocabulary does for M6's identical shape.
	if !v.PlaceNames || v.regionFn == nil || v.cityFn == nil {
		t.Error("Umami's region and city must resolve through the place-name index (M8-l)")
	}
}
