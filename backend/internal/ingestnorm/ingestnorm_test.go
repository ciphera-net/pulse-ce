package ingestnorm

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/pagerules"
)

// * The native helpers are EXTRACTED from events.go and must return what the inline code stored,
// * quirks included. These pin the quirks; the events handler tests pin the wiring.

func TestURLPathIsNativesPath(t *testing.T) {
	for raw, want := range map[string]string{
		"https://example.com/blog/post?utm_source=x": "/blog/post",
		"https://example.com/about/":                 "/about",
		"https://example.com/about//":                "/about",
		"https://example.com/":                       "/",
		"https://example.com":                        "/",
		"https://example.com/a%20b":                  "/a b",
		"https://example.com/a%3Fb":                  "/a?b",
		"https://example.com//":                      "",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := URLPath(u); got != want {
			t.Errorf("URLPath(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := URLPath(nil); got != "/" {
		t.Errorf("an unparsable URL stores %q, want /", got)
	}
}

func TestReferrerHostKeepsNativesSpelling(t *testing.T) {
	for raw, want := range map[string]string{
		"https://www.google.com/search?q=x": "google.com",
		// PUL-24: lower case and no trailing dot (this pinned "keeps case" when PULSE-107 extracted
		// the helper unchanged); the port is still kept.
		"https://News.Example.com:8443/x":     "news.example.com:8443",
		"https://WWW.Example.com/":            "example.com",
		"https://kknow.cc./":                  "kknow.cc",
		"https://www.beyii.com.":              "beyii.com",
		"https://kknow.cc.:8443/":             "kknow.cc:8443",
		"android-app://com.linkedin.android/": "linkedin.com",
		"android-app://com.android.chrome":    "google.com",
		"https://www.www.example.com/":        "www.example.com",
		"http://t.co/abc":                     "t.co",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := ReferrerHost(u); got != want {
			t.Errorf("ReferrerHost(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNativeLabelsAndCases(t *testing.T) {
	if NoReferrerLabel("/") != "Direct" || NoReferrerLabel("/pricing") != "Shared Link" {
		t.Error("no-referrer labels changed")
	}
	if !IsOwnHost("WWW.Example.com", "example.com") || IsOwnHost("blog.example.com", "example.com") || !IsOwnHost("example.com", "www.example.com") {
		t.Error("IsOwnHost: exact host, www. and case aside")
	}
	if CountryCode("be") != "BE" || ScreenResolution(1920, 1080) != "1920x1080" || ScreenResolution(-1, 0) != "-1x0" {
		t.Error("country or screen spelling changed")
	}
	if got := TruncateLanguage("en-US"); got != "en-US" {
		t.Errorf("TruncateLanguage(en-US) = %q", got)
	}
	if got := TruncateLanguage(strings.Repeat("a", 25)); len(got) != 20 {
		t.Errorf("TruncateLanguage cuts to %d bytes, want 20", len(got))
	}
	if StripHTML("<b>x</b>") != "bx/b" {
		t.Error("StripHTML changed")
	}
}

func TestApplyPageRulesIsNativesOrder(t *testing.T) {
	var rules []pagerules.Rule
	if err := json.Unmarshal([]byte(`[{"type":"exclude","pattern":"/admin/**"},{"type":"group","pattern":"/blog/*","label":"/blog/:slug"}]`), &rules); err != nil {
		t.Fatal(err)
	}
	if _, _, excluded := ApplyPageRules(rules, true, nil, "/admin/users"); !excluded {
		t.Error("an exclude rule must exclude")
	}
	stored, raw, excluded := ApplyPageRules(rules, true, nil, "/blog/hello")
	if excluded || stored != "/blog/:slug" || raw == nil || *raw != "/blog/hello" {
		t.Errorf("group rule: %q %v %v", stored, raw, excluded)
	}
	// * No manual match: auto-grouping, only when the site has it on.
	stored, raw, _ = ApplyPageRules(rules, true, nil, "/orders/12345")
	if stored == "/orders/12345" || raw == nil {
		t.Errorf("auto-group: %q %v", stored, raw)
	}
	if stored, raw, _ = ApplyPageRules(rules, false, nil, "/orders/12345"); stored != "/orders/12345" || raw != nil {
		t.Errorf("auto-group off: %q %v", stored, raw)
	}
	// * A manual group wins over auto-grouping (never both).
	if stored, _, _ = ApplyPageRules(rules, true, nil, "/blog/12345"); stored != "/blog/:slug" {
		t.Errorf("a manual rule must win: %q", stored)
	}
	if stored, raw, excluded = ApplyPageRules(nil, false, nil, "/x"); stored != "/x" || raw != nil || excluded {
		t.Errorf("no rules: %q %v %v", stored, raw, excluded)
	}
}

func TestApplyPageRulesLearnedParentsAndKeep(t *testing.T) {
	learned := []pagerules.LearnedDynamicParent{
		{Template: "/sites/:id/visitors", Children: 169, Share: 1.0},
	}

	// * Shape auto-group and a learned parent compose, and raw stays nil — PULSE-128 design §3.1's
	// * privacy rule: a learned-parent child may be a capability, so it never lives in raw_path,
	// * even though shape grouping touched the uuid earlier in the same path.
	stored, raw, excluded := ApplyPageRules(nil, true, learned, "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC")
	if excluded {
		t.Fatal("must not be excluded")
	}
	if stored != "/sites/:id/visitors/:id" {
		t.Errorf("stored = %q, want /sites/:id/visitors/:id", stored)
	}
	if raw != nil {
		t.Errorf("raw = %q, want nil", *raw)
	}

	// * A "keep" rule stores the path verbatim, ahead of both grouping stages.
	keepRules := []pagerules.Rule{{Type: "keep", Pattern: "/sites/**"}}
	stored, raw, excluded = ApplyPageRules(keepRules, true, learned, "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC")
	if excluded || raw != nil || stored != "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083/visitors/YmlnZ2VzdC" {
		t.Errorf("keep: got (%q, %v, %v)", stored, raw, excluded)
	}
}

func TestCleanPathAppliesTheAllowlist(t *testing.T) {
	values := url.Values{"foo": {"bar"}, "utm_source": {"x"}, "token": {"secret"}}
	if got := CleanPath("/page", values, []string{"foo"}); got != "/page?foo=bar" {
		t.Errorf("CleanPath = %q, want /page?foo=bar", got)
	}
	// * Nothing allowed survives: the path is unchanged, no bare "?".
	if got := CleanPath("/page", values, nil); got != "/page" {
		t.Errorf("CleanPath with no allowlist = %q, want /page", got)
	}
	// * Deterministic ordering regardless of the input map's iteration order.
	values2 := url.Values{"b": {"2"}, "a": {"1"}}
	if got := CleanPath("/page", values2, []string{"a", "b"}); got != "/page?a=1&b=2" {
		t.Errorf("CleanPath ordering = %q, want /page?a=1&b=2", got)
	}
}

// * The import rules.

func TestImportPath(t *testing.T) {
	for in, want := range map[string]string{
		"/":                  "/",
		"/pricing":           "/pricing",
		"/pricing/":          "/pricing",
		"/a%20b":             "/a b",
		"/caf%C3%A9":         "/café",
		"/a%3Fb":             "/a?b", // decoded once, like native; not a query
		"/q?utm_source=x#f":  "/q",
		"/a%2520b":           "/a%20b", // ONCE
		"/a%00b":             "/ab",    // a decoded control is cleaned
		"/./a":               "/./a",
		"/%2F/evil.example":  "",
		"//evil.example/x":   "",
		"https://evil/x":     "",
		"javascript:alert()": "",
		"/a\\b":              "",
		"/a%5Cb":             "",
		"/a/../b":            "",
		"/a/%2E%2E/b":        "",
		"relative":           "",
		"(not set)":          "",
		"":                   "",
		"/%zz":               "",
	} {
		got, ok := ImportPath(in)
		if want == "" {
			if ok {
				t.Errorf("ImportPath(%q) = %q, want refused", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("ImportPath(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestImportReferrer(t *testing.T) {
	const site = "example.com"
	for in, want := range map[string]string{
		"":                                   "Direct",
		"(not set)":                          "Direct",
		"direct":                             "Direct",
		"Shared Link":                        "Shared Link",
		"google.com":                         "google.com",
		"www.Google.com":                     "google.com",
		"https://www.google.com/search":      "google.com",
		"news.ycombinator.com/item?id=1":     "news.ycombinator.com",
		"Other.example:8080":                 "other.example", // port stripped
		"blog.example.com":                   "blog.example.com",
		"www.example.com":                    "Direct", // the site's own host
		"https://example.com/":               "Direct",
		"müller.de":                          "xn--mller-kva.de",
		"android-app://com.linkedin.android": "linkedin.com",
		"linkedin":                           "LinkedIn",
		"Hacker News":                        "Hacker News",
		"newsletter":                         "Newsletter",
		"bad_host.com":                       "bad_host.com",
		"-bad.com":                           "-bad.com",
		// * A URL is its host or Unknown, never a label (PULSE-107 red team).
		"http://[::1]:8080/path":         "[::1]",
		"[2001:DB8::1]":                  "[2001:db8::1]",
		"https://bad_host.com/x":         "Unknown",
		"bad_host.com/x?token=1":         "Unknown",
		"https://user:secret@evil.com/x": "Unknown",
	} {
		if got := ImportReferrer(in, site); got != want {
			t.Errorf("ImportReferrer(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestImportReferrerHost(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM:443":                "example.com",
		"www.example.com.":               "example.com",
		"https://u@evil.com":             "",
		"exa mple.com":                   "",
		"a..b":                           "",
		"host:port":                      "",
		strings.Repeat("a", 64) + ".com": "",
		"[::1]":                          "[::1]",
		"[::1]:":                         "[::1]",
		"http://[2001:DB8::0:1]:80/":     "[2001:db8::1]",
		"[::1]x":                         "",
		"[::1":                           "",
		"[fe80::1%eth0]":                 "",
		"[192.0.2.1]":                    "",
	} {
		got, ok := ImportReferrerHost(in)
		if want == "" {
			if ok {
				t.Errorf("ImportReferrerHost(%q) = %q, want refused", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("ImportReferrerHost(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestImportCountryScreenLanguage(t *testing.T) {
	for in, want := range map[string]string{"BE": "BE", "be": "BE", " nl ": "NL", "XK": "XK", "ZZ": "Unknown", "XX": "Unknown",
		"": "Unknown", "BEL": "Unknown", "(not set)": "Unknown"} {
		if got := ImportCountry(in); got != want {
			t.Errorf("ImportCountry(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"1920x1080": "1920x1080", "01920x01080": "1920x1080", "00x00": "Unknown",
		"1920X1080": "Unknown", "1x1": "Unknown", "123456x1": "Unknown", "Desktop": "Unknown", "": "Unknown"} {
		if got := ImportScreenResolution(in); got != want {
			t.Errorf("ImportScreenResolution(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"en": "en", "EN": "en", "en-us": "en-US", "en_GB": "en-GB", "zh-hant-tw": "zh-Hant-TW",
		"es-419": "es-419", "english": "Unknown", "e": "Unknown", "en-": "Unknown", "": "Unknown",
		"de-DE-x-private-long1": "de-DE-x-private-long"} {
		if got := ImportLanguage(in); got != want {
			t.Errorf("ImportLanguage(%q) = %q, want %q", in, got, want)
		}
	}
	if len(countryCodes) != 250 {
		t.Fatalf("%d country codes, want the 249 assigned ones and XK", len(countryCodes))
	}
}

// TestIsLocalReferrerHost (PUL-24): a local machine is never a referring site. The positive cases
// are the shapes measured on production (localhost on many ports, a LAN machine on :8000) plus the
// address families; the negative ones are public hosts that must keep their row.
func TestIsLocalReferrerHost(t *testing.T) {
	local := []string{"localhost", "localhost:39175", "LOCALHOST:3000", "gladys:8000", "gladys", "dev.localhost:5173",
		"printer.local", "nas.lan", "svc.internal", "router.home.arpa", "127.0.0.1", "127.0.0.1:8080",
		"10.0.0.5", "192.168.1.4:8000", "172.16.3.2", "169.254.1.1", "0.0.0.0", "[::1]", "[::1]:3000", "[fe80::1]", "[fd00::1]"}
	for _, h := range local {
		if !IsLocalReferrerHost(h) {
			t.Errorf("IsLocalReferrerHost(%q) = false, want true", h)
		}
	}
	public := []string{"google.com", "t.co", "hosters.online-fix.me:2053", "8.8.8.8", "[2001:4860:4860::8888]",
		"linkedin.com", "uneed.best", "blog.example.local.example.com", "localhost.example.com", ""}
	for _, h := range public {
		if IsLocalReferrerHost(h) {
			t.Errorf("IsLocalReferrerHost(%q) = true, want false", h)
		}
	}
}

// TestNativeReferrer (PUL-24) pins what native ingest stores for each referrer shape measured on
// production on 13-10-2026, and that every other shape is stored as before.
func TestNativeReferrer(t *testing.T) {
	const site = "example.com"
	none := []string{
		"about://newtab", "about:blank", "chrome://newtab/", "edge://newtab", "chrome-extension://abcdef/popup.html",
		// a dotted host under a non-web scheme: only the scheme rule decides these (the hosts above are
		// single labels, so the local-host rule would catch them anyway)
		"ftp://files.example.org/", "chrome://settings.google.com/",
		"http://localhost:3000/", "http://localhost", "http://gladys:8000/", "http://192.168.1.4:8080/x", "http://[::1]:3000/",
		"localhost:39175", "newtab", "example.com/", "WWW.Example.com/pricing",
	}
	for _, raw := range none {
		if got, ok := NativeReferrer(raw, site); ok {
			t.Errorf("NativeReferrer(%q) = %q, want no referrer", raw, got)
		}
	}
	for raw, want := range map[string]string{
		"https://www.google.com/search?q=x":   "google.com",
		"http://whaletail-forum.com/t/1":      "whaletail-forum.com",
		"https://kknow.cc./":                  "kknow.cc",
		"https://News.Example.org:8443/x":     "news.example.org:8443",
		"android-app://com.linkedin.android/": "linkedin.com",
		"https://8.8.8.8/":                    "8.8.8.8",
		"Erome.com/":                          "erome.com", // a client sent it bare: the host it names
		"kkk.com":                             "kkk.com",
		"kkk.com:8080":                        "kkk.com", // Go reads "kkk.com" as a scheme here; still a host
		"foo bar":                             "foo bar", // not a host: stored untouched, as before
	} {
		if got, ok := NativeReferrer(raw, site); !ok || got != want {
			t.Errorf("NativeReferrer(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
}
