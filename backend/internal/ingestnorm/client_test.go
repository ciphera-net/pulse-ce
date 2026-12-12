package ingestnorm

import "testing"

// * The five parsers are MOVED from internal/api's events.go (byte for byte), and ParseClient is the
// * combination CreateEventHandler stores. The unit tests below are the ones internal/api kept running
// * through its aliases, mirrored here so the leaf pins its own rules; the golden table pins the triple
// * for real browsers. internal/api carries the same table against the handler's aliases and against the
// * event the handler actually stores (events_client_triple_test.go): change a row in both or in neither.

// clientGoldenUA is the one User-Agent iPadOS 13+ shares with macOS desktop Safari: byte-identical, so
// only the client_os_hint tells the two apart.
const clientGoldenUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15"

type clientGolden struct {
	name    string
	ua      string
	w, h    int
	hint    string
	device  string
	browser string
	os      string
}

// clientGoldens are real User-Agent strings with the viewport and hint the tracker would send beside
// them, and the triple native ingest stores today. Captured from the code as it was BEFORE the move
// (internal/api/events.go at 0919fcb4), not from this package.
var clientGoldens = []clientGolden{
	{"iPhone Safari", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1", 390, 844, "", "mobile", "Safari", "iOS"},
	{"Android Chrome", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36", 412, 915, "", "mobile", "Chrome", "Android"},
	{"Samsung Internet", "Mozilla/5.0 (Linux; Android 14; SAMSUNG SM-S921B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/25.0 Chrome/121.0.0.0 Mobile Safari/537.36", 384, 824, "", "mobile", "Samsung Internet", "Android"},
	{"Chrome on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36", 1920, 1080, "", "desktop", "Chrome", "Windows"},
	{"Chrome on macOS", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36", 1728, 1117, "", "desktop", "Chrome", "macOS"},
	{"Safari on macOS", clientGoldenUA, 1512, 982, "", "desktop", "Safari", "macOS"},
	{"Firefox on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:128.0) Gecko/20100101 Firefox/128.0", 1920, 1080, "", "desktop", "Firefox", "Windows"},
	{"Edge on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36 Edg/126.0.0.0", 1536, 864, "", "desktop", "Edge", "Windows"},
	{"Instagram in-app browser on iPhone", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 330.0.0.0.0 (iPhone14,2; iOS 17_5; en_US)", 390, 844, "", "mobile", "Instagram Browser", "iOS"},
	// * iPad Safari. With the hint the tracker sends (maxTouchPoints > 1 on a MacIntel platform) it is a
	// * tablet on iOS at every width, mini included; without it the UA says macOS Safari, so the device
	// * comes from the width alone: a desktop at the Pro 12.9's 1024, a tablet at the Air's 820.
	{"iPad Pro 12.9 Safari, iPadOS hint", clientGoldenUA, 1024, 1366, "iPadOS", "tablet", "Safari", "iOS"},
	{"iPad mini Safari, iPadOS hint", clientGoldenUA, 744, 1133, "iPadOS", "tablet", "Safari", "iOS"},
	{"iPad Pro 12.9 Safari, no hint", clientGoldenUA, 1024, 1366, "", "desktop", "Safari", "macOS"},
	{"iPad Air Safari, no hint", clientGoldenUA, 820, 1180, "", "tablet", "Safari", "macOS"},
	// * Only "iPadOS" is trusted; any other hint is ignored.
	{"iPad Safari, untrusted hint", clientGoldenUA, 1024, 1366, "Windows", "desktop", "Safari", "macOS"},
}

func TestParseClientGolden(t *testing.T) {
	for _, g := range clientGoldens {
		t.Run(g.name, func(t *testing.T) {
			device, browser, os := ParseClient(g.ua, g.w, g.h, g.hint)
			if device != g.device || browser != g.browser || os != g.os {
				t.Errorf("ParseClient(%q, %d, %d, %q) = (%q, %q, %q), want (%q, %q, %q)",
					g.ua, g.w, g.h, g.hint, device, browser, os, g.device, g.browser, g.os)
			}
			// * ParseClient IS the combination the handler stores: the hinted device and OS, the
			// * unhinted-by-nature browser. Spelled out so the leaf cannot drift from its own parts.
			if device != ParseDeviceTypeWithHint(g.ua, g.w, g.h, g.hint) || browser != ParseBrowser(g.ua) || os != ParseOSWithHint(g.ua, g.hint) {
				t.Errorf("ParseClient(%q, %d, %d, %q) is not (ParseDeviceTypeWithHint, ParseBrowser, ParseOSWithHint)", g.ua, g.w, g.h, g.hint)
			}
		})
	}
}

// * A request with no User-Agent header reaches the parsers as "Unknown" (the handler substitutes it),
// * and that has to read exactly as the empty string does: no browser, no OS, the device from the
// * viewport alone.
func TestParseClientUnknownUserAgentReadsAsEmpty(t *testing.T) {
	for _, vp := range []struct{ w, h int }{{0, 0}, {390, 844}, {820, 1180}, {1920, 1080}} {
		d1, b1, o1 := ParseClient("Unknown", vp.w, vp.h, "")
		d2, b2, o2 := ParseClient("", vp.w, vp.h, "")
		if d1 != d2 || b1 != b2 || o1 != o2 {
			t.Errorf("viewport %dx%d: \"Unknown\" gives (%q, %q, %q) but \"\" gives (%q, %q, %q)", vp.w, vp.h, d1, b1, o1, d2, b2, o2)
		}
		if b1 != "" || o1 != "" {
			t.Errorf("viewport %dx%d: a request with no User-Agent must have no browser and no OS, got (%q, %q)", vp.w, vp.h, b1, o1)
		}
	}
}

func TestParseDeviceType(t *testing.T) {
	tests := []struct {
		ua     string
		width  int
		height int
		want   string
	}{
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 14_0 like Mac OS X)", 375, 667, "mobile"},
		{"Mozilla/5.0 (iPad; CPU OS 14_0 like Mac OS X)", 768, 1024, "tablet"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0", 1920, 1080, "desktop"},
		{"", 100, 100, "mobile"},
	}
	for _, tt := range tests {
		got := ParseDeviceType(tt.ua, tt.width, tt.height)
		if got != tt.want {
			t.Errorf("ParseDeviceType(%q, %d, %d) = %q, want %q", tt.ua, tt.width, tt.height, got, tt.want)
		}
	}
}

func TestParseBrowser(t *testing.T) {
	tests := []struct {
		ua   string
		want string
	}{
		{"Mozilla/5.0 Chrome/120.0", "Chrome"},
		{"Mozilla/5.0 Firefox/121.0", "Firefox"},
		{"Mozilla/5.0 Safari/537.36", "Safari"},
		{"Mozilla/5.0 Edg/120.0", "Edge"},
		{"Unknown", ""},
		// In-app browsers: must match before generic Chrome/Safari
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/438.0.0;FBBV/570840369;FBDV/iPhone14,2;FBMD/iPhone;FBSN/iOS;FBSV/17.0;FBSS/3;FBID/phone;FBLC/en_US;FBOP/5]", "Facebook Browser"},
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 FB_IAB/FB4A;FBAV/438.0.0.41.116;", "Facebook Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 312.0.0.0.0 (iPhone14,2; iOS 17_0; en_US)", "Instagram Browser"},
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 Instagram 312.0.0.0.0 Android", "Instagram Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Barcelona 338.0.0.0.0", "Threads Browser"},
		{"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 BytedanceWebview/d8a21c6", "TikTok Browser"},
		{"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 musical_ly_2023", "TikTok Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Snapchat/12.70.0", "Snapchat Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Twitter for iPhone", "Twitter Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 LinkedInApp/9.29.4213", "LinkedIn Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Pinterest/11.14", "Pinterest Browser"},
		{"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 MicroMessenger/8.0.44", "WeChat Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Line/14.5.0", "Line Browser"},
	}
	for _, tt := range tests {
		got := ParseBrowser(tt.ua)
		if got != tt.want {
			t.Errorf("ParseBrowser(%q) = %q, want %q", tt.ua, got, tt.want)
		}
	}
}

func TestParseOS(t *testing.T) {
	tests := []struct {
		ua   string
		want string
	}{
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "Windows"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "macOS"},
		{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "Linux"},
		// Real Android UAs contain "Linux" — must still detect as Android
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36", "Android"},
		// Real iOS UAs contain "like Mac OS X" — must still detect as iOS
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", "iOS"},
		{"Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", "iOS"},
		{"Unknown", ""},
	}
	for _, tt := range tests {
		got := ParseOS(tt.ua)
		if got != tt.want {
			t.Errorf("ParseOS(%q) = %q, want %q", tt.ua, got, tt.want)
		}
	}
}

func TestParseOSWithHint(t *testing.T) {
	// Real iPadOS 13+ Safari UA is byte-identical to macOS desktop Safari.
	iPadSafariUA := clientGoldenUA

	// Without the hint, it's classified as macOS (server can't tell).
	if got := ParseOS(iPadSafariUA); got != "macOS" {
		t.Errorf("ParseOS iPad UA without hint = %q, want macOS", got)
	}

	// With the iPadOS hint, it's correctly mapped to iOS.
	if got := ParseOSWithHint(iPadSafariUA, "iPadOS"); got != "iOS" {
		t.Errorf("ParseOSWithHint iPad UA with iPadOS hint = %q, want iOS", got)
	}

	// Empty hint falls through to UA parsing.
	if got := ParseOSWithHint(iPadSafariUA, ""); got != "macOS" {
		t.Errorf("ParseOSWithHint iPad UA with empty hint = %q, want macOS", got)
	}

	// Untrusted hint values are ignored — only "iPadOS" is honored.
	if got := ParseOSWithHint(iPadSafariUA, "Windows"); got != "macOS" {
		t.Errorf("ParseOSWithHint iPad UA with spoofed hint should fall through = %q, want macOS", got)
	}
	if got := ParseOSWithHint("Mozilla/5.0 (X11; Linux x86_64) Chrome/120.0.0.0", "Linux"); got != "Linux" {
		t.Errorf("ParseOSWithHint Linux UA with Linux hint = %q, want Linux (from UA, hint ignored)", got)
	}
}

func TestParseDeviceTypeWithHint(t *testing.T) {
	iPadSafariUA := clientGoldenUA

	// iPad Pro 12.9" (1024 width) falls into "desktop" in the width-based fallback without the hint.
	if got := ParseDeviceType(iPadSafariUA, 1024, 1366); got != "desktop" {
		t.Errorf("ParseDeviceType iPad Pro 12.9 without hint = %q, want desktop (demonstrates the bug the hint fixes)", got)
	}

	// With the hint, it's forced to "tablet" regardless of screen width.
	if got := ParseDeviceTypeWithHint(iPadSafariUA, 1024, 1366, "iPadOS"); got != "tablet" {
		t.Errorf("ParseDeviceTypeWithHint iPad Pro 12.9 with hint = %q, want tablet", got)
	}
	if got := ParseDeviceTypeWithHint(iPadSafariUA, 834, 1194, "iPadOS"); got != "tablet" {
		t.Errorf("ParseDeviceTypeWithHint iPad Pro 11 with hint = %q, want tablet", got)
	}
	if got := ParseDeviceTypeWithHint(iPadSafariUA, 744, 1133, "iPadOS"); got != "tablet" {
		t.Errorf("ParseDeviceTypeWithHint iPad mini with hint = %q, want tablet (overrides width<768 mobile fallback)", got)
	}

	// Empty/untrusted hints fall through.
	if got := ParseDeviceTypeWithHint(iPadSafariUA, 1024, 1366, ""); got != "desktop" {
		t.Errorf("ParseDeviceTypeWithHint with empty hint = %q, want desktop", got)
	}
	if got := ParseDeviceTypeWithHint(iPadSafariUA, 1024, 1366, "Windows"); got != "desktop" {
		t.Errorf("ParseDeviceTypeWithHint with spoofed hint = %q, want desktop", got)
	}
}
