package sitescan

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

var scanTime = time.Date(2026, 11, 18, 13, 10, 0, 0, time.UTC)

func load(t *testing.T, name string) *Evidence {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	ev, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// Real evidence, recorded from the runner's scan job on 18-11-2026 (Chrome 158).
func TestClassifyPulseSite(t *testing.T) {
	res := Classify("pulse.ciphera.net", load(t, "pulse.ciphera.net"), scanTime)
	if len(res.Cookies) != 0 {
		t.Errorf("cookies = %v, want none", res.Cookies)
	}
	if len(res.Detections) != 1 || res.Detections[0].ID != "pulse" {
		t.Fatalf("detections = %+v, want Pulse alone", res.Detections)
	}
	if got := res.Detections[0].Evidence[0]; got.Kind != "request" || got.Value != "js.ciphera.net/script.js" {
		t.Errorf("evidence = %+v", got)
	}
	// Our own CDN is another site, listed by its registrable name, never as a company. b-cdn.net is not on
	// the public suffix list (golang.org/x/net, measured 18-11-2026), so every Bunny pull zone is b-cdn.net.
	if strings.Join(res.OtherSites, " ") != "b-cdn.net" {
		t.Errorf("other sites = %v", res.OtherSites)
	}
}

func TestClassifyOwnCookiesAndRedirect(t *testing.T) {
	ev := load(t, "www.theguardian.com")
	res := Classify("www.theguardian.com", ev, scanTime)
	if len(res.Cookies) != 7 {
		t.Fatalf("cookies = %d, want 7", len(res.Cookies))
	}
	for _, c := range res.Cookies {
		if c.ThirdParty {
			t.Errorf("%s on %s read as a third party", c.Name, c.Domain)
		}
	}
	if res.FinalHost != "" {
		t.Errorf("final host = %q, want empty (same host, path /europe)", res.FinalHost)
	}
}

func TestClassifyNothing(t *testing.T) {
	res := Classify("example.com", load(t, "example.com"), scanTime)
	if len(res.Cookies)+len(res.Detections)+len(res.OtherSites) != 0 || res.HTTPStatus != 200 {
		t.Fatalf("example.com = %+v", res)
	}
	b, _ := json.Marshal(res)
	for _, key := range []string{`"cookies":[]`, `"detections":[]`, `"other_sites":[]`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("%s missing: an empty list is sent as [] so the page can tell none from unknown", key)
		}
	}
}

func TestClassifyThirdPartyCookieLifetimeAndRedirect(t *testing.T) {
	exp := scanTime.Add(390 * 24 * time.Hour).Unix()
	raw := `{"page":{"status":200,"finalUrl":"https://www.example.org/"},
	  "requests":[{"host":"js.ciphera.net","path":"/script.js","type":"Script","scheme":"https"},
	              {"host":"cdn.tracker-unknown.net","path":"/t.js","type":"Script","scheme":"https"},
	              {"host":"static.example.org","path":"/a.css","type":"Stylesheet","scheme":"https"}],
	  "cookies":[{"name":"own","domain":".example.org","path":"/","expires":` + itoa(exp) + `},
	             {"name":"tp","domain":".tracker-unknown.net","path":"/","expires":-1}],
	  "globals":{"pulse":false}}`
	ev, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	res := Classify("example.com", ev, scanTime)
	if res.FinalHost != "www.example.org" {
		t.Fatalf("final host = %q", res.FinalHost)
	}
	byName := map[string]CookieOut{}
	for _, c := range res.Cookies {
		byName[c.Name] = c
	}
	// Judged against the site the visit ended on.
	if byName["own"].ThirdParty || !byName["tp"].ThirdParty {
		t.Errorf("parties = %+v", byName)
	}
	if byName["own"].LifetimeSeconds != 390*24*3600 || byName["tp"].LifetimeSeconds != -1 {
		t.Errorf("lifetimes = %d, %d", byName["own"].LifetimeSeconds, byName["tp"].LifetimeSeconds)
	}
	if res.Cookies[0].Name != "own" {
		t.Errorf("own cookies come first: %+v", res.Cookies)
	}
	if strings.Join(res.OtherSites, " ") != "tracker-unknown.net" {
		t.Errorf("other sites = %v (the site's own static host and known hosts are not listed)", res.OtherSites)
	}
}

// A request to a site a matched request belongs to goes with that tool: Usercentrics is matched on
// app.usercentrics.eu, and its other hosts on usercentrics.eu are not listed as unknown sites.
func TestOtherSitesLeaveOutTheSitesOfNamedTools(t *testing.T) {
	raw := `{"page":{"status":200,"finalUrl":"https://www.example.com/"},
	  "requests":[{"host":"app.usercentrics.eu","path":"/browser-ui/latest/loader.js","type":"Script","scheme":"https"},
	              {"host":"app.eu.usercentrics.eu","path":"/session/1","type":"XHR","scheme":"https"},
	              {"host":"img01.cdn-unknown.net","path":"/a.png","type":"Image","scheme":"https"},
	              {"host":"img02.cdn-unknown.net","path":"/b.png","type":"Image","scheme":"https"},
	              {"host":"static.example.com","path":"/a.css","type":"Stylesheet","scheme":"https"}],
	  "cookies":[],"globals":{}}`
	ev, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	res := Classify("example.com", ev, scanTime)
	if len(res.Detections) != 1 || res.Detections[0].ID != "usercentrics" {
		t.Fatalf("detections = %+v, want Usercentrics", res.Detections)
	}
	if strings.Join(res.OtherSites, " ") != "cdn-unknown.net" {
		t.Errorf("other sites = %v, want the one unnamed site, once", res.OtherSites)
	}
}

func TestDecodeCleansHostileStrings(t *testing.T) {
	raw := `{"page":{"status":200,"error":"net::ERR_X\u0000","finalUrl":"https://example.com/"},
	  "requests":[{"host":"EVIL‮.example.com","path":"/<script>","type":"Script","scheme":"https"}],
	  "cookies":[{"name":"<img src=x onerror=alert(1)>​","domain":".example.com","path":"/","expires":-1},
	             {"name":"` + strings.Repeat("a", 5000) + `","domain":"example.com","path":"/","expires":-1}],
	  "globals":{"gtag":true}}`
	ev, err := Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Requests[0].Host != "evil.example.com" {
		t.Errorf("host = %q: the override character must go", ev.Requests[0].Host)
	}
	if ev.Cookies[0].Name != "<img src=x onerror=alert(1)>" {
		t.Errorf("name = %q: kept as text (the page renders text), zero-width removed", ev.Cookies[0].Name)
	}
	if n := len([]rune(ev.Cookies[1].Name)); n != 200 {
		t.Errorf("long name kept %d characters, want 200", n)
	}
	if strings.ContainsRune(*ev.Page.Error, 0) {
		t.Error("control character kept")
	}
}

func TestDecodeCapsWhatTheRunnerSent(t *testing.T) {
	var reqs, cookies []string
	for i := 0; i < maxRequests+7; i++ {
		reqs = append(reqs, `{"host":"h.example.com","path":"/`+itoa(int64(i))+`"}`)
	}
	for i := 0; i < maxCookies+4; i++ {
		cookies = append(cookies, `{"name":"c`+itoa(int64(i))+`","domain":"example.com","expires":-1}`)
	}
	ev, err := Decode([]byte(`{"page":{"status":200},"requests":[` + strings.Join(reqs, ",") + `],"cookies":[` + strings.Join(cookies, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Requests) != maxRequests || ev.RequestsDropped != 7 || len(ev.Cookies) != maxCookies || ev.CookiesDropped != 4 {
		t.Fatalf("caps: %d/%d requests, %d/%d cookies", len(ev.Requests), ev.RequestsDropped, len(ev.Cookies), ev.CookiesDropped)
	}
}

func TestLoadErrorCode(t *testing.T) {
	for msg, want := range map[string]string{
		"net::ERR_NAME_NOT_RESOLVED":    "dns",
		"net::ERR_CONNECTION_REFUSED":   "refused",
		"net::ERR_CERT_DATE_INVALID":    "certificate",
		"net::ERR_SSL_PROTOCOL_ERROR":   "certificate",
		"scan exceeded 30000ms":         "timeout",
		"net::ERR_CONNECTION_TIMED_OUT": "timeout",
		"net::ERR_ABORTED":              "other",
		// The scan runner's memory line (runner/memory-watch.mjs MEMORY_ERROR, review §10 S1).
		"scan: the page used more memory than a scan allows": "other",
	} {
		if got := LoadErrorCode(msg); got != want {
			t.Errorf("LoadErrorCode(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestSignaturesAreSourced(t *testing.T) {
	ids := map[string]bool{}
	for _, s := range signatures {
		if s.ID == "" || s.Name == "" || s.Company == "" || ids[s.ID] {
			t.Errorf("signature %q: id, name and company are required and the id unique", s.ID)
		}
		ids[s.ID] = true
		if _, ok := categoryOrder[s.Category]; !ok {
			t.Errorf("%s: unknown category %q", s.ID, s.Category)
		}
		if len(s.Sources) == 0 || s.Checked == "" || s.ProvenOn == "" {
			t.Errorf("%s: an entry ships only with its sources, the date they were read and a scan that proved it (design §3.4)", s.ID)
		}
		for _, src := range s.Sources {
			if !strings.HasPrefix(src, "https://") {
				t.Errorf("%s: source %q", s.ID, src)
			}
		}
		if len(s.Hosts)+len(s.Paths)+len(s.Files)+len(s.AnyPaths)+len(s.Cookies)+len(s.Globals) == 0 {
			t.Errorf("%s: no marker", s.ID)
		}
		for _, p := range s.Paths {
			if i := strings.IndexByte(p, '/'); i <= 0 {
				t.Errorf("%s: path %q must be host/path", s.ID, p)
			}
		}
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestSharedMarkersGiveWayToTheToolThatOwnsThem(t *testing.T) {
	// Piwik PRO sets _pk_id and _paq like Matomo; found beside Piwik PRO's own markers, Matomo is dropped.
	ev, _ := Decode([]byte(`{"page":{"status":200},"requests":[{"host":"cdn.piwik.pro","path":"/ppms.js","type":"Script"}],
	  "cookies":[{"name":"_pk_id.1.abcd","domain":".example.com","expires":-1}],"globals":{"_paq":true}}`))
	res := Classify("example.com", ev, scanTime)
	for _, d := range res.Detections {
		if d.ID == "matomo" {
			t.Fatalf("matomo reported on shared markers beside piwik-pro: %+v", res.Detections)
		}
	}
	// Alone, the shared markers still name Matomo.
	ev2, _ := Decode([]byte(`{"page":{"status":200},"requests":[],"cookies":[{"name":"_pk_id.1.abcd","domain":".example.com","expires":-1}],"globals":{"_paq":true}}`))
	found := false
	for _, d := range Classify("example.com", ev2, scanTime).Detections {
		found = found || d.ID == "matomo"
	}
	if !found {
		t.Fatal("matomo not reported on its own shared markers")
	}
}

func TestNoGenericMarkersShip(t *testing.T) {
	// Each of these was in the research and is refused: a common name, a host or cookie another product shares.
	banned := map[string]bool{"analytics": true, "va": true, "si": true, "ym": true, "hj": true, "heap": true, "dataLayer": true,
		"facebook.com": true, "googletagmanager.com": true, "s.pinimg.com": true, "adoberesources.net": true, "MUID": true,
		"SM": true, "MR": true, "AMP_*": true, "amp_*": true, "euconsent-v2-didomi": true}
	for _, s := range signatures {
		for _, m := range append(append(append([]string{}, s.Hosts...), s.Cookies...), s.Globals...) {
			if banned[m] {
				t.Errorf("%s ships the generic marker %q", s.ID, m)
			}
		}
		if s.ID == "didomi" {
			for _, m := range append(append([]string{}, s.Cookies...), s.Globals...) {
				if m == "euconsent-v2" || m == "__tcfapi" {
					t.Errorf("didomi ships the TCF's shared marker %q", m)
				}
			}
		}
	}
}
