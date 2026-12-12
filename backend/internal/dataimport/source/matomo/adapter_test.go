package matomo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport"
)

func terminalCode(err error) string {
	var te *dataimport.TerminalError
	if errors.As(err, &te) {
		return te.Code
	}
	return ""
}

func jobFor(f *fakeMatomo) dataimport.Job {
	opts, _ := json.Marshal(options{BaseURL: f.baseURL()})
	return dataimport.Job{ImportID: "imp", SiteID: "site", PropertyID: "1", SourceTimezone: "Europe/Brussels",
		Options: opts, Credential: []byte(fakeToken)}
}

// The address a customer types, as Pulse stores and calls it.
func TestDataImportMatomoNormaliseBaseURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://Matomo.Example.com":                     "https://matomo.example.com",
		"https://matomo.example.com/":                    "https://matomo.example.com",
		" https://example.com/analytics/index.php ":      "https://example.com/analytics",
		"https://example.com/analytics/?module=CoreHome": "https://example.com/analytics",
		"HTTPS://example.com:8443/m":                     "https://example.com:8443/m",
	} {
		if got, err := NormaliseBaseURL(in); err != nil || got != want {
			t.Errorf("NormaliseBaseURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// * M10-b step 1: https only — the token travels to this address — and no credentials in it.
	for _, in := range []string{"", "matomo.example.com", "http://matomo.example.com", "ftp://example.com",
		"file:///etc/passwd", "gopher://example.com", "https://user:pw@example.com", "https://", "//example.com", "https:example.com"} {
		if _, err := NormaliseBaseURL(in); terminalCode(err) != CodeBadURL {
			t.Errorf("NormaliseBaseURL(%q) = %v, want bad_url", in, err)
		}
	}
}

// GATE 1, the positive path: a Matomo that hides its version from anonymous callers (the default,
// measured on 5.14.0) is still Matomo; the token lists its sites; the version is read with the token;
// and the token travelled in the POST body only.
func TestDataImportMatomoConnect(t *testing.T) {
	f := newFakeMatomo(t)
	a := f.adapter(nil)
	conn, err := a.Connect(context.Background(), f.baseURL()+"/", []byte(" "+fakeToken+" "))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	var o options
	if err := json.Unmarshal(conn.Options, &o); err != nil || o.BaseURL != f.baseURL() || o.MatomoVersion != "5.14.0" {
		t.Fatalf("options %s (%v)", conn.Options, err)
	}
	if len(conn.Properties) != 1 {
		t.Fatalf("properties %+v", conn.Properties)
	}
	p := conn.Properties[0]
	if p.ID != "1" || p.Name != "M10 Demo Shop" || p.URL != "https://m10-demo-shop.example.test" || p.Timezone != "Europe/Brussels" {
		t.Fatalf("property %+v", p)
	}
	assertTokenOnlyInBodies(t, f)
	if strings.Contains(string(conn.Options), fakeToken) {
		t.Fatal("the token is in the source options")
	}
}

// Every request that reached the fake: the token is never in a URL, and every call that carries it is
// a POST.
func assertTokenOnlyInBodies(t *testing.T, f *fakeMatomo) {
	t.Helper()
	sawToken := false
	for _, r := range f.recorded() {
		if strings.Contains(r.rawQuery, fakeToken) || strings.Contains(r.rawQuery, "token_auth") {
			t.Fatalf("the token was sent in a URL: %s", r.rawQuery)
		}
		if r.form.Get("token_auth") != "" {
			sawToken = true
			if r.httpMethod != http.MethodPost {
				t.Fatalf("the token was sent with %s", r.httpMethod)
			}
		}
	}
	if !sawToken {
		t.Fatal("no request carried the token at all")
	}
}

// GATE 1, the error paths: each named for what the customer must fix.
func TestDataImportMatomoConnectErrors(t *testing.T) {
	ctx := context.Background()

	f := newFakeMatomo(t)
	if _, err := f.adapter(nil).Connect(ctx, f.baseURL(), []byte("wrong-token")); terminalCode(err) != CodeBadToken {
		t.Fatalf("a wrong token = %v, want matomo_bad_token", err)
	} else if detail := dataimport.DetailOf(err); detail != "Unable to authenticate with the provided token. It is either invalid or expired." {
		t.Fatalf("the detail is %q, want Matomo's own message", detail)
	}
	if _, err := f.adapter(nil).Connect(ctx, f.baseURL(), []byte("  ")); terminalCode(err) != CodeBadToken {
		t.Fatalf("no token = %v", err)
	}

	empty := newFakeMatomo(t)
	empty.sites = []byte(`[]`)
	if _, err := empty.adapter(nil).Connect(ctx, empty.baseURL(), []byte(fakeToken)); terminalCode(err) != dataimport.CodeNoProperties {
		t.Fatalf("a token with no site = %v, want no_properties", err)
	}

	odd := newFakeMatomo(t)
	odd.sites = []byte(`<html>maintenance</html>`)
	if _, err := odd.adapter(nil).Connect(ctx, odd.baseURL(), []byte(fakeToken)); terminalCode(err) != dataimport.CodeSourceUnavailable {
		t.Fatalf("an unexpected 200 = %v, want source_unavailable", err)
	}

	down := newFakeMatomo(t)
	down.override["SitesManager.getSitesWithAtLeastViewAccess"] = fakeAnswer{503, `{"result":"error","message":"down"}`}
	if _, err := down.adapter(nil).Connect(ctx, down.baseURL(), []byte(fakeToken)); terminalCode(err) != dataimport.CodeSourceUnavailable {
		t.Fatalf("a 503 = %v, want source_unavailable", err)
	}

	if _, err := f.adapter(nil).Connect(ctx, "http://"+strings.TrimPrefix(f.baseURL(), "https://"), []byte(fakeToken)); terminalCode(err) != CodeBadURL {
		t.Fatalf("http:// = %v, want bad_url", err)
	}
	// * No request reached the fake for the bad URL: https is checked before any call.
	before := len(f.recorded())
	_, _ = f.adapter(nil).Connect(ctx, "ftp://example.com", []byte(fakeToken))
	if len(f.recorded()) != before {
		t.Fatal("a bad URL was fetched")
	}
}

// ListProperties is one call with the stored token (M10-c); a token Matomo now refuses is
// reconnect_required.
func TestDataImportMatomoListProperties(t *testing.T) {
	f := newFakeMatomo(t)
	props, err := f.adapter(nil).ListProperties(context.Background(), jobFor(f))
	if err != nil || len(props) != 1 || props[0].ID != "1" {
		t.Fatalf("%+v %v", props, err)
	}
	job := jobFor(f)
	job.Credential = []byte("revoked")
	if _, err := f.adapter(nil).ListProperties(context.Background(), job); terminalCode(err) != dataimport.CodeReconnectRequired {
		t.Fatalf("a refused token = %v", err)
	}
}

// GATE 7: the probe path, the month walk, and the clamps. The capture's first visit is 2026-09-19 in
// Europe/Brussels; Pulse's first pageview and "yesterday" both end the range.
func TestDataImportMatomoPlan(t *testing.T) {
	f := newFakeMatomo(t)
	a := f.adapter(nil)
	a.now = func() time.Time { return time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()

	plan, err := a.Plan(ctx, dataimport.PlanRequest{Job: jobFor(f)})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.SourceTimezone != "Europe/Brussels" || plan.RangeStart != "2026-09-19" || plan.RangeEnd != "2026-10-14" {
		t.Fatalf("plan %+v", plan)
	}
	if len(plan.Steps) != 2 || !sameStep(plan.Steps[0], Report, "2026-09-19", "2026-09-30") ||
		!sameStep(plan.Steps[1], Report, "2026-10-01", "2026-10-14") {
		t.Fatalf("steps %+v", plan.Steps)
	}

	// * NativeStartAt clamps the end to the day before Pulse's first pageview, in MATOMO's calendar:
	// * 2026-09-24 22:30 UTC is already the 25th in Brussels, so the range ends on the 24th.
	native := time.Date(2026, 9, 24, 22, 30, 0, 0, time.UTC)
	plan, err = a.Plan(ctx, dataimport.PlanRequest{Job: jobFor(f), NativeStartAt: &native})
	if err != nil || plan.RangeEnd != "2026-09-24" || len(plan.Steps) != 1 {
		t.Fatalf("clamped plan %+v, %v", plan, err)
	}
	// * The history floor moves the start.
	plan, err = a.Plan(ctx, dataimport.PlanRequest{Job: jobFor(f), HistoryFloor: "2026-09-22"})
	if err != nil || plan.RangeStart != "2026-09-22" {
		t.Fatalf("floored plan %+v, %v", plan, err)
	}
	// * Nothing left to import.
	early := time.Date(2026, 9, 19, 10, 0, 0, 0, time.UTC)
	if _, err := a.Plan(ctx, dataimport.PlanRequest{Job: jobFor(f), NativeStartAt: &early}); terminalCode(err) != dataimport.CodeNoDataInRange {
		t.Fatalf("a range before any visit = %v", err)
	}
	if _, err := a.Plan(ctx, dataimport.PlanRequest{Job: jobFor(f), HistoryFloor: "2026-10-01"}); terminalCode(err) != dataimport.CodeNoDataInRange {
		t.Fatalf("a floor past every visit = %v", err)
	}
	// * The probes read nb_visits over period=range and never ask it for unique visitors.
	for _, r := range f.recorded() {
		if r.form.Get("period") == "range" && r.form.Get("method") != "VisitsSummary.get" {
			t.Fatalf("period=range was used for %s", r.form.Get("method"))
		}
	}
}

// A manual UTC offset is its Etc/GMT zone; one that is not a whole hour has no IANA name.
func TestDataImportMatomoTimezones(t *testing.T) {
	for in, want := range map[string]string{"Europe/Brussels": "Europe/Brussels", "UTC": "UTC", "UTC+10": "Etc/GMT-10",
		"UTC-3": "Etc/GMT+3", "UTC+0": "UTC"} {
		if got, _, err := matomoLocation(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "UTC+5.5", "UTC-13", "Mars/Olympus", "Local", "UTC+x"} {
		if _, _, err := matomoLocation(in); terminalCode(err) != CodeBadSourceTimezone {
			t.Errorf("%q = %v, want bad_source_timezone", in, err)
		}
	}
}

// One bulk POST per step, eighteen reports inside, no token in any of them; the rows come back mapped
// and processed; the step is one page.
func TestDataImportMatomoFetchStepIsOneBulkCall(t *testing.T) {
	f := newFakeMatomo(t)
	a := f.adapter(&fakeSites{site: everythingSite()})
	res, err := a.FetchStep(context.Background(), jobFor(f), dataimport.Step{Report: Report, Start: capFrom, End: capThrough}, 0)
	if err != nil {
		t.Fatalf("FetchStep: %v", err)
	}
	if !res.Exhausted || res.Returned <= 0 || len(res.Split) != 0 {
		t.Fatalf("result %+v", res)
	}
	if len(res.Rows.Daily) != 9 || len(res.Rows.Dimensions) == 0 || len(res.Rows.Acquisition) == 0 {
		t.Fatalf("rows: %d daily, %d dimensions, %d acquisition", len(res.Rows.Daily), len(res.Rows.Dimensions), len(res.Rows.Acquisition))
	}
	calls := 0
	for _, r := range f.recorded() {
		if r.form.Get("method") == "API.getBulkRequest" {
			calls++
			n := 0
			for k, v := range r.form {
				if strings.HasPrefix(k, "urls[") {
					n++
					if strings.Contains(v[0], "token_auth") {
						t.Fatalf("a nested call carried a token: %s", v[0])
					}
				}
			}
			if n != 18 {
				t.Fatalf("the bulk call carried %d reports, want 18", n)
			}
		}
	}
	if calls != 1 || len(f.recorded()) != 1 {
		t.Fatalf("%d bulk calls, %d requests; want one of each", calls, len(f.recorded()))
	}
	assertTokenOnlyInBodies(t, f)
}

// GATE 8's unit half: a lowered API_bulk_request_limit (General_MaximumNumberOfBulkRequestUrlsIs, a
// 400) falls back to eighteen sequential calls for that step, and the rows are the same.
func TestDataImportMatomoBulkLimitFallsBackToSequentialCalls(t *testing.T) {
	step := dataimport.Step{Report: Report, Start: capFrom, End: capThrough}
	bulk := newFakeMatomo(t)
	viaBulk, err := bulk.adapter(&fakeSites{site: everythingSite()}).FetchStep(context.Background(), jobFor(bulk), step, 0)
	if err != nil {
		t.Fatal(err)
	}
	limited := newFakeMatomo(t)
	limited.bulkLimit = 5
	viaCalls, err := limited.adapter(&fakeSites{site: everythingSite()}).FetchStep(context.Background(), jobFor(limited), step, 0)
	if err != nil {
		t.Fatalf("a bulk limit failed the step: %v", err)
	}
	if !sameRows(viaBulk, viaCalls) {
		t.Fatal("one call at a time imported different rows than the bulk call")
	}
	sequential := 0
	for _, r := range limited.recorded() {
		if m := r.form.Get("method"); m != "API.getBulkRequest" && m != "" {
			sequential++
		}
	}
	if sequential != 18 {
		t.Fatalf("%d sequential calls, want 18", sequential)
	}
	assertTokenOnlyInBodies(t, limited)
}

// A report that fails INSIDE the bulk answer is read again on its own, where its status classifies it:
// a refusal of the token (401) is reconnect_required; a server error is transient.
func TestDataImportMatomoAFailedReportIsClassifiedByItsOwnStatus(t *testing.T) {
	step := dataimport.Step{Report: Report, Start: capFrom, End: capThrough}
	for status, wantTerminal := range map[int]string{401: dataimport.CodeReconnectRequired, 500: ""} {
		f := newFakeMatomo(t)
		f.failMethod, f.failStatus = "UserLanguage.getLanguageCode", status
		_, err := f.adapter(&fakeSites{site: everythingSite()}).FetchStep(context.Background(), jobFor(f), step, 0)
		if err == nil {
			t.Fatalf("status %d: the step succeeded", status)
		}
		if got := terminalCode(err); got != wantTerminal {
			t.Fatalf("status %d: terminal code %q, want %q (%v)", status, got, wantTerminal, err)
		}
	}
	// * A token refused at the root of the bulk call ends the import for the customer to reconnect.
	f := newFakeMatomo(t)
	job := jobFor(f)
	job.Credential = []byte("deleted-in-matomo")
	if _, err := f.adapter(&fakeSites{site: everythingSite()}).FetchStep(context.Background(), job, step, 0); terminalCode(err) != dataimport.CodeReconnectRequired {
		t.Fatalf("a deleted token = %v", err)
	}
	// * 429 pauses, honouring Retry-After.
	busy := newFakeMatomo(t)
	busy.override["API.getBulkRequest"] = fakeAnswer{429, `{"result":"error","message":"slow down"}`}
	a := busy.adapter(&fakeSites{site: everythingSite()})
	now := time.Date(2026, 9, 28, 9, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	_, err := a.FetchStep(context.Background(), jobFor(busy), step, 0)
	var wait *dataimport.WaitError
	if !errors.As(err, &wait) || !wait.Until.Equal(now.Add(10*time.Second)) {
		t.Fatalf("a 429 = %v, want a wait of the shared minimum backoff", err)
	}
}

// A month whose bulk answer passes 32 MiB is read one report at a time; a report that alone passes it
// splits the month into its days; a single day that still does is a transient failure — never a
// truncated prefix taken as data.
func TestDataImportMatomoOversizeAnswers(t *testing.T) {
	huge := `{"2026-09-19":[` + strings.Repeat(`{"label":"/x","nb_visits":1,"nb_hits":1,"url":"https://x.test/x"},`, (reportBodyCap/60)+10) + `{"label":"/y","nb_visits":1,"nb_hits":1,"url":"u"}]}`
	f := newFakeMatomo(t)
	f.override["Actions.getPageUrls"] = fakeAnswer{200, huge}
	f.override["API.getBulkRequest"] = fakeAnswer{200, "[" + huge + "]"}
	a := f.adapter(&fakeSites{site: everythingSite()})

	res, err := a.FetchStep(context.Background(), jobFor(f), dataimport.Step{Report: Report, Start: "2026-09-01", End: "2026-09-30"}, 0)
	if err != nil {
		t.Fatalf("a month too large: %v", err)
	}
	if len(res.Split) != 30 || !sameStep(res.Split[0], Report, "2026-09-01", "2026-09-01") ||
		res.Split[29].End != "2026-09-30" || len(res.Rows.Daily) != 0 {
		t.Fatalf("split %d steps, first %+v, rows %d", len(res.Split), res.Split, len(res.Rows.Daily))
	}
	_, err = a.FetchStep(context.Background(), jobFor(f), dataimport.Step{Report: Report, Start: "2026-09-19", End: "2026-09-19"}, 0)
	if err == nil || !errors.Is(err, errTooLarge) || terminalCode(err) != "" {
		t.Fatalf("a single day too large = %v, want a transient errTooLarge", err)
	}
}

// Revoke is nil, always (M10-j): Matomo cannot revoke a token over its API.
func TestDataImportMatomoRevokeIsANoOp(t *testing.T) {
	if err := New(nil).Revoke(context.Background(), []byte(fakeToken)); err != nil {
		t.Fatal(err)
	}
}

func sameRows(a, b *dataimport.StepResult) bool {
	ja, _ := json.Marshal(a.Rows)
	jb, _ := json.Marshal(b.Rows)
	return string(ja) == string(jb)
}

func sameStep(s dataimport.Step, report, start, end string) bool {
	return s.Report == report && s.Start == start && s.End == end && len(s.Params) == 0
}

// A bad token is a 401 whatever the body: the public demo (5.13.0) answers one with an HTML error page,
// not the JSON error shape 5.14.0 uses. A 403 counts only in Matomo's own shape — a firewall's 403 is
// not a verdict on the token.
func TestDataImportMatomoATokenRefusalIsItsStatus(t *testing.T) {
	f := newFakeMatomo(t)
	f.override["SitesManager.getSitesWithAtLeastViewAccess"] = fakeAnswer{401, `<!DOCTYPE html><html><body><h2>Unable to authenticate</h2></body></html>`}
	_, err := f.adapter(nil).Connect(context.Background(), f.baseURL(), []byte(fakeToken))
	if terminalCode(err) != CodeBadToken || dataimport.DetailOf(err) != "" {
		t.Fatalf("an HTML 401 = %v (detail %q), want matomo_bad_token with no detail", err, dataimport.DetailOf(err))
	}
	f.override["SitesManager.getSitesWithAtLeastViewAccess"] = fakeAnswer{403, `<html>blocked by a firewall</html>`}
	if _, err := f.adapter(nil).Connect(context.Background(), f.baseURL(), []byte(fakeToken)); terminalCode(err) != dataimport.CodeSourceUnavailable {
		t.Fatalf("a firewall's 403 = %v, want source_unavailable", err)
	}
	f.override["SitesManager.getSitesWithAtLeastViewAccess"] = fakeAnswer{403, `{"result":"error","message":"You can't access this resource."}`}
	if _, err := f.adapter(nil).Connect(context.Background(), f.baseURL(), []byte(fakeToken)); terminalCode(err) != CodeBadToken {
		t.Fatalf("Matomo's own 403 = %v, want matomo_bad_token", err)
	}
}
