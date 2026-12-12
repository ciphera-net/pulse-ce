package ga4

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
)

// fakeGoogle is Google's OAuth, Admin API and Data API in one test server, answering from testdata.
// runReport answers are PAGED by the fake itself: it slices the fixture's rows by the request's limit
// and offset and reports the fixture's full length as rowCount, as the Data API does.
type fakeGoogle struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// reports maps a report key (reportKey) to its fixture; override answers one call with a status and
	// fixture before falling back (a queue: each entry answers once).
	reports  map[string]string
	override map[string][]fakeAnswer
	compat   string
	// refresh is the token endpoint's fixture and status.
	refresh       string
	refreshStatus int
	revokeStatus  int
	revokeBody    string

	requests []fakeRequest
}

type fakeAnswer struct {
	status  int
	fixture string
}

type fakeRequest struct {
	Method, Path, Query, Auth string
	Body                      map[string]any
	Form                      map[string][]string
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	f := &fakeGoogle{t: t, compat: "compat_ok.json", refresh: "token_refresh.json", refreshStatus: 200, revokeStatus: 200, revokeBody: "{}",
		override: map[string][]fakeAnswer{},
		reports: map[string]string{
			"yearMonth|sessions,screenPageViews": "report_probe_yearmonth.json",
			"date|sessions,screenPageViews":      "report_probe_date.json",
			"hostName|screenPageViews":           "report_hostnames.json",
			"eventName|eventCount":               "report_event_names.json",
			key(ReportDaily):                     "report_daily.json",
			key(ReportMonthly):                   "report_monthly.json",
			key(ReportPages):                     "report_pages.json",
			key(ReportEntryPages):                "report_entry_pages.json",
			key(ReportAcquisition):               "report_acquisition.json",
			key(ReportDirect):                    "report_direct.json",
			key(ReportCountries):                 "report_countries.json",
			key(ReportRegions):                   "report_regions.json",
			key(ReportCities):                    "report_cities.json",
			key(ReportDevices):                   "report_devices.json",
			key(ReportBrowsers):                  "report_browsers.json",
			key(ReportOS):                        "report_os.json",
			key(ReportLanguages):                 "report_languages.json",
			key(ReportScreens):                   "report_screens.json",
			key(ReportEvents):                    "report_events.json",
		}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// key is a report shape's key: its dimensions, "|", its metrics.
func key(report string) string {
	r, ok := reportByName(report)
	if !ok {
		panic(report)
	}
	return strings.Join(r.dims, ",") + "|" + strings.Join(r.metrics, ",")
}

func (f *fakeGoogle) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	req := fakeRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") && len(body) > 0 {
		_ = json.Unmarshal(body, &req.Body)
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		_ = r.ParseForm()
		req.Form = r.PostForm
	}
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()

	switch p := r.URL.Path; {
	case p == "/oauth/token":
		f.write(w, f.refreshStatus, f.refresh)
	case p == "/oauth/revoke":
		w.WriteHeader(f.revokeStatus)
		_, _ = w.Write([]byte(f.revokeBody))
	case p == "/admin/accountSummaries":
		if r.URL.Query().Get("pageToken") == "AJbMfCx0-page-2" {
			f.write(w, 200, "account_summaries_page2.json")
		} else {
			f.write(w, 200, f.fixtureOr("accountSummaries", "account_summaries_page1.json"))
		}
	case strings.HasPrefix(p, "/admin/properties/") && strings.HasSuffix(p, "/dataStreams"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/admin/properties/"), "/dataStreams")
		f.write(w, 200, "data_streams_"+id+".json")
	case strings.HasPrefix(p, "/admin/properties/"):
		f.write(w, 200, "property_"+strings.TrimPrefix(p, "/admin/properties/")+".json")
	case strings.HasSuffix(p, ":checkCompatibility"):
		f.write(w, 200, f.compat)
	case strings.HasSuffix(p, ":runReport"):
		f.runReport(w, req.Body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGoogle) fixtureOr(k, fallback string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.reports[k]; ok {
		return v
	}
	return fallback
}

func (f *fakeGoogle) write(w http.ResponseWriter, status int, fixture string) {
	b, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		f.t.Errorf("fixture %s: %v", fixture, err)
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func reportKeyOf(body map[string]any) string {
	names := func(k string) []string {
		var out []string
		for _, x := range body[k].([]any) {
			out = append(out, x.(map[string]any)["name"].(string))
		}
		return out
	}
	return strings.Join(names("dimensions"), ",") + "|" + strings.Join(names("metrics"), ",")
}

func (f *fakeGoogle) runReport(w http.ResponseWriter, body map[string]any) {
	k := reportKeyOf(body)
	f.mu.Lock()
	var ans fakeAnswer
	if q := f.override[k]; len(q) > 0 {
		ans, f.override[k] = q[0], q[1:]
	} else {
		ans = fakeAnswer{status: 200, fixture: f.reports[k]}
	}
	f.mu.Unlock()
	if ans.fixture == "" {
		f.t.Errorf("no fixture for the report %s", k)
		w.WriteHeader(500)
		return
	}
	if ans.status != 200 {
		f.write(w, ans.status, ans.fixture)
		return
	}
	raw, err := os.ReadFile(filepath.Join("testdata", ans.fixture))
	if err != nil {
		f.t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(raw, &resp); err != nil {
		f.t.Fatal(err)
	}
	rows, _ := resp["rows"].([]any)
	rows = inDateRange(body, rows)
	offset, _ := strconv.Atoi(body["offset"].(string))
	limit, _ := strconv.Atoi(body["limit"].(string))
	resp["rowCount"] = len(rows)
	end := min(offset+limit, len(rows))
	if offset > len(rows) {
		offset = len(rows)
	}
	if page := rows[offset:end]; len(page) > 0 {
		resp["rows"] = page
	} else {
		delete(resp, "rows")
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// answer queues one answer for a report shape.
func (f *fakeGoogle) answer(report string, status int, fixture string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := report
	if !strings.Contains(report, "|") {
		k = key(report)
	}
	f.override[k] = append(f.override[k], fakeAnswer{status: status, fixture: fixture})
}

func (f *fakeGoogle) setReport(k, fixture string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reports[k] = fixture
}

func (f *fakeGoogle) calls(pathSuffix string) []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.requests {
		if strings.HasSuffix(r.Path, pathSuffix) {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeGoogle) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

func (f *fakeGoogle) oauth() *googleoauth.Client {
	return googleoauth.NewWithEndpoints("cid", "secret", googleoauth.Endpoints{
		Auth: f.srv.URL + "/oauth/auth", Token: f.srv.URL + "/oauth/token", Revoke: f.srv.URL + "/oauth/revoke", UserInfo: f.srv.URL + "/oauth/userinfo",
	}, f.srv.Client())
}

// testNow is the fake clock: 10 March 2026, so the fixture property (created 20 December 2025, data
// from 5 January) plans January 5 → March 9.
var testNow = time.Date(2026, 3, 10, 10, 0, 0, 0, time.UTC)

func (f *fakeGoogle) adapter(sites SiteReader) *Adapter {
	a := NewWithEndpoints(sites, f.oauth(), Endpoints{Admin: f.srv.URL + "/admin", Data: f.srv.URL + "/data"}, f.srv.Client())
	a.now = func() time.Time { return testNow }
	return a
}

// stubSites is a SiteReader with one site collecting everything.
type stubSites struct {
	site     *database.Site
	nativeAt *time.Time
}

func (s *stubSites) GetSiteByID(context.Context, string) (*database.Site, error) { return s.site, nil }
func (s *stubSites) FirstCountedPageviewAt(context.Context, string) (*time.Time, error) {
	return s.nativeAt, nil
}

func allCollecting() *stubSites {
	return &stubSites{site: &database.Site{ID: "site-1", Domain: "site.example", CollectPagePaths: true, CollectReferrers: true,
		CollectDeviceInfo: true, CollectGeoData: "full", CollectScreenResolution: true, CollectAudienceData: true}}
}

// freshCredential is a credential whose access token has an hour left.
func freshCredential() []byte {
	b, _ := json.Marshal(credential{RefreshToken: "1//refresh", AccessToken: "ya29.fresh", Expiry: testNow.Add(time.Hour)})
	return b
}

// selectedJob is a confirmed import's job: the fixture property, its web stream, its two hostnames.
func selectedJob() dataimport.Job {
	opts, _ := json.Marshal(Options{GoogleSub: "109876543210987654321", GoogleEmail: "owner@example.test",
		StreamIDs: []string{"11223344"}, Hostnames: []string{"site.example", "www.site.example"}})
	return dataimport.Job{ImportID: "imp-1", SiteID: "site-1", PropertyID: "properties/556606761", SourceTimezone: "Europe/Brussels",
		Options: opts, Credential: freshCredential()}
}

// inDateRange keeps the rows whose day (or month) lies inside the request's date range, as the Data API
// only ever answers rows of the range asked for.
func inDateRange(body map[string]any, rows []any) []any {
	dims := body["dimensions"].([]any)
	first := dims[0].(map[string]any)["name"].(string)
	if first != "date" && first != "yearMonth" {
		return rows
	}
	dr := body["dateRanges"].([]any)[0].(map[string]any)
	lo := strings.ReplaceAll(dr["startDate"].(string), "-", "")
	hi := strings.ReplaceAll(dr["endDate"].(string), "-", "")
	if first == "yearMonth" {
		lo, hi = lo[:6], hi[:6]
	}
	var out []any
	for _, r := range rows {
		v := r.(map[string]any)["dimensionValues"].([]any)[0].(map[string]any)["value"].(string)
		if v >= lo && v <= hi {
			out = append(out, r)
		}
	}
	return out
}
