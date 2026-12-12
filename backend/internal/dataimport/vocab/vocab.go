// Package vocab maps another analytics tool's labels onto the values Pulse stores (PULSE-107; design
// an internal note §3.12b M2-l(6)).
//
// A tool names a browser, an operating system, a device class or a traffic source in its own words
// ("Microsoft Edge", "Mac", "Laptop", "Direct / None"). Pulse's rows are keyed by the words NATIVE
// ingest stores ("Edge", "macOS", "desktop", "Direct"), so an imported day and a measured day of the
// same browser land in one row only if the label is translated. The browser's own parser applies the
// source's table too, but the server re-applies it: the customer cannot bypass the mapping (D9).
//
// 🔑 THE TARGETS ARE WHAT NATIVE INGEST STORES, NOT WHAT LOOKS RIGHT. Every value a table maps TO is
// one internal/api's UA parsers actually produce; internal/api's vocabulary test proves each one by
// running the parser on a real user agent that yields it. A label no table knows is stored cleaned
// and VERBATIM — an unknown browser stays its own row, never guessed into a known one.
//
// M2 ships Plausible's table (its reference consumer, M2-o); M6–M9 add each other source's.
package vocab

import (
	"strings"

	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/geoip"
)

// Table is one source's labels, keyed by the label in lower case.
type Table struct {
	devices   map[string]string
	browsers  map[string]string
	oses      map[string]string
	referrers map[string]string
	// regionFn and cityFn resolve the source's region and city values to the names Pulse stores
	// (nil = the value already is one). Unexported: a source's table wires them, and Region and City
	// are the only way to call them.
	regionFn func(string) (string, bool)
	cityFn   func(string) (string, bool)
	// PlaceNames reports whether the source's region and city rows can be stored at all: as names
	// the source already gives, or through regionFn/cityFn. A source without it has its region and
	// city rows skipped as needs_place_names.
	PlaceNames bool
}

// For returns the source's table, or nil when the source has none yet.
func For(source string) *Table {
	switch source {
	case sourceid.Plausible:
		return plausible
	case sourceid.Fathom:
		return fathom
	case sourceid.SimpleAnalytics:
		return simpleAnalytics
	case sourceid.Umami:
		return umami
	case sourceid.Matomo:
		return matomo
	case sourceid.GA4:
		return ga4
	}
	return nil
}

// Device is the device class a source's label is stored as; an unknown label is returned as it is.
// A nil table (a source with no vocabulary) returns every label as it is.
func (t *Table) Device(label string) string {
	if t == nil {
		return label
	}
	return lookup(t.devices, label)
}

// Browser is the browser a source's label is stored as; an unknown label is returned as it is.
func (t *Table) Browser(label string) string {
	if t == nil {
		return label
	}
	return lookup(t.browsers, label)
}

// OS is the operating system a source's label is stored as; an unknown label is returned as it is.
func (t *Table) OS(label string) string {
	if t == nil {
		return label
	}
	return lookup(t.oses, label)
}

// Referrer is a source's own name for a traffic source mapped onto Pulse's referrer convention (a
// hostname, or Direct); an unknown label, a hostname included, is returned as it is, for
// ingestnorm.ImportReferrer to normalise.
func (t *Table) Referrer(label string) string {
	if t == nil {
		return label
	}
	return lookup(t.referrers, label)
}

// Region is the region name a source's region value is stored as, and whether it resolved. A nil
// table, or a table with no region resolver, returns the value as it is (a source whose region is
// already a name). ok is false only when a resolver finds no name for the value.
func (t *Table) Region(value string) (string, bool) {
	if t == nil || t.regionFn == nil {
		return value, true
	}
	return t.regionFn(value)
}

// City is the city name a source's city value is stored as, and whether it resolved; nil-safe like
// Region.
func (t *Table) City(value string) (string, bool) {
	if t == nil || t.cityFn == nil {
		return value, true
	}
	return t.cityFn(value)
}

// placeIndexRegion and placeIndexCity resolve through the geo database's place-name index
// (PULSE-113, M6): an ISO 3166-2 code and a GeoNames id to the names native ingest's own lookup
// stores. They wait for the index's one background build at boot, and resolve nothing when there is
// no index (geo lookups disabled, or the build failed).
func placeIndexRegion(code string) (string, bool) {
	return geoip.WaitForPlaceIndex().RegionName(code)
}

func placeIndexCity(id string) (string, bool) {
	return geoip.WaitForPlaceIndex().CityName(id)
}

func lookup(m map[string]string, label string) string {
	if v, ok := m[strings.ToLower(strings.TrimSpace(label))]; ok {
		return v
	}
	return label
}

// Targets lists every value the table maps to, per dimension ("device", "browser", "os"), for the
// test that proves each is a value native ingest stores.
func (t *Table) Targets() map[string][]string {
	out := map[string][]string{}
	for dim, m := range map[string]map[string]string{"device": t.devices, "browser": t.browsers, "os": t.oses} {
		seen := map[string]bool{}
		for _, v := range m {
			if !seen[v] {
				seen[v] = true
				out[dim] = append(out[dim], v)
			}
		}
	}
	return out
}

// ReferrerTargets lists every value the referrer table maps to.
func (t *Table) ReferrerTargets() []string {
	var out []string
	for _, v := range t.referrers {
		out = append(out, v)
	}
	return out
}

// plausible is Plausible's vocabulary, for the Site-Settings CSV export (§2.7): its device classes
// are screen-size buckets, its browser and OS names are its user-agent library's, with its own merges
// (every mobile variant of a browser under the browser's name), and its `source` column holds a
// referrer-database name for a known platform, else the referring host. Its `region` is an ISO
// 3166-2 code ("BE-VOV") and its `city` a GeoNames id ("2797656", "0" for none), read by the
// operator's own geo database; both resolve through the place-name index built from the geo
// database Pulse ships (M6).
var plausible = &Table{
	regionFn:   placeIndexRegion,
	cityFn:     placeIndexCity,
	PlaceNames: true,
	devices: map[string]string{
		"desktop": "desktop",
		// * Plausible splits desktop-class screens at 1440 px into Laptop and Desktop; Pulse has one
		// * class for both (a screen 1024 px or wider with no mobile or tablet user agent).
		"laptop": "desktop",
		"mobile": "mobile",
		"tablet": "tablet",
	},
	browsers: map[string]string{
		"chrome":                     "Chrome",
		"chromium":                   "Chrome",
		"safari":                     "Safari",
		"firefox":                    "Firefox",
		"microsoft edge":             "Edge",
		"opera":                      "Opera",
		"opera gx":                   "Opera",
		"samsung browser":            "Samsung Internet",
		"yandex browser":             "Yandex Browser",
		"uc browser":                 "UC Browser",
		"vivaldi":                    "Vivaldi",
		"brave":                      "Brave",
		"duckduckgo privacy browser": "DuckDuckGo",
		"maxthon":                    "Maxthon",
		"pale moon":                  "Pale Moon",
		"waterfox":                   "Waterfox",
	},
	oses: map[string]string{
		"windows":     "Windows",
		"mac":         "macOS",
		"ios":         "iOS",
		"ipados":      "iOS", // * native files an iPad under iOS too (parseOSWithHint)
		"android":     "Android",
		"gnu/linux":   "Linux",
		"ubuntu":      "Linux",
		"fedora":      "Linux",
		"debian":      "Linux",
		"chrome os":   "ChromeOS",
		"freebsd":     "FreeBSD",
		"openbsd":     "OpenBSD",
		"netbsd":      "NetBSD",
		"tizen":       "Tizen",
		"kaios":       "KaiOS",
		"harmonyos":   "HarmonyOS",
		"playstation": "PlayStation",
	},
	referrers: map[string]string{
		// * Plausible's label for a visit with no referrer and no tag.
		"direct / none": "Direct",
		"google":        "google.com",
		"bing":          "bing.com",
		"duckduckgo":    "duckduckgo.com",
		"yahoo!":        "yahoo.com",
		"yandex":        "yandex.com",
		"baidu":         "baidu.com",
		"ecosia":        "ecosia.org",
		"qwant":         "qwant.com",
		"startpage":     "startpage.com",
		"brave":         "search.brave.com",
		"facebook":      "facebook.com",
		"instagram":     "instagram.com",
		// * A link clicked on Twitter/X reaches the site through its shortener, so t.co is the host
		// * native ingest stores for that traffic.
		"twitter":      "t.co",
		"linkedin":     "linkedin.com",
		"reddit":       "reddit.com",
		"pinterest":    "pinterest.com",
		"youtube":      "youtube.com",
		"tiktok":       "tiktok.com",
		"github":       "github.com",
		"hacker news":  "news.ycombinator.com",
		"product hunt": "producthunt.com",
		"gmail":        "mail.google.com",
		"chatgpt":      "chatgpt.com",
		"perplexity":   "perplexity.ai",
		"threads":      "threads.net",
	},
}

// fathom is Fathom's vocabulary, for its Custom Export CSV (M7-j; design §3.12m7). Its device,
// browser and OS labels are its own UA library's ("os x" is that library's older spelling of
// macOS); it has no version column for any of the three, so unlike Plausible's there is nothing to
// fold across. Its `referrer_hostname` column is already a hostname, not a friendly platform name,
// so referrers has nothing to translate: ingestnorm.ImportReferrer's own no-referrer branch handles
// the empty case, exactly as it does for a bare hostname from any other source.
//
// Region and city (M7-i): the Custom Export's "Region" dimension is a name, not a code — unlike
// Plausible, Fathom gives no id or ISO 3166-2 code to resolve, so there is no place-name index
// dependency here. City is cleaned the one way native ingest and the place-name index both clean a
// city name (geoip.CleanCityName, M6-a): a Fathom city and a natively measured one then spell the
// same physical place identically whenever GeoLite2 and Fathom happen to agree. Region has no
// cleaning convention in internal/geoip today, so regionFn is left unset: Table.Region's own
// nil-safe default is exactly the identity passthrough this calls for, and a source's already-a-name
// region row needs no more than that (proven with a stub table in TestPlaceNameResolversAreNilSafe).
var fathom = &Table{
	cityFn: func(value string) (string, bool) {
		return geoip.CleanCityName(value), true
	},
	PlaceNames: true,
	devices: map[string]string{
		"desktop": "desktop",
		"laptop":  "desktop",
		"mobile":  "mobile",
		"tablet":  "tablet",
	},
	browsers: map[string]string{
		"chrome":           "Chrome",
		"firefox":          "Firefox",
		"safari":           "Safari",
		"edge":             "Edge",
		"opera":            "Opera",
		"samsung internet": "Samsung Internet",
		"brave":            "Brave",
		"vivaldi":          "Vivaldi",
		"uc browser":       "UC Browser",
	},
	oses: map[string]string{
		"os x":        "macOS",
		"macos":       "macOS",
		"windows":     "Windows",
		"android":     "Android",
		"ios":         "iOS",
		"ipados":      "iOS",
		"linux":       "Linux",
		"chrome os":   "ChromeOS",
		"chromium os": "ChromeOS",
	},
	// referrers is nil: referrer_hostname is already the stored convention, nothing to translate.
}

// notATag is the set of placeholders a source writes where a visit carried no campaign tag (GA's
// "(organic)" and friends). A utm_* column holds a real tag or nothing (§3.4).
var notATag = map[string]bool{
	"(not set)": true, "(none)": true, "(direct)": true, "(organic)": true, "(referral)": true, "(not provided)": true,
}

// simpleAnalytics is Simple Analytics' vocabulary (design §3.12m9 M9-h), measured live against its own
// public Stats API and cross-checked against the real per-row export. Its device classes are the same
// three buckets every UA parser uses ("tv" is documented but unobserved, and deliberately absent: native
// has no fourth device bucket); its browser and OS names are its own labelling library's. It has no
// referrer-database name for a known platform — a raw URL or empty travels straight to
// ingestnorm.ImportReferrer (M9-g), so its referrers table is nil.
var simpleAnalytics = &Table{
	devices: map[string]string{
		"desktop": "desktop",
		"mobile":  "mobile",
		"tablet":  "tablet",
	},
	browsers: map[string]string{
		"google chrome":           "Chrome",
		"chrome mobile":           "Chrome",
		"chrome for android":      "Chrome",
		"safari":                  "Safari",
		"ios safari":              "Safari",
		"safari mobile":           "Safari",
		"firefox":                 "Firefox",
		"firefox mobile":          "Firefox",
		"microsoft edge":          "Edge",
		"microsoft edge mobile":   "Edge",
		"microsoft edge webview2": "Edge",
		"opera":                   "Opera",
		"opera gx":                "Opera",
		"operamobile":             "Opera",
		"opera touch mobile":      "Opera",
		"opera mini android":      "Opera",
		"brave":                   "Brave",
		"duckduckgo":              "DuckDuckGo",
		"vivaldi":                 "Vivaldi",
		"yandex":                  "Yandex Browser",
		"yandex browser mobile":   "Yandex Browser",
		"uc browser mobile":       "UC Browser",
		"wechat":                  "WeChat Browser",
	},
	oses: map[string]string{
		"macos":     "macOS",
		"windows":   "Windows",
		"ios":       "iOS",
		"android":   "Android",
		"linux":     "Linux",
		"chrome os": "ChromeOS",
	},
	// * "Google Search"/"Google Search Mobile" (Google's in-app "Search" webview) is deliberately not
	// * mapped: native's in-app-browser list (events.go) is Facebook/Instagram/Threads/TikTok/Snapchat/
	// * Twitter/LinkedIn/Pinterest/WeChat/Line only, no Google Search entry, so this is a real, disclosed
	// * gap, not a guess (M9-h). The literal-quote anomaly ("Windows", "Linux", quote characters
	// * included) is likewise deliberately absent, so both fall through and store cleaned and verbatim.
}

// umami is Umami's vocabulary (PULSE-115, M8; design §3.12m8 M8-i/j/k/l): `detect-browser`'s
// browser/OS labels and Umami's own `getDevice()` screen-width split, plus both place-name resolver
// hooks.
//
// Umami's `region` is unconditionally "<ISO country>-<ISO subdivision code>" — the identical wire
// shape Plausible's region already resolves through the place-name index M6 built (M6 §1.5's
// RegionName takes the whole string and cuts its own country prefix), so regionFn is the SAME
// placeIndexRegion helper, not a second implementation. Umami's `city`, unlike Plausible's GeoNames
// id, is already an English name (Umami reads the identical MaxMind field internal/geoip.Lookup
// does), so cityFn only cleans it the way a live lookup's own name is cleaned (geoip.CleanCityName)
// and never misses — a source whose city needs no index at all, expressed as one nil-safe function
// with no new vocab.Table field (M6 §0's resolver-hook design exists for exactly this split).
var umami = &Table{
	// * placeIndexRegion itself does not trim (Plausible's identical regionFn does not either): both
	// * are safe in the real pipeline only because stage 5's textclean.Clean trims every value first.
	// * M8-l's own text is explicit that this hook trims, and cityFn beside it does, so this one wraps
	// * the shared helper rather than call it bare — a caller of Region() directly, as a test does, gets
	// * the same answer padded or not, with no second implementation of the place-index lookup itself.
	regionFn: func(code string) (string, bool) {
		return placeIndexRegion(strings.TrimSpace(code))
	},
	cityFn: func(name string) (string, bool) {
		return geoip.CleanCityName(strings.TrimSpace(name)), true
	},
	PlaceNames: true,
	devices: map[string]string{
		"desktop": "desktop",
		// * Umami's getDevice() folds an otherwise-desktop UA to "laptop" at a screen width <= 1920px
		// * (Plausible does the identical split at its own, different threshold) — a screen-width
		// * artefact, not a third device class (§1, confirmed against three real desktop-class UAs).
		"laptop": "desktop",
		"mobile": "mobile",
		// * The majority/iPad case: an Android tablet's UA would be stored "mobile" by native ingest
		// * itself (parseDeviceType's unconditional "android" substring check runs before its tablet
		// * check), a disclosed cross-source limitation of the shared vocabulary architecture — fixing
		// * it needs the row's own os value threaded into every source's Device call, bigger than one
		// * source's table, not done here.
		"tablet": "tablet",
	},
	browsers: map[string]string{
		"chrome":           "Chrome",
		"chromium-webview": "Chrome",
		// * crios/fxios/ios carry no literal "chrome"/"firefox" substring, so native's parser falls
		// * every one of them through to its generic "safari" fallback — including "ios", which is
		// * detect-browser's own label for genuine Mobile Safari, never "the iOS browser".
		"crios":   "Safari",
		"fxios":   "Safari",
		"ios":     "Safari",
		"safari":  "Safari",
		"firefox": "Firefox",
		// * edge-ios contains the substring "edg" too, so it has no ordering landmine either way.
		"edge":          "Edge",
		"edge-chromium": "Edge",
		"edge-ios":      "Edge",
		"opera":         "Opera",
		"opera-mini":    "Opera",
		"samsung":       "Samsung Internet",
		"yandexbrowser": "Yandex Browser",
		"facebook":      "Facebook Browser",
		"instagram":     "Instagram Browser",
	},
	oses: map[string]string{
		"ios":        "iOS",
		"android os": "Android",
		"chrome os":  "ChromeOS",
		"linux":      "Linux",
		"mac os":     "macOS",
		// * Every "Windows *" variant detect-browser can produce, plus Windows Mobile: native's own
		// * parseOS has one generic "windows" substring fallback with no per-version rule at all, so
		// * they all collapse to the one target.
		"windows 3.11":        "Windows",
		"windows 95":          "Windows",
		"windows 98":          "Windows",
		"windows 2000":        "Windows",
		"windows xp":          "Windows",
		"windows server 2003": "Windows",
		"windows vista":       "Windows",
		"windows 7":           "Windows",
		"windows 8":           "Windows",
		"windows 8.1":         "Windows",
		"windows 10":          "Windows",
		"windows me":          "Windows",
		"windows ce":          "Windows",
		"windows mobile":      "Windows",
		"open bsd":            "OpenBSD",
	},
}

// matomo is Matomo's vocabulary (PULSE-117, M10-g), for the Reporting API's reports as the Matomo
// adapter reads them (internal/dataimport/source/matomo): a device is its DeviceDetector device-type
// KEY, read from the row's segment ("deviceType==car+browser", decoded) because the row's label is
// translated into the token owner's language; a browser is DeviceDetector's browser NAME; an OS is
// DeviceDetector's OS NAME, the getOsVersions label without its version. Both names are proper names
// Matomo does not translate; the one translated value of each, "Unknown", is read from its code
// (UNK) by the adapter, never from its label.
//
// 🔑 EVERY TARGET WAS SETTLED ON A LIVE MATOMO, NOT ASSUMED (27-09-2026, Matomo 5.14.0): one
// Tracking-API visit per real user agent, then each label DeviceDetector gave it, beside what native
// ingest's own parsers store for the same user agent. internal/api's
// TestMatomoVocabularyAgreesWithNativeIngestOnTheLiveGate replays all 46 observations. What it found:
//   - DeviceDetector names every one of native's ten in-app browsers (Facebook, Instagram, Threads,
//     TikTok, Snapchat, Twitter, LinkedIn, Pinterest, WeChat, Line), so each maps to native's bucket
//     rather than collapsing into the WebView's engine the way GA4's do;
//   - Chrome and Firefox on iOS ("Chrome Mobile iOS", "Firefox Mobile iOS") are SAFARI natively: their
//     user agents carry CriOS and FxiOS, never "chrome" or "firefox", so native files them under the
//     Safari token they do carry. Mapped to Safari, so the imported and the measured day of the same
//     visitor share a row;
//   - Arc is "Chrome" to DeviceDetector: imported Arc traffic lands in Chrome, a named collapse;
//   - a label whose native bucket depends on the device ("Tizen Browser", "NetFront", "Nintendo
//     Browser", the "Windows Phone" OS) is stored verbatim, never guessed.
//
// A visit Matomo recognised as a bot has the OS "Bot": the adapter skips that row (bot_row), so it
// has no entry here. A device type native has no class for falls to desktop, native's own rule
// (parseDeviceType returns desktop for whatever is not recognisably a phone or a tablet), except a
// portable media player, which is an iPod's class, and an iPod is mobile natively.
var matomo = &Table{
	// * Matomo gives region and city NAMES (region_name, city_name), so no resolver is needed for a
	// * region. A city passes through geoip.CleanCityName, the ONE definition of a stored city name:
	// * Matomo's DB-IP database appends the same " (district)" suffix native's MaxMind lookup strips
	// * ("Fujisawa (Endō)", "Malé (Maafannu)", real rows).
	cityFn:     func(name string) (string, bool) { return geoip.CleanCityName(name), true },
	PlaceNames: true,
	devices: map[string]string{
		"desktop":               "desktop",
		"smartphone":            "mobile",
		"phablet":               "mobile",
		"feature phone":         "mobile",
		"portable media player": "mobile",
		"tablet":                "tablet",
		"console":               "desktop",
		"tv":                    "desktop",
		"car browser":           "desktop",
		"smart display":         "desktop",
		"camera":                "desktop",
		"smart speaker":         "desktop",
		"wearable":              "desktop",
		"peripheral":            "desktop",
		// * The adapter's key for the device row Matomo writes with no segment: its "Unknown".
		"unknown": "desktop",
	},
	browsers: map[string]string{
		"chrome":          "Chrome",
		"chromium":        "Chrome",
		"chrome mobile":   "Chrome",
		"chrome webview":  "Chrome",
		"headless chrome": "Chrome",
		// * CriOS and FxiOS: native files both under Safari (see above).
		"chrome mobile ios":          "Safari",
		"firefox mobile ios":         "Safari",
		"safari":                     "Safari",
		"mobile safari":              "Safari",
		"firefox":                    "Firefox",
		"firefox mobile":             "Firefox",
		"microsoft edge":             "Edge",
		"opera":                      "Opera",
		"opera gx":                   "Opera",
		"opera mobile":               "Opera",
		"opera mini":                 "Opera",
		"samsung browser":            "Samsung Internet",
		"yandex browser":             "Yandex Browser",
		"uc browser":                 "UC Browser",
		"vivaldi":                    "Vivaldi",
		"brave":                      "Brave",
		"duckduckgo privacy browser": "DuckDuckGo",
		"maxthon":                    "Maxthon",
		"pale moon":                  "Pale Moon",
		"waterfox":                   "Waterfox",
		"mobile silk":                "Silk",
		"puffin web browser":         "Puffin",
		// * Native's ten in-app browsers, each named by DeviceDetector (measured, see above).
		"facebook":  "Facebook Browser",
		"instagram": "Instagram Browser",
		"threads":   "Threads Browser",
		"tiktok":    "TikTok Browser",
		"snapchat":  "Snapchat Browser",
		"twitter":   "Twitter Browser",
		"linkedin":  "LinkedIn Browser",
		"pinterest": "Pinterest Browser",
		"wechat":    "WeChat Browser",
		"line":      "Line Browser",
	},
	oses: map[string]string{
		"windows":     "Windows",
		"mac":         "macOS",
		"ios":         "iOS",
		"ipados":      "iOS", // * native files an iPad under iOS too (parseOSWithHint)
		"android":     "Android",
		"fire os":     "Android", // * a Kindle's user agent carries "Android", which native reads first
		"gnu/linux":   "Linux",
		"ubuntu":      "Linux",
		"kubuntu":     "Linux",
		"xubuntu":     "Linux",
		"lubuntu":     "Linux",
		"debian":      "Linux",
		"fedora":      "Linux",
		"mint":        "Linux",
		"arch linux":  "Linux",
		"centos":      "Linux",
		"red hat":     "Linux",
		"suse":        "Linux",
		"gentoo":      "Linux",
		"chrome os":   "ChromeOS",
		"freebsd":     "FreeBSD",
		"openbsd":     "OpenBSD",
		"netbsd":      "NetBSD",
		"tizen":       "Tizen",
		"kaios":       "KaiOS",
		"harmonyos":   "HarmonyOS",
		"playstation": "PlayStation",
		"xbox":        "Xbox",
		"nintendo":    "Nintendo",
		"webos":       "webOS",
	},
	referrers: matomoReferrers(),
}

// IsRealTag reports whether a utm_* value is a tag somebody set, rather than empty or a placeholder.
func IsRealTag(value string) bool {
	return value != "" && !notATag[strings.ToLower(value)]
}

// utmMediums spells the hand-made medium tags a closed channel list would miss the way Pulse's one
// channel classifier (database.channelCaseExpr) reads them: shared by every source, and extended
// from real fixtures as M6–M9 bring them. Only unambiguous spellings of a channel the classifier
// knows are listed; any other medium is kept as the source wrote it.
var utmMediums = map[string]string{
	"paid social": "paid_social", "social paid": "paid_social", "social-paid": "paid_social", "social_paid": "paid_social",
	"socialpaid": "paid_social", "social cpc": "paid_social", "social-cpc": "paid_social", "social_cpc": "paid_social",
	"cpc-social": "paid_social", "cpc_social": "paid_social",
	"paid search": "cpc", "paid-search": "cpc", "paid_search": "cpc",
	"e-mail": "email", "e_mail": "email", "e mail": "email",
	"affiliates": "affiliate",
}

// NormaliseUTMMedium is the utm_medium an imported row is stored with.
func NormaliseUTMMedium(value string) string {
	if v, ok := utmMediums[strings.ToLower(strings.TrimSpace(value))]; ok {
		return v
	}
	return value
}

// UTMMediumTargets lists every medium NormaliseUTMMedium maps to, for the test that proves the
// channel classifier names each one.
func UTMMediumTargets() []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range utmMediums {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// matomoReferrers is Matomo's referrer vocabulary: a FALLBACK the adapter uses only for a search-engine
// or social row with no `url`, whose host it reads first (a live row carries "http://google.com").
// Matomo's own names for the platforms are, where they overlap, Plausible's, so its table is the base,
// without its no-referrer label (Matomo marks a direct visit by referrer_type, never by a name).
func matomoReferrers() map[string]string {
	out := map[string]string{}
	for k, v := range plausible.referrers {
		if v != "Direct" {
			out[k] = v
		}
	}
	for k, v := range map[string]string{"google": "google.com", "bing": "bing.com", "yahoo": "yahoo.com"} {
		out[k] = v
	}
	return out
}

// ga4 is Google Analytics 4's vocabulary (PULSE-140, M5-g; design §3.4), for the Data API's own
// dimension values: deviceCategory, browser, operatingSystem and sessionSource.
//
// 🔑 THE NAMED COLLAPSE: GA4 reports an in-app browser by the WebView engine it runs in ("Safari
// (in-app)" on iOS, "Android Webview" on Android), never by the app, so native's ten in-app buckets
// (Instagram Browser, TikTok Browser, …; events.go's parseBrowser) have no GA4 equivalent. On imported
// days that traffic lands in the engine's row: Safari, or Chrome — which is what native itself stores
// for a WebView user agent carrying no app token (it carries "Chrome/…" or "Safari/…" and nothing
// else it knows). Disclosed on the confirm screen and in the docs, never guessed back apart.
//
// A label no row here names is stored cleaned and verbatim ("Mozilla Compatible Agent", "Internet
// Explorer", "Windows Phone"): an unknown browser stays its own row.
var ga4 = &Table{
	// * GA4 gives region and city NAMES ("California", "London"): a region is kept, a city cleaned the
	// * one way native's lookup cleans it.
	cityFn:     func(name string) (string, bool) { return geoip.CleanCityName(name), true },
	PlaceNames: true,
	devices: map[string]string{
		"desktop": "desktop",
		"mobile":  "mobile",
		"tablet":  "tablet",
		// * native has no TV class: a TV's user agent is neither a phone's nor a tablet's, so desktop.
		"smart tv": "desktop",
	},
	browsers: map[string]string{
		"chrome":           "Chrome",
		"safari":           "Safari",
		"safari (in-app)":  "Safari",
		"android webview":  "Chrome",
		"edge":             "Edge",
		"firefox":          "Firefox",
		"samsung internet": "Samsung Internet",
		"opera":            "Opera",
		"opera mini":       "Opera",
		"amazon silk":      "Silk",
		"yabrowser":        "Yandex Browser",
		"uc browser":       "UC Browser",
	},
	oses: map[string]string{
		"windows":   "Windows",
		"macintosh": "macOS",
		"ios":       "iOS",
		"android":   "Android",
		"linux":     "Linux",
		"chrome os": "ChromeOS",
		"tizen":     "Tizen",
		"kaios":     "KaiOS",
		"freebsd":   "FreeBSD",
	},
	referrers: ga4Referrers(),
}

// ga4Referrers maps GA4's sessionSource onto Pulse's hostname convention. A referral's source is
// already the referring host ("news.ycombinator.com", "l.facebook.com") and needs no entry; a search
// engine's organic source is its short name ("google", "bing"), which becomes the host native stores
// for a click from it; a hand-tagged utm_source shares Plausible's names for the platforms. GA4's own
// "(direct)" is Direct (the adapter reads direct traffic from its own report, which splits Direct
// from Shared Link by landing page; this entry only keeps a stray one out of the label path).
func ga4Referrers() map[string]string {
	out := map[string]string{}
	for k, v := range plausible.referrers {
		if v != "Direct" {
			out[k] = v
		}
	}
	for k, v := range map[string]string{
		"google": "google.com", "bing": "bing.com", "yahoo": "yahoo.com", "duckduckgo": "duckduckgo.com",
		"baidu": "baidu.com", "yandex": "yandex.com", "ecosia": "ecosia.org", "qwant": "qwant.com",
		"naver": "naver.com", "seznam": "seznam.cz", "(direct)": "Direct",
	} {
		out[k] = v
	}
	return out
}
