package matomo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/safehttp"
)

// fakeToken is the token the fake Matomo accepts. It is a test value, not a credential.
const fakeToken = "0123456789abcdef0123456789abcdef"

// fakeMatomo is a Matomo Reporting API served from the REAL captures in testdata/self-hosted: every
// report answers with the captured bytes, cut to the days the call asked for and with Matomo's own
// "[]" for a requested day the capture has no data on, as the live instance answers. It records every
// request, so tests can assert what reached it (and that the token never did in a URL).
type fakeMatomo struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	requests []fakeRequest

	// versionStatus is the version probe's answer: 200 with a version, or 401 with Matomo's error shape
	// (a default install, measured on 5.14.0).
	versionStatus int
	// bulkLimit, when > 0, refuses a bulk call of more URLs, as API_bulk_request_limit does.
	bulkLimit int
	// failMethod makes one report answer with Matomo's error shape inside a bulk call and, called on its
	// own, with failStatus.
	failMethod string
	failStatus int
	// sites is what getSitesWithAtLeastViewAccess answers; nil = the capture.
	sites []byte
	// override answers one method with a fixed status and body.
	override map[string]fakeAnswer
	// eventDays is Events.getName per day (day → the day's rows as JSON), SYNTHETIC: the gate instance
	// recorded no events (events_test.go). nil answers every day with Matomo's "[]".
	eventDays map[string]string
}

type fakeAnswer struct {
	status int
	body   string
}

type fakeRequest struct {
	httpMethod string
	rawQuery   string
	form       url.Values
}

func newFakeMatomo(t *testing.T) *fakeMatomo {
	t.Helper()
	f := &fakeMatomo{t: t, versionStatus: http.StatusUnauthorized, override: map[string]fakeAnswer{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// baseURL is the fake's address as a customer would type it.
func (f *fakeMatomo) baseURL() string { return f.srv.URL }

// client is the guarded client for the fake: production safehttp, loosened ONLY to reach this one
// loopback address on its random port, trusting its test certificate — with a generous, TEST-ONLY
// floor under EVERY wait it bakes in: the dial, the TLS handshake, the response headers, and the
// overall request.
//
// Production's own budgets (connectTimeout, reportTimeout/reportHeaderTimeout, and safehttp's fixed
// dial/TLS-handshake waits) are UNCHANGED — TestDataImportMatomoClientBudgets reads them back
// verbatim off the production constructor, with no network call involved, so this floor can never
// hide a real regression there. What THIS protects against is different: the fake answers in-process
// with no real I/O wait and no real certificate to negotiate, so the only way a functional test trips
// one of safehttp's network-calibrated waits is CI's own scheduler not running the fake's handler (or
// this process's own dial/TLS handshake) in time — measured live: TestDataImportMatomoConnect failed
// "timeout awaiting response headers" (the 5s ResponseHeaderTimeout connectTimeout's headerTimeout=0
// defaults to) at 5.83s on a loaded Woodpecker box (pipelines 2132/2135, PULSE-146). Reproducing that
// contention locally under a CPU-starved container (`docker run --cpus=0.01` against this package's
// compiled test binary, `-test.run=TestDataImportMatomoConnect -test.count=50`) surfaced THREE
// distinct safehttp-calibrated waits tripping under the same starvation, not two: the response-header
// wait; safehttp's fixed 5s TLS-handshake wait ("net/http: TLS handshake timeout"); and its fixed 3s
// DIAL wait ("dial tcp 127.0.0.1:…: i/o timeout", `net.Dialer.Timeout`, applied unconditionally
// inside NewClientWithHeaderTimeout regardless of the caller's context deadline — Dialer.deadline()
// takes the MIN of it and the context's, so a generous context cannot loosen it). Raising only the
// first two (an earlier version of this fix did exactly that) still reproduced 3/3 dial timeouts
// under the same `--cpus=0.01` run: the dial happens before either of those waits even begins, so it
// is not a smaller instance of the same problem, it is a THIRD one. Unlike ResponseHeaderTimeout and
// TLSHandshakeTimeout, the dial timeout is not a field NewClientWithHeaderTimeout exposes on the
// built *http.Transport — it is bound inside a *net.Dialer's method value the moment the transport is
// constructed, unreachable from outside. So this builds its own dialer, carrying the identical
// loopback-only SSRF guard loopbackClient asks safehttp for (never anything wider), with a generous
// Timeout in place of safehttp's fixed 3s — never touching safehttp's production constants, which
// TestDataImportMatomoClientBudgets pins.
//
// The SSRF suite's precise-timing cases build their client directly off the unwrapped loopbackClient
// below — never through here — because THEY exist to prove those exact production constants fire
// against a deliberately stalled server.
func (f *fakeMatomo) client() httpClientFunc {
	return generousTestTimeout(f.srv)
}

// testTimeoutFloor is far beyond anything CI scheduler contention should cost an in-process fake
// that does no real I/O wait and no real cryptographic handshake, and far below a genuinely hung
// test failing to terminate.
const testTimeoutFloor = 45 * time.Second

// loopbackGuardOpts is the one SSRF loosening this whole file grants: reach exactly 127.0.0.1, any
// port. loopbackClient (via safehttp) and generousTestTimeout's own dialer (which cannot go through
// safehttp — see above) both build their guard from this SAME list, so the two can never drift apart
// into different addresses being reachable.
var loopbackGuardOpts = []ssrf.Option{ssrf.WithAllowedV4Prefixes(netip.MustParsePrefix("127.0.0.1/32")), ssrf.WithAnyPort()}

// generousTestTimeout builds a client scoped to srv's one loopback address whose every wait — dial,
// TLS handshake, response headers, and the overall request — is raised to at least testTimeoutFloor.
// The overall timeout and the header wait are parameters NewClientWithHeaderTimeout already accepts;
// the dial and TLS-handshake waits are safehttp CONSTANTS the built client does not expose as
// mutable fields (TLSHandshakeTimeout excepted — it IS a *http.Transport field, just not a
// constructor parameter), so both are re-applied after the fact, the dial one by replacing
// DialContext with a fresh *net.Dialer carrying the same guard.
func generousTestTimeout(srv *httptest.Server) httpClientFunc {
	return func(timeout, headerTimeout time.Duration) *http.Client {
		if timeout < testTimeoutFloor {
			timeout = testTimeoutFloor
		}
		if headerTimeout <= 0 || headerTimeout < testTimeoutFloor {
			headerTimeout = testTimeoutFloor
		}
		if headerTimeout > timeout {
			headerTimeout = timeout
		}
		c := loopbackClient(srv)(timeout, headerTimeout)
		t := c.Transport.(*http.Transport)
		t.TLSHandshakeTimeout = testTimeoutFloor
		guard := ssrf.New(loopbackGuardOpts...)
		t.DialContext = (&net.Dialer{Timeout: testTimeoutFloor, Control: guard.Safe}).DialContext
		return c
	}
}

func loopbackClient(srv *httptest.Server) httpClientFunc {
	return func(timeout, headerTimeout time.Duration) *http.Client {
		c := safehttp.NewClientWithHeaderTimeout(timeout, headerTimeout, loopbackGuardOpts...)
		if srv != nil && srv.TLS != nil {
			c.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		}
		return c
	}
}

func (f *fakeMatomo) adapter(sites SiteReader) *Adapter {
	a := New(sites)
	a.client = f.client()
	return a
}

func (f *fakeMatomo) recorded() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

func (f *fakeMatomo) serve(w http.ResponseWriter, r *http.Request) {
	rawBody, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(rawBody))
	_ = r.ParseForm()
	post := url.Values{}
	if r.Method == http.MethodPost {
		post = r.PostForm
	}
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{httpMethod: r.Method, rawQuery: r.URL.RawQuery, form: post})
	f.mu.Unlock()

	if !strings.HasSuffix(r.URL.Path, "/index.php") {
		http.NotFound(w, r)
		return
	}
	method := r.Form.Get("method")
	if method == "API.getMatomoVersion" && r.Method == http.MethodGet {
		if f.versionStatus == http.StatusOK {
			writeJSON(w, 200, `{"value":"5.14.0"}`)
		} else {
			writeJSON(w, f.versionStatus, `{"result":"error","message":"You can't access this resource as it requires view access for at least one website."}`)
		}
		return
	}
	if r.Method != http.MethodPost || post.Get("token_auth") != fakeToken || r.URL.Query().Get("token_auth") != "" {
		writeJSON(w, 401, `{"result":"error","message":"Unable to authenticate with the provided token. It is either invalid or expired."}`)
		return
	}
	if a, ok := f.override[method]; ok {
		writeJSON(w, a.status, a.body)
		return
	}
	if method == "API.getBulkRequest" {
		f.serveBulk(w, string(rawBody))
		return
	}
	status, body := f.answer(post)
	writeJSON(w, status, body)
}

// serveBulk answers a bulk call as PHP does: in the order the urls[…] pairs arrive in the body,
// WHATEVER their indexes say — $_POST['urls'] is built in arrival order (measured on 5.14.0).
func (f *fakeMatomo) serveBulk(w http.ResponseWriter, body string) {
	var calls []url.Values
	for _, pair := range strings.Split(body, "&") {
		k, v, _ := strings.Cut(pair, "=")
		key, err1 := url.QueryUnescape(k)
		val, err2 := url.QueryUnescape(v)
		if err1 != nil || err2 != nil || !strings.HasPrefix(key, "urls[") {
			continue
		}
		q, err := url.ParseQuery(val)
		if err != nil || q.Get("token_auth") != "" {
			writeJSON(w, 400, `{"result":"error","message":"a nested call must carry no token"}`)
			return
		}
		calls = append(calls, q)
	}
	if f.bulkLimit > 0 && len(calls) > f.bulkLimit {
		writeJSON(w, 400, fmt.Sprintf(`{"result":"error","message":"The maximum number of URLs that can be requested in a bulk request is %d."}`, f.bulkLimit))
		return
	}
	parts := make([]string, len(calls))
	for i, c := range calls {
		if c.Get("method") == f.failMethod {
			parts[i] = `{"result":"error","message":"The plugin is not activated."}`
			continue
		}
		_, parts[i] = f.answer(c)
	}
	writeJSON(w, 200, "["+strings.Join(parts, ",")+"]")
}

// answer is one report call's status and body.
func (f *fakeMatomo) answer(v url.Values) (int, string) {
	method := v.Get("method")
	if method == f.failMethod && f.failStatus != 0 {
		return f.failStatus, `{"result":"error","message":"refused"}`
	}
	switch method {
	case "API.getMatomoVersion":
		return 200, `{"value":"5.14.0"}`
	case "SitesManager.getSitesWithAtLeastViewAccess":
		if f.sites != nil {
			return 200, string(f.sites)
		}
		return 200, string(capture(f.t, "SitesManager_getSitesWithAtLeastViewAccess.json"))
	case "SitesManager.getSiteFromId":
		if v.Get("idSite") != "1" {
			return 401, `{"result":"error","message":"You can't access this resource as it requires 'view' access for the website id = 9."}`
		}
		return 200, string(capture(f.t, "SitesManager_getSiteFromId.json"))
	case "VisitsSummary.get":
		switch v.Get("period") {
		case "range":
			return 200, f.rangeTotal(v.Get("date"))
		case "month":
			return 200, f.byMonth(v.Get("date"))
		}
	}
	if method == "Events.getName" {
		return 200, f.events(v)
	}
	file := strings.ReplaceAll(method, ".", "_") + ".json"
	if _, err := os.Stat(filepath.Join("testdata", "self-hosted", file)); err != nil {
		return 200, `{"result":"error","message":"no capture for ` + method + `"}`
	}
	return 200, cutToDays(f.t, capture(f.t, file), v.Get("date"))
}

// cutToDays is a per-day capture reduced to the days `window` ("from,through") asks for, with "[]" for
// a day the capture does not hold — the live instance's answer for a day with no data.
func cutToDays(t *testing.T, body []byte, window string) string {
	t.Helper()
	from, through, _ := strings.Cut(window, ",")
	var days map[string]json.RawMessage
	if err := json.Unmarshal(body, &days); err != nil {
		t.Fatalf("capture is not per-day: %v", err)
	}
	start, err1 := time.Parse(time.DateOnly, from)
	end, err2 := time.Parse(time.DateOnly, through)
	if err1 != nil || err2 != nil {
		t.Fatalf("fake matomo: bad date window %q", window)
	}
	out := map[string]json.RawMessage{}
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		key := d.Format(time.DateOnly)
		if v, ok := days[key]; ok {
			out[key] = v
		} else {
			out[key] = json.RawMessage("[]")
		}
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (f *fakeMatomo) visitsByDay() map[string]int64 {
	var days map[string]json.RawMessage
	_ = json.Unmarshal(capture(f.t, "VisitsSummary_get.json"), &days)
	out := map[string]int64{}
	for d, raw := range days {
		var v struct {
			NbVisits int64 `json:"nb_visits"`
		}
		if json.Unmarshal(raw, &v) == nil {
			out[d] = v.NbVisits
		}
	}
	return out
}

func (f *fakeMatomo) rangeTotal(window string) string {
	from, through, _ := strings.Cut(window, ",")
	var total int64
	for d, n := range f.visitsByDay() {
		if d >= from && d <= through {
			total += n
		}
	}
	return fmt.Sprintf(`{"nb_visits":%d,"nb_actions":0,"bounce_count":0,"sum_visit_length":0}`, total)
}

func (f *fakeMatomo) byMonth(window string) string {
	from, through, _ := strings.Cut(window, ",")
	months := map[string]int64{}
	start, _ := time.Parse(time.DateOnly, from)
	end, _ := time.Parse(time.DateOnly, through)
	for m := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(end); m = m.AddDate(0, 1, 0) {
		months[m.Format("2006-01")] = 0
	}
	for d, n := range f.visitsByDay() {
		if d >= from && d <= through {
			months[d[:7]] += n
		}
	}
	keys := make([]string, 0, len(months))
	for k := range months {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if months[k] == 0 {
			parts = append(parts, fmt.Sprintf(`"%s":[]`, k))
		} else {
			parts = append(parts, fmt.Sprintf(`"%s":{"nb_uniq_visitors":%d,"nb_visits":%d}`, k, months[k], months[k]))
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// capture reads one real Reporting-API capture (testdata/self-hosted, M10's gate fixture).
func capture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "self-hosted", name))
	if err != nil {
		t.Fatalf("read capture %s: %v", name, err)
	}
	return b
}

// fakeSites is the Pulse side a step is checked against: one site, every dimension collected.
type fakeSites struct {
	site     *database.Site
	nativeAt *time.Time
}

func (s *fakeSites) GetSiteByID(context.Context, string) (*database.Site, error) { return s.site, nil }
func (s *fakeSites) FirstCountedPageviewAt(context.Context, string) (*time.Time, error) {
	return s.nativeAt, nil
}

func everythingSite() *database.Site {
	return &database.Site{ID: "00000000-0000-0000-0000-000000000001", Domain: "m10-demo-shop.example.test", Timezone: "Europe/Brussels",
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true, CollectGeoData: "full",
		CollectScreenResolution: true, CollectAudienceData: true}
}

// events answers Events.getName: per day for period=day, as the live instance does ("[]" on a day
// with no events), or for period=range one flat table over the window, each name's nb_events added
// and no nb_uniq_visitors (Matomo keeps no unique count for an arbitrary range).
func (f *fakeMatomo) events(v url.Values) string {
	from, through, _ := strings.Cut(v.Get("date"), ",")
	if v.Get("period") == "range" {
		type row struct {
			Label    string  `json:"label"`
			NbEvents int64   `json:"nb_events"`
			Segment  *string `json:"segment,omitempty"`
		}
		var order []string
		sum := map[string]*row{}
		days := make([]string, 0, len(f.eventDays))
		for d := range f.eventDays {
			days = append(days, d)
		}
		sort.Strings(days)
		for _, d := range days {
			if d < from || d > through {
				continue
			}
			var rows []struct {
				Label    string          `json:"label"`
				NbEvents json.RawMessage `json:"nb_events"`
				Segment  *string         `json:"segment"`
			}
			if err := json.Unmarshal([]byte(f.eventDays[d]), &rows); err != nil {
				f.t.Fatalf("fake matomo: synthetic events for %s: %v", d, err)
			}
			for _, r := range rows {
				var n int64
				_ = json.Unmarshal([]byte(strings.Trim(string(r.NbEvents), `"`)), &n)
				if sum[r.Label] == nil {
					sum[r.Label] = &row{Label: r.Label, Segment: r.Segment}
					order = append(order, r.Label)
				}
				sum[r.Label].NbEvents += n
			}
		}
		out := make([]*row, 0, len(order))
		for _, l := range order {
			out = append(out, sum[l])
		}
		b, _ := json.Marshal(out)
		return string(b)
	}
	per := map[string]json.RawMessage{}
	for d, rows := range f.eventDays {
		per[d] = json.RawMessage(rows)
	}
	b, _ := json.Marshal(per)
	return cutToDays(f.t, b, v.Get("date"))
}
