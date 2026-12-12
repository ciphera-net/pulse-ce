package classify

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// TestClassifyUAIsTotalAndDisjoint: every input resolves to exactly one class, and every class is
// reachable.
//
// Totality matters because the alternative is a silent empty string in a column that rules read.
// Reachability matters for the opposite reason: a class nothing can reach is a value in the public
// enum that means nothing, and the enum is frozen — an adopter would have to carry it forever.
func TestClassifyUAIsTotalAndDisjoint(t *testing.T) {
	samples := map[UAClass]string{
		UAAbsent:      "",
		UADeclaredBot: "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		UAHeadless:    "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 HeadlessChrome/126.0.0.0 Safari/537.36",
		UAHTTPClient:  "curl/8.7.1",
		UAInApp:       "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 [FBAN/FBIOS;FBAV/468.0]",
		UABrowser:     "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/126.0.0.0 Safari/537.36",
		UAUnknown:     "something-nobody-has-ever-sent/1",
	}
	if len(samples) != len(AllUAClasses()) {
		t.Fatalf("the enum has %d values but only %d are exercised — an unreachable class is a value adopters carry forever for nothing", len(AllUAClasses()), len(samples))
	}
	for want, ua := range samples {
		if got := UA(ua); got != want {
			t.Errorf("UA(%q) = %q, want %q", ua, got, want)
		}
		if !want.Valid() {
			t.Errorf("class %q is produced but not Valid()", want)
		}
	}
}

// TestGenericBotTokensAreWordAnchored is the safety property of the whole change, and it is not
// theoretical.
//
// Matched mid-word, `bot` and `scanner` take CUBOT phones, BOTIM and CamScanner — brands deployed
// in exactly the Pakistani and diaspora audience every realised false positive has come from, and
// the exposed population is 52.5% of everything Pulse accepts (10,459 accepted sessions are
// country=PK AND os=Android). A match here is INSTANT, PRE-STORAGE and IRREVERSIBLE, and after the
// raw string is dropped there is nothing left to diagnose it with.
//
// Realised exposure over 150 days is zero: cubot 0 rows, botim 0, camscanner 0, yandexsearch 0,
// okhttp 0, across all 10,747 UA-bearing quarantined rows. This test is what keeps it zero when
// somebody adds a token.
func TestGenericBotTokensAreWordAnchored(t *testing.T) {
	mustNotBeBot := []struct{ ua, why string }{
		{"Mozilla/5.0 (Linux; Android 12; CUBOT NOTE 20) AppleWebKit/537.36 Chrome/120 Mobile Safari/537.36", "CUBOT is a phone brand sold into this exact audience"},
		{"Mozilla/5.0 (Linux; Android 11; BOTIM) AppleWebKit/537.36 Chrome/119 Mobile Safari/537.36", "BOTIM is a VoIP app widely used in the Gulf"},
		{"Mozilla/5.0 (Linux; Android 13; CamScanner/6.1) AppleWebKit/537.36 Chrome/121 Mobile Safari/537.36", "CamScanner is a document scanner app"},
		{"Mozilla/5.0 (Linux; Android 10) AppleWebKit/537.36 Chrome/118 Mobile Safari/537.36 Robot-Vacuum-Companion/2", "a hyphen is a boundary, but `Robot` is not the token `bot`"},
	}
	for _, tc := range mustNotBeBot {
		if got := UA(tc.ua); got == UADeclaredBot {
			t.Errorf("a real device was classified as a declared crawler — %s\n  %s", tc.why, tc.ua)
		}
	}

	mustBeBot := []struct{ ua, why string }{
		{"SomeCrawler; bot; +http://example.com", "a standalone token still matches"},
		{"AdsBot-Google (+http://www.google.com/adsbot.html)", "98 production rows — recovered by the literal list, not by anchoring"},
		{"SEBot-WA", "10 production rows"},
		{"Mozilla/5.0 (compatible; YisouSpider/5.0; +http://www.yisou.com/help/help_faq.html)", "3 production rows"},
		{"Mozilla/5.0 (compatible; AhrefsSiteAudit/6.1; +http://ahrefs.com/robot/site-audit)", "2 production rows"},
	}
	for _, tc := range mustBeBot {
		if got := UA(tc.ua); got != UADeclaredBot {
			t.Errorf("a declared crawler was classified %q, want declared_bot — %s\n  %s", got, tc.why, tc.ua)
		}
	}
}

// TestOkhttpIsNotAnHTTPClient.
//
// An okhttp-suffixed User-Agent is a real Android WebView. Measured lifetime yield of the entire
// HTTP-library block over 150 days: curl 2 events, everything else 0 — against a live latent false
// positive on a customer's own audience. Two events of value is not a trade worth making, and
// non-JS clients never reach the collector anyway: the Origin/Referer gate rejects them, and those
// two curl events are what "porous but effective" looks like.
func TestOkhttpIsNotAnHTTPClient(t *testing.T) {
	ua := "Mozilla/5.0 (Linux; Android 12) AppleWebKit/537.36 Chrome/120 Mobile Safari/537.36 okhttp/4.9.0"
	if got := UA(ua); got == UAHTTPClient || got == UADeclaredBot {
		t.Errorf("an Android WebView carrying okhttp was classified %q", got)
	}
}

// TestElectronAppsAreInAppNotHeadless: a desktop app built on Electron (Slack, Teams, Discord) carries
// both `electron` (an in-app token) and `electron/` (a headless token), so the order of the two checks
// in UA decides its stored class. In-app comes first: these are people opening a link inside an app.
// Until 26-11-2026 the order was covered from the previous bot filter's engine, which convicted the
// headless class before storage; nothing acts on the class since, and this is its only test.
func TestElectronAppsAreInAppNotHeadless(t *testing.T) {
	for _, ua := range []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Teams/24295.605.3225.8804 Chrome/130.0.0.0 Electron/33.2.1 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Slack/4.41.105 Chrome/130.0.6723.137 Electron/33.2.1 Safari/537.36 Sonic Slack_SSB/4.41.105",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) discord/1.0.9175 Chrome/128.0.6613.186 Electron/32.2.7 Safari/537.36",
	} {
		if got := UA(ua); got != UAInApp {
			t.Errorf("an Electron desktop app was classified %q, want %q: %s", got, UAInApp, ua)
		}
	}
}

// TestClassifyUAAgainstProductionStrings runs the classifier over every frozen production string.
//
// This is the only historical validation the classifier can ever have. `events` carries no
// User-Agent and never will, so the taxonomy can be checked for precision on the CONVICTED side
// and can never be checked for recall on the accepted side. That was true before the decision to
// drop the column and the decision does not change it — but it does mean this file is the whole of
// the evidence, so the test fails loudly if it goes missing rather than skipping.
func TestClassifyUAAgainstProductionStrings(t *testing.T) {
	f, err := os.Open("testdata/ua_fixture.tsv")
	if err != nil {
		t.Fatalf("the frozen fixture is missing: %v\nIt is the only substrate on which this classifier can be validated at all.", err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n := 0
	seen := map[UAClass]int{}
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed fixture line: %q", line)
		}
		want, ua := UAClass(parts[0]), parts[1]
		if got := UA(ua); got != want {
			t.Errorf("classification changed for a production string: got %q, want %q\n  %s", got, want, ua)
		}
		seen[want]++
		n++
	}
	if n < 40 {
		t.Fatalf("only %d fixture strings were read — a truncated fixture makes this test pass while checking almost nothing", n)
	}
	// * Both classes must be represented, or the fixture is only exercising one half of the
	// * distinction it exists to pin.
	if seen[UADeclaredBot] == 0 || seen[UAHeadless] == 0 {
		t.Fatalf("the fixture covers only one class: %v", seen)
	}
	t.Logf("validated %d production strings: %v", n, seen)
}
