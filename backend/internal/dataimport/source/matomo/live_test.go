package matomo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport"
)

// The adapter against a REAL Matomo (M10's gates 1, 3 and 8 on the fixture instance), opt-in:
//
//	MATOMO_LIVE_URL=http://localhost:18003 MATOMO_LIVE_TOKEN_FILE=/path/to/token go test -run Live ./internal/dataimport/source/matomo/
//
// The token is read from a file and never printed. A local Matomo speaks plain HTTP, so an https
// reverse proxy stands in front of it: the adapter still refuses anything but https, and its guarded
// client is loosened to exactly the proxy's loopback address. With MATOMO_LIVE_EXPECT_BULK_LIMIT=1
// (the caller has lowered the instance's API_bulk_request_limit below 18), the month is read again and
// must fall back to one call per report with the same rows. With MATOMO_LIVE_INAPP_SITE=<idSite> and
// MATOMO_LIVE_INAPP_DAY=<YYYY-MM-DD> (the gate-5 site and day that carry one visit per in-app browser),
// that day is read too and every one of native's ten in-app browsers must arrive under its own name.
func TestDataImportMatomoLiveFixture(t *testing.T) {
	target, tokenFile := os.Getenv("MATOMO_LIVE_URL"), os.Getenv("MATOMO_LIVE_TOKEN_FILE")
	if target == "" || tokenFile == "" {
		t.Skip("MATOMO_LIVE_URL and MATOMO_LIVE_TOKEN_FILE are not set")
	}
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("read the token file: %v", err)
	}
	token := strings.TrimSpace(string(raw))
	up, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	type seen struct {
		method string
		bytes  int64
	}
	var calls []seen
	proxy := httputil.NewSingleHostReverseProxy(up)
	proxy.ModifyResponse = func(r *http.Response) error {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		method := r.Request.Header.Get("X-Live-Method")
		mu.Lock()
		calls = append(calls, seen{method, int64(len(body))})
		mu.Unlock()
		return nil
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "token_auth") {
			t.Errorf("the token was sent in a URL")
		}
		method := r.URL.Query().Get("method")
		if r.Method == http.MethodPost {
			// * Passed through byte for byte: the body's pair order is the bulk answer's order.
			raw, _ := io.ReadAll(r.Body)
			if form, err := url.ParseQuery(string(raw)); err == nil {
				method = form.Get("method")
			}
			r.Body = io.NopCloser(strings.NewReader(string(raw)))
			r.ContentLength = int64(len(raw))
		}
		r.Header.Set("X-Live-Method", method)
		r.Host = up.Host
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()

	a := New(&fakeSites{site: everythingSite()})
	a.client = loopbackClient(srv)
	a.now = func() time.Time { return time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC) }
	ctx := context.Background()

	// * Gate 1: the positive path on a real instance, and a garbage token.
	conn, err := a.Connect(ctx, srv.URL, []byte(token))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	var o options
	_ = json.Unmarshal(conn.Options, &o)
	t.Logf("connected: version %q, %d sites", o.MatomoVersion, len(conn.Properties))
	if o.MatomoVersion == "" || len(conn.Properties) == 0 {
		t.Fatalf("options %s, properties %+v", conn.Options, conn.Properties)
	}
	if _, err := a.Connect(ctx, srv.URL, []byte(strings.Repeat("0", 32))); terminalCode(err) != CodeBadToken || dataimport.DetailOf(err) == "" {
		t.Fatalf("a garbage token: %v", err)
	}

	job := dataimport.Job{ImportID: "live", SiteID: "site", PropertyID: "1", Options: conn.Options, Credential: []byte(token)}
	plan, err := a.Plan(ctx, dataimport.PlanRequest{Job: job})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	t.Logf("plan: %s..%s in %s, %d steps", plan.RangeStart, plan.RangeEnd, plan.SourceTimezone, len(plan.Steps))
	job.SourceTimezone = plan.SourceTimezone

	if site, day := os.Getenv("MATOMO_LIVE_INAPP_SITE"), os.Getenv("MATOMO_LIVE_INAPP_DAY"); site != "" && day != "" {
		inapp := job
		inapp.PropertyID = site
		got, err := a.FetchStep(ctx, inapp, dataimport.Step{Report: Report, Start: day, End: day}, 0)
		if err != nil {
			t.Fatalf("the in-app day: %v", err)
		}
		browsers := map[string]int{}
		for _, r := range got.Rows.Dimensions {
			if r.Dimension == "browser" {
				browsers[r.Value] += r.Visitors
			}
		}
		for _, name := range []string{"Facebook Browser", "Instagram Browser", "Threads Browser", "TikTok Browser",
			"Snapchat Browser", "Twitter Browser", "LinkedIn Browser", "Pinterest Browser", "WeChat Browser", "Line Browser"} {
			if browsers[name] == 0 {
				t.Errorf("the in-app day has no %s row: %v", name, browsers)
			}
		}
		if got.Flags[FlagOtherRow] {
			t.Errorf("an uncapped day raised the (other) flag: %v", browsers)
		}
		t.Logf("the in-app day: %d browser rows, flags %v", len(browsers), got.Flags)
	}

	// * Gate 3: the real eighteen-report bulk call over a whole calendar month — one call, or, with the
	// * instance's API_bulk_request_limit lowered (gate 8's unit half, live), the refused bulk call and
	// * one call per report.
	expectLimit := os.Getenv("MATOMO_LIVE_EXPECT_BULK_LIMIT") == "1"
	mu.Lock()
	calls = nil
	mu.Unlock()
	month := dataimport.Step{Report: Report, Start: "2026-09-01", End: "2026-09-30"}
	res, err := a.FetchStep(ctx, job, month, 0)
	if err != nil {
		t.Fatalf("the month step: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := 1
	if expectLimit {
		want = 1 + len(reports)
	}
	if len(calls) != want || calls[0].method != "API.getBulkRequest" {
		t.Fatalf("the month took %d calls, want %d: %+v", len(calls), want, calls)
	}
	var total int64
	for _, c := range calls {
		total += c.bytes
	}
	t.Logf("the month: %d calls, %d bytes (first %d; cap %d each); %d daily, %d dimension, %d acquisition rows; flags %v",
		len(calls), total, calls[0].bytes, reportBodyCap, len(res.Rows.Daily), len(res.Rows.Dimensions), len(res.Rows.Acquisition), res.Flags)
	if len(res.Rows.Daily) == 0 || len(res.Rows.Dimensions) == 0 || len(res.Rows.Acquisition) == 0 {
		t.Fatal("the month imported nothing")
	}
}
