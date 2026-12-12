package botfilter

import (
	"go/parser"
	"go/token"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The package must stay publishable on its own: no import from the rest of the backend.
func TestImportsNothingFromTheBackend(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			if strings.Contains(imp.Path.Value, "github.com/ciphera/") {
				t.Errorf("%s imports %s: botfilter must import nothing from the backend", f, imp.Path.Value)
			}
		}
	}
}

var (
	winter = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	summer = time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
)

func TestClockAgreesWithCountry(t *testing.T) {
	cases := []struct {
		name                  string
		tz, country, browser  string
		at                    time.Time
		wantAgrees, wantKnown bool
	}{
		{"Vietnam on a Windows zone name", "Asia/Bangkok", "VN", "Chrome", winter, true, true},
		{"Saigon alias", "Asia/Saigon", "VN", "Chrome", winter, true, true},
		{"US with a Berlin clock", "Europe/Berlin", "US", "Chrome", winter, false, true},
		{"Bangladesh with a Singapore clock", "Asia/Singapore", "BD", "Chrome", winter, false, true},
		{"Colombia on New York time in winter", "America/New_York", "CO", "Chrome", winter, true, true},
		{"Brazil on New York time (Acre is UTC-5)", "America/New_York", "BR", "Chrome", winter, true, true},
		{"Brazil on Berlin time", "Europe/Berlin", "BR", "Chrome", winter, false, true},
		{"UK on UTC in winter", "UTC", "GB", "Chrome", winter, true, true},
		{"UK on UTC in summer", "UTC", "GB", "Chrome", summer, false, true},
		{"Firefox UTC says nothing", "UTC", "DE", "Firefox", winter, false, false},
		{"unknown country", "Europe/Paris", "", "Chrome", winter, false, false},
		{"unknown zone", "Mars/Olympus", "FR", "Chrome", winter, false, false},
		{"country without zones", "Europe/Belgrade", "XK", "Chrome", winter, false, false},
		{"fixed-offset zone", "Etc/GMT-1", "FR", "Chrome", winter, true, true},
	}
	for _, c := range cases {
		agrees, known := clockAgreesWithCountry(c.tz, c.country, c.browser, c.at)
		if agrees != c.wantAgrees || known != c.wantKnown {
			t.Errorf("%s: got agrees=%v known=%v, want %v %v", c.name, agrees, known, c.wantAgrees, c.wantKnown)
		}
	}
}

func TestImpossibleDevice(t *testing.T) {
	cases := []struct {
		name string
		d    Device
		at   time.Time
		want bool
	}{
		{"1x1 window", Device{Browser: "Chrome", OS: "Linux", ViewportW: 1, ViewportH: 1}, winter, true},
		{"POSIX locale", Device{Browser: "Chrome", Language: "en-US@posix", ViewportW: 1280, ViewportH: 800}, winter, true},
		{"iPhone 1920 wide", Device{Browser: "Safari", OS: "iOS", Type: "mobile", ViewportW: 1920, ViewportH: 1080}, winter, true},
		{"iPad Pro landscape", Device{Browser: "Safari", OS: "iOS", Type: "tablet", ViewportW: 1366, ViewportH: 1024}, winter, false},
		{"Android tablet 1442 wide", Device{Browser: "Chrome", OS: "Android", Type: "mobile", ViewportW: 1442, ViewportH: 829}, winter, false},
		{"Chrome on a UTC clock in Germany", Device{Browser: "Chrome", OS: "Windows", Timezone: "UTC", Country: "DE", ViewportW: 1280, ViewportH: 720}, winter, true},
		{"Chrome on Etc/Unknown in India", Device{Browser: "Chrome", Timezone: "Etc/Unknown", Country: "IN"}, winter, true},
		{"Firefox on a UTC clock in Germany", Device{Browser: "Firefox", OS: "Windows", Timezone: "UTC", Country: "DE"}, winter, false},
		{"Chrome on a UTC clock in Portugal in winter", Device{Browser: "Chrome", Timezone: "UTC", Country: "PT"}, winter, false},
		{"UTC clock with no country", Device{Browser: "Chrome", Timezone: "UTC"}, winter, false},
		{"ordinary laptop", Device{Browser: "Chrome", OS: "macOS", Type: "desktop", ViewportW: 1512, ViewportH: 860, Language: "nl-BE", Timezone: "Europe/Brussels", Country: "BE"}, winter, false},
	}
	for _, c := range cases {
		if got := c.d.impossible(c.at); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func desktopVisit() Visit {
	return Visit{
		Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1812, ViewportH: 776, Language: "en-US", Timezone: "Europe/Berlin", Country: "US"},
		Start:  winter, Pageviews: 1,
	}
}

func TestCheckVisit(t *testing.T) {
	// * The audit's F1 crawler: one page, nothing else, desktop.
	if got := CheckVisit(desktopVisit()); got != NoSignOfLife {
		t.Errorf("F1 crawler: got %q, want no_sign_of_life", got)
	}

	// * The same visit on a phone is a person who left fast: not filtered for that alone.
	v := desktopVisit()
	v.Device.Type, v.Device.OS, v.Device.Timezone, v.Device.Country = "mobile", "iOS", "Europe/Paris", "FR"
	if got := CheckVisit(v); got != None {
		t.Errorf("mobile instant bounce: got %q, want none", got)
	}

	// * One second on the page is a sign of life; the clock then decides a one-page desktop visit.
	v = desktopVisit()
	v.EngagedSeconds = 4
	if got := CheckVisit(v); got != ClockMismatch {
		t.Errorf("4 s desktop visit with a Berlin clock in the US: got %q, want clock_mismatch", got)
	}

	// * A two-page visit is never judged on the clock: travellers and VPN users read more than one page.
	v.Pageviews = 2
	if got := CheckVisit(v); got != None {
		t.Errorf("two-page visit: got %q, want none", got)
	}

	// * On a phone the clock counts only for a short visit without a scroll.
	m := desktopVisit()
	m.Device.Type, m.Device.OS, m.EngagedSeconds = "mobile", "Android", 3
	if got := CheckVisit(m); got != ClockMismatch {
		t.Errorf("3 s mobile visit with a foreign clock: got %q, want clock_mismatch", got)
	}
	m.MaxScroll = 40
	if got := CheckVisit(m); got != None {
		t.Errorf("mobile visit that scrolled: got %q, want none", got)
	}

	// * A desktop reader whose clock agrees.
	ok := desktopVisit()
	ok.Device.Timezone, ok.Device.Country, ok.EngagedSeconds, ok.MaxScroll = "America/New_York", "US", 40, 60
	if got := CheckVisit(ok); got != None {
		t.Errorf("reader: got %q, want none", got)
	}
}

func TestCheckStoredVisit(t *testing.T) {
	v := desktopVisit()
	v.Datacenter = true
	if got := CheckStoredVisit(v, None); got != Datacenter {
		t.Errorf("stored datacenter flag: got %q", got)
	}
	v = desktopVisit()
	v.Device.OS, v.Device.ViewportW, v.Device.ViewportH = "iOS", 1920, 1080
	if got := CheckStoredVisit(v, RepeatedFingerprint); got != ImpossibleDevice {
		t.Errorf("request rules come first: got %q", got)
	}
	v = desktopVisit()
	v.EngagedSeconds, v.Pageviews = 30, 3
	if got := CheckStoredVisit(v, RepeatedFingerprint); got != RepeatedFingerprint {
		t.Errorf("day rule before visit rules: got %q", got)
	}
}

func TestCheckDay(t *testing.T) {
	crawler := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1280, ViewportH: 1200, Language: "en-US", Timezone: "Asia/Shanghai", Country: "CN"}, Start: winter, Pageviews: 1, EngagedSeconds: 4}
	var day []Visit
	for i := 0; i < 19; i++ {
		day = append(day, crawler)
	}
	for _, r := range CheckDay(day) {
		if r != None {
			t.Fatal("19 visits must not be enough")
		}
	}
	day = append(day, crawler)
	for i, r := range CheckDay(day) {
		if r != RepeatedFingerprint {
			t.Fatalf("visit %d of 20 lifeless twins: got %q", i, r)
		}
	}

	// * One visit in twenty that showed life is 5%: still filtered. Two is 10%: a real population.
	alive := crawler
	alive.MaxScroll = 50
	day[0] = alive
	if CheckDay(day)[5] != RepeatedFingerprint {
		t.Error("one alive visit in 20 must still filter the group")
	}
	day[1] = alive
	if CheckDay(day)[5] != None {
		t.Error("two alive visits in 20 must release the group")
	}

	// * A popular real fingerprint: many identical laptops, most of them reading.
	reader := Visit{Device: Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1920, ViewportH: 1080, Language: "en-US", Timezone: "America/New_York", Country: "US"}, Start: winter, Pageviews: 2, EngagedSeconds: 60, MaxScroll: 80}
	var readers []Visit
	for i := 0; i < 50; i++ {
		v := reader
		if i%3 == 0 {
			v = Visit{Device: reader.Device, Start: winter, Pageviews: 1}
		}
		readers = append(readers, v)
	}
	for _, r := range CheckDay(readers) {
		if r != None {
			t.Fatal("a real population must not be filtered as a group")
		}
	}
}

func TestVerdictIDs(t *testing.T) {
	seen := map[string]Rule{}
	for _, r := range Rules {
		id := r.VerdictID()
		if len(id) != 36 || id[14] != '5' {
			t.Errorf("%s: %q is not a version-5 UUID", r, id)
		}
		if prev, dup := seen[id]; dup {
			t.Errorf("%s and %s share an id", r, prev)
		}
		seen[id] = r
		if RuleForVerdictID(id) != r {
			t.Errorf("%s does not round-trip", r)
		}
	}
	// * Pinned: a stored hold's rule is read back through this id, so it must never change.
	if got := NoSignOfLife.VerdictID(); got != pinnedNoSignOfLifeID {
		t.Errorf("no_sign_of_life id changed: %s (pinned %s)", got, pinnedNoSignOfLifeID)
	}
	if None.VerdictID() != "" || RuleForVerdictID("6f1c7f7e-0000-4000-8000-000000000000") != None {
		t.Error("None and foreign ids must map to nothing")
	}
}

func TestNetwork(t *testing.T) {
	src := "# format_rev: 1\n# built_at: 2026-11-20T03:00:00Z\n" +
		"3.0.0.0/15\tdatacenter\n3.2.0.0/24\tdatacenter\n10.0.0.0/8\tmobile_carrier\n" +
		"2a05:d000::/25\tdatacenter\n198.51.100.0/24\tdatacenter\n198.51.101.0/24\tdatacenter\n"
	n, err := parseNetwork(strings.NewReader(src), "test")
	if err != nil {
		t.Fatal(err)
	}
	if !n.builtAt.Equal(time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("built_at: %v", n.builtAt)
	}
	// * 3.0/15 swallows 3.2.0.0/24? No: 3.0.0.0/15 is 3.0.0.0–3.1.255.255, and 3.2.0.0/24 touches it.
	// * The two /24s in 198.51.100–101 touch too. Touching spans merge.
	if len(n.spans) != 3 {
		t.Errorf("want 3 merged spans, got %d", len(n.spans))
	}
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"3.0.0.1", true}, {"3.1.255.255", true}, {"3.2.0.200", true}, {"3.2.1.0", false},
		{"10.1.2.3", false}, {"198.51.101.255", true}, {"198.51.102.0", false},
		{"2a05:d000::1", true}, {"2a05:d07f:ffff::1", true}, {"2a05:d080::1", false},
		{"::ffff:3.0.0.9", true}, {"1.1.1.1", false},
	} {
		if got := n.contains(netip.MustParseAddr(c.ip)); got != c.want {
			t.Errorf("%s: got %v, want %v", c.ip, got, c.want)
		}
	}
	if n.contains(netip.Addr{}) {
		t.Error("an invalid address must never match")
	}
}

func TestLoadListsFallsBackAndReportsTheError(t *testing.T) {
	l, err := LoadLists(filepath.Join(t.TempDir(), "missing.tsv"))
	if err == nil {
		t.Fatal("a missing artefact must be reported")
	}
	if l == nil || l.Network().Source != "fallback" || l.Network().Spans == 0 {
		t.Fatalf("a missing artefact must leave the embedded list in place: %+v", l.Network())
	}

	good := filepath.Join(t.TempDir(), "net.tsv")
	if err := os.WriteFile(good, []byte("# built_at: 2026-11-25T00:00:00Z\n203.0.113.0/24\tdatacenter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.LoadNetwork(good); err != nil {
		t.Fatal(err)
	}
	if !l.Datacenter(netip.MustParseAddr("203.0.113.9")) || l.Network().Source != "artefact" {
		t.Error("the artefact must replace the fallback")
	}

	empty := filepath.Join(t.TempDir(), "empty.tsv")
	if err := os.WriteFile(empty, []byte("# built_at: 2026-11-25T00:00:00Z\n10.0.0.0/8\tmobile_carrier\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.LoadNetwork(empty); err == nil || !l.Datacenter(netip.MustParseAddr("203.0.113.9")) {
		t.Error("an artefact with no datacenter ranges must be refused and the current list kept")
	}
}

func TestCheckRequest(t *testing.T) {
	l, err := LoadLists("")
	if err != nil {
		t.Fatal(err)
	}
	person := Request{
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
		IP:        netip.MustParseAddr("81.82.83.84"),
		Device:    Device{Browser: "Chrome", OS: "macOS", Type: "desktop", ViewportW: 1512, ViewportH: 860, Language: "nl-BE", Timezone: "Europe/Brussels", Country: "BE"},
		At:        winter,
	}
	if got := l.CheckRequest(person); got != None {
		t.Fatalf("a person: got %q", got)
	}
	cases := []struct {
		name string
		edit func(*Request)
		want Rule
	}{
		{"Googlebot", func(r *Request) {
			r.UserAgent = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
		}, KnownBot},
		{"empty user agent", func(r *Request) { r.UserAgent = "" }, KnownBot},
		{"referrer spam subdomain", func(r *Request) { r.ReferrerHost = "www.semalt.com" }, KnownBot},
		{"headless Chrome", func(r *Request) {
			r.UserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/142.0.0.0 Safari/537.36"
		}, KnownBot},
		{"AWS address", func(r *Request) { r.IP = netip.MustParseAddr("3.0.0.10") }, Datacenter},
		{"POSIX locale", func(r *Request) { r.Device.Language = "en-US@posix" }, ImpossibleDevice},
	}
	for _, c := range cases {
		r := person
		c.edit(&r)
		if got := l.CheckRequest(r); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if !Automated("Mozilla/5.0 (Windows NT 10.0) AppleWebKit/537.36 (KHTML, like Gecko) PhantomJS/2.1.1 Safari/538.1") {
		t.Error("PhantomJS must count as automation")
	}
}

// Real browsers and in-app browsers that the crawler list must never match. The list is generated
// from a third-party file, so this corpus is what stands between a broad pattern and a real
// audience: CUBOT phones, BOTIM and CamScanner put "bot" and "scan" in front of real people, some
// Android in-app browsers carry okhttp, and Facebook's in-app browser ends in "MetaIAB Facebook",
// which the source lists as a link preview fetcher (2026-11-26; Discourse served these readers its
// crawler page until it changed its own default, meta.discourse.org/t/399440).
var realBrowsers = []string{
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/23D8133 Safari/604.1 MetaIAB Facebook",
	"Mozilla/5.0 (Linux; Android 16; Pixel 10 Pro XL Build/CP1A.260305.018; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/146.0.7680.174 Mobile Safari/537.36 MetaIAB Facebook",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Safari/605.1.15",
	"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Mobile Safari/537.36",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.6 Mobile/15E148 Safari/604.1",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:145.0) Gecko/20100101 Firefox/145.0",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36 Edg/142.0.0.0",
	"Mozilla/5.0 (Linux; Android 14; SAMSUNG SM-S918B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/28.0 Chrome/130.0.0.0 Mobile Safari/537.36",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/530.0.0.40.104;FBBV/123;FBDV/iPhone15,3;FBMD/iPhone;FBSN/iOS;FBSV/18.6;FBSS/3;FBCR/;FBID/phone;FBLC/en_US;FBOP/80]",
	"Mozilla/5.0 (Linux; Android 14; SM-A546B Build/UP1A.231005.007; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/142.0.7444.0 Mobile Safari/537.36 [FB_IAB/FB4A;FBAV/530.0.0.53.70;IABMV/1;]",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 400.0.0.27.80 (iPhone15,3; iOS 18_6; en_US; en; scale=3.00; 1290x2796; 789)",
	"Mozilla/5.0 (Linux; Android 13; V2111 Build/TP1A.220624.014; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/130.0.6723.103 Mobile Safari/537.36 XWEB/1300059 MMWEBSDK/20241103 MMWEBID/1234 MicroMessenger/8.0.55.2780(0x28003737) WeChat/arm64 Weixin NetType/WIFI Language/zh_CN ABI/arm64",
	"Mozilla/5.0 (Linux; Android 14; 23078PND5G Build/UKQ1.230804.001; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/130.0.6723.107 Mobile Safari/537.36 trill_370504 JsSdk/1.0 NetType/WIFI Channel/googleplay AppName/trill app_version/37.5.4 ByteLocale/en ByteFullLocale/en Region/US AppId/1180 Spark/1.5.9.1-bugfix AppVersion/37.5.4 BytedanceWebview/d8a21c6",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [Pinterest/iOS]",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [LinkedInApp]/9.31.6990",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Twitter for iPhone/10.80",
	"Mozilla/5.0 (Linux; Android 12; CUBOT KINGKONG 7 Build/SP1A.210812.016) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Mobile Safari/537.36",
	"Mozilla/5.0 (Linux; Android 13; NOTE 40 Build/TP1A.220624.014; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/141.0.0.0 Mobile Safari/537.36 BOTIM/5.8.1",
	"Mozilla/5.0 (Linux; Android 14; SM-A156B Build/UP1A.231005.007; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/141.0.0.0 Mobile Safari/537.36 CamScanner/6.80",
	"Mozilla/5.0 (Linux; Android 14; V2302 Build/UP1A.231005.007; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/141.0.0.0 Mobile Safari/537.36 okhttp/4.12.0",
	"Mozilla/5.0 (Linux; Android 12; HarmonyOS; NOH-AN00; HMSCore 6.14.0.302) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.5735.196 HuaweiBrowser/15.0.4.312 Mobile Safari/537.36",
	"Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) GSA/390.0.0 Mobile/15E148 Safari/604.1",
	"Mozilla/5.0 (X11; CrOS x86_64 16181.61.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Teams/24295.605.3225.8804 Chrome/130.0.0.0 Electron/33.2.1 Safari/537.36",
	"Mozilla/5.0 (SMART-TV; LINUX; Tizen 7.0) AppleWebKit/537.36 (KHTML, like Gecko) 108.0.5359.1/7.0 TV Safari/537.36",
}

func TestRealBrowsersAreNotBots(t *testing.T) {
	l, err := LoadLists("")
	if err != nil {
		t.Fatal(err)
	}
	for _, ua := range realBrowsers {
		if l.KnownBot(ua, "") || Automated(ua) {
			t.Errorf("a real browser is filtered: %s", ua)
		}
	}
}

func BenchmarkKnownBot(b *testing.B) {
	l, err := LoadLists("")
	if err != nil {
		b.Fatal(err)
	}
	ua := realBrowsers[0]
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.KnownBot(ua, "www.example.com")
	}
}

// The index must agree with the plain definition (any pattern matches) on every crawler example and
// every real browser: an index bug would silently let crawlers through or filter people.
func TestPatternIndexAgreesWithEveryPattern(t *testing.T) {
	var pats []string
	for _, p := range strings.Split(crawlerPatterns, "\n") {
		if p = strings.TrimSpace(p); p != "" && !strings.HasPrefix(p, "#") {
			pats = append(pats, p)
		}
	}
	ps, err := compilePatterns(pats)
	if err != nil {
		t.Fatal(err)
	}
	var res []*regexp.Regexp
	for _, p := range pats {
		res = append(res, regexp.MustCompile(p))
	}
	naive := func(s string) bool {
		for _, re := range res {
			if re.MatchString(s) {
				return true
			}
		}
		return false
	}
	raw, err := os.ReadFile("testdata/crawler-instances.txt")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ua := range append(strings.Split(string(raw), "\n"), realBrowsers...) {
		if ua == "" || strings.HasPrefix(ua, "#") {
			continue
		}
		n++
		if got, want := ps.match(ua), naive(ua); got != want {
			t.Errorf("index says %v, patterns say %v: %s", got, want, ua)
		}
	}
	if n < 1000 {
		t.Fatalf("only %d examples read", n)
	}
	if ps.always != nil && len(ps.always.String()) > 2000 {
		t.Errorf("too many patterns without a required literal (%d bytes of always-on regexp)", len(ps.always.String()))
	}
}
