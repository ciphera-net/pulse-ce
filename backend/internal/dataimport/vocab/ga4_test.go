package vocab

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// GA4's table (PULSE-140, M5-g; design §3.4). internal/api's TestImportVocabularyTargetsAreWhatNativeIngestStores
// proves every browser, OS and device target against native's own parsers.
func TestGA4VocabularyTable(t *testing.T) {
	v := For(sourceid.GA4)
	if v == nil || v != ga4 {
		t.Fatal("For(ga4) is not GA4's table")
	}
	for name, m := range map[string]map[string]string{"devices": v.devices, "browsers": v.browsers, "oses": v.oses, "referrers": v.referrers} {
		if len(m) == 0 {
			t.Errorf("%s is empty", name)
		}
		for k := range m {
			if k != strings.ToLower(strings.TrimSpace(k)) {
				t.Errorf("%s key %q is not lower case: it can never match", name, k)
			}
		}
	}
	for _, target := range v.ReferrerTargets() {
		if got := ingestnorm.ImportReferrer(target, "site.example"); got != target {
			t.Errorf("referrer target %q is stored as %q", target, got)
		}
	}
	// * deviceCategory: GA4's four, into native's three.
	for in, want := range map[string]string{"desktop": "desktop", "mobile": "mobile", "tablet": "tablet", "smart tv": "desktop"} {
		if got := v.Device(in); got != want {
			t.Errorf("Device(%q) = %q, want %q", in, got, want)
		}
	}
	// * 🔑 THE NAMED IN-APP COLLAPSE: GA4 reports an in-app browser by its WebView engine, so every one
	// * of native's ten in-app buckets (Instagram Browser, TikTok Browser, …) lands in the engine's row
	// * on imported days — Safari for iOS's in-app WebView, Chrome for Android's.
	for in, want := range map[string]string{"Chrome": "Chrome", "Safari": "Safari", "Safari (in-app)": "Safari",
		"Android Webview": "Chrome", "Edge": "Edge", "Firefox": "Firefox", "Samsung Internet": "Samsung Internet",
		"Opera": "Opera", "Opera Mini": "Opera", "Amazon Silk": "Silk", "YaBrowser": "Yandex Browser", "UC Browser": "UC Browser",
		"Mozilla Compatible Agent": "Mozilla Compatible Agent", "Internet Explorer": "Internet Explorer"} {
		if got := v.Browser(in); got != want {
			t.Errorf("Browser(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Windows": "Windows", "Macintosh": "macOS", "iOS": "iOS", "Android": "Android",
		"Linux": "Linux", "Chrome OS": "ChromeOS", "Tizen": "Tizen", "KaiOS": "KaiOS", "Windows Phone": "Windows Phone"} {
		if got := v.OS(in); got != want {
			t.Errorf("OS(%q) = %q, want %q", in, got, want)
		}
	}
	// * sessionSource: a search engine's short name → the host native stores; a referring host stays a
	// * host; GA4's (direct) is Direct.
	for in, want := range map[string]string{"google": "google.com", "bing": "bing.com", "duckduckgo": "duckduckgo.com",
		"ecosia": "ecosia.org", "facebook": "facebook.com", "(direct)": "Direct", "news.ycombinator.com": "news.ycombinator.com"} {
		if got := ingestnorm.ImportReferrer(v.Referrer(in), "site.example"); got != want {
			t.Errorf("sessionSource %q is stored as %q, want %q", in, got, want)
		}
	}
	if name, ok := v.Region("California"); !ok || name != "California" {
		t.Errorf("Region = %q, %v", name, ok)
	}
	if name, ok := v.City("Malé (Maafannu)"); !ok || name != "Malé" {
		t.Errorf("City = %q, %v", name, ok)
	}
	if !v.PlaceNames {
		t.Error("GA4 gives region and city names: its rows must be stored")
	}
}
