package vocab

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// Matomo's table (PULSE-117, M10-g): keys lower case, referrer targets already in the stored
// convention, and the place-name wiring its rows need — a region name kept, a city name cleaned the
// one way native's lookup cleans it. internal/api's TestMatomoVocabularyAgreesWithNativeIngestOnTheLiveGate
// proves every browser, OS and device target against native's parsers on the live gate's user agents.
func TestMatomoVocabularyTable(t *testing.T) {
	v := For(sourceid.Matomo)
	if v == nil || v != matomo {
		t.Fatal("For(matomo) is not Matomo's table")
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
		if target == "Direct" {
			t.Error("Matomo's referrer table maps a label to Direct; Matomo marks direct visits by referrer_type, never by name")
		}
	}
	// * Device: every one of the fifteen device types Matomo lists (their segment keys), plus the
	// * adapter's key for the unsegmented row, lands in native's closed set.
	for _, key := range []string{"desktop", "smartphone", "tablet", "feature phone", "console", "tv", "car browser",
		"smart display", "camera", "portable media player", "phablet", "smart speaker", "wearable", "peripheral", "unknown"} {
		switch got := v.Device(key); got {
		case "desktop", "mobile", "tablet":
		default:
			t.Errorf("device %q is stored %q, outside native's three classes", key, got)
		}
	}
	for in, want := range map[string]string{"Chrome Mobile iOS": "Safari", "Mobile Safari": "Safari", "Microsoft Edge": "Edge",
		"Samsung Browser": "Samsung Internet", "Puffin Web Browser": "Puffin", "Mobile Silk": "Silk", "Facebook": "Facebook Browser",
		"Some New Browser": "Some New Browser"} {
		if got := v.Browser(in); got != want {
			t.Errorf("Browser(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"Mac": "macOS", "GNU/Linux": "Linux", "Ubuntu": "Linux", "Chrome OS": "ChromeOS",
		"Fire OS": "Android", "iPadOS": "iOS", "Windows Phone": "Windows Phone", "Bot": "Bot"} {
		if got := v.OS(in); got != want {
			t.Errorf("OS(%q) = %q, want %q", in, got, want)
		}
	}
	// * Region: Matomo's name, kept. City: Matomo's name through geoip.CleanCityName.
	if name, ok := v.Region("Ibaraki"); !ok || name != "Ibaraki" {
		t.Errorf("Region = %q, %v", name, ok)
	}
	for in, want := range map[string]string{"Fujisawa (Endō)": "Fujisawa", "Malé (Maafannu)": "Malé", "London": "London"} {
		if name, ok := v.City(in); !ok || name != want {
			t.Errorf("City(%q) = %q, %v; want %q", in, name, ok, want)
		}
	}
	if !v.PlaceNames {
		t.Error("Matomo gives place names: its region and city rows must be stored")
	}
	for in, want := range map[string]string{"google": "google.com", "Bing": "bing.com", "LinkedIn": "linkedin.com"} {
		if got := v.Referrer(in); got != want {
			t.Errorf("Referrer(%q) = %q, want %q", in, got, want)
		}
	}
}
