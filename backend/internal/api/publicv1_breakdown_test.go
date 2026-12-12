package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// mockBreakdownStore records which query ran and with what, and returns one
// fixed row per dimension so a test can see which function answered.
type mockBreakdownStore struct {
	noImports
	site        *database.Site
	err         error
	called      string
	gotLimit    int
	gotFilters  []database.DimensionFilter
	gotHide     *bool
	gotUTMDim   string
	channels    []*database.ChannelStat
	emptyResult bool
}

func (m *mockBreakdownStore) GetSiteByID(_ context.Context, _ string) (*database.Site, error) {
	return m.site, nil
}

func (m *mockBreakdownStore) rec(name string, limit int, f []database.DimensionFilter) {
	m.called, m.gotLimit, m.gotFilters = name, limit, f
}

func (m *mockBreakdownStore) pages(name string, limit int, f []database.DimensionFilter) ([]*database.TopPage, error) {
	m.rec(name, limit, f)
	if m.err != nil || m.emptyResult {
		return nil, m.err
	}
	return []*database.TopPage{{Path: "/" + name, Visitors: 1, Pageviews: 2}}, nil
}

func (m *mockBreakdownStore) GetTopPages(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.TopPage, error) {
	return m.pages("page", l, f)
}
func (m *mockBreakdownStore) GetEntryPages(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.TopPage, error) {
	return m.pages("entry", l, f)
}
func (m *mockBreakdownStore) GetExitPages(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.TopPage, error) {
	return m.pages("exit", l, f)
}
func (m *mockBreakdownStore) GetTopReferrers(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.TopReferrer, error) {
	m.rec("referrer", l, f)
	return []*database.TopReferrer{{Referrer: "news.ycombinator.com", Visitors: 3, Pageviews: 4}}, m.err
}
func (m *mockBreakdownStore) GetChannelStats(_ context.Context, _ string, _, _ time.Time, f []database.DimensionFilter) ([]*database.ChannelStat, error) {
	m.rec("channel", 0, f)
	return m.channels, m.err
}
func (m *mockBreakdownStore) GetCountryStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter, hide bool) ([]*database.CountryStat, error) {
	m.rec("country", l, f)
	m.gotHide = &hide
	return []*database.CountryStat{{Country: "BE", Visitors: 5, Pageviews: 6}}, m.err
}
func (m *mockBreakdownStore) GetRegionStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter, hide bool) ([]*database.RegionStat, error) {
	m.rec("region", l, f)
	m.gotHide = &hide
	return []*database.RegionStat{{Region: "Limburg", Country: "BE", Visitors: 1, Pageviews: 1}}, m.err
}
func (m *mockBreakdownStore) GetBrowserStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.BrowserStat, error) {
	m.rec("browser", l, f)
	return []*database.BrowserStat{{Browser: "Firefox", Visitors: 1, Pageviews: 1}}, m.err
}
func (m *mockBreakdownStore) GetOSStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.OSStat, error) {
	m.rec("os", l, f)
	return []*database.OSStat{{OS: "Linux", Visitors: 1, Pageviews: 1}}, m.err
}
func (m *mockBreakdownStore) GetDeviceStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.DeviceStat, error) {
	m.rec("device", l, f)
	return []*database.DeviceStat{{Device: "tablet", Visitors: 1, Pageviews: 1}}, m.err
}
func (m *mockBreakdownStore) GetLanguageStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter) ([]*database.LanguageStat, error) {
	m.rec("language", l, f)
	return []*database.LanguageStat{{Language: "de-DE", Visitors: 1, Pageviews: 1}}, m.err
}
func (m *mockBreakdownStore) GetUTMDimensionStats(_ context.Context, _ string, _, _ time.Time, l int, f []database.DimensionFilter, dim string) ([]*database.UTMStat, error) {
	m.rec("utm", l, f)
	m.gotUTMDim = dim
	return []*database.UTMStat{{Value: "newsletter", Visitors: 7, Pageviews: 9}}, m.err
}

func breakdownRouter(store PublicBreakdownStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: liveKey()}))
	g.GET("/sites/:id/breakdown", APIKeyBreakdownHandler(store))
	return r
}

func breakdownPath(query string) string {
	return "/api/public/v1/sites/" + testSiteA + "/breakdown?" + query
}

func decodeBreakdown(t *testing.T, body []byte) publicv1.BreakdownEnvelope {
	t.Helper()
	var env publicv1.BreakdownEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode: %v; body %s", err, body)
	}
	return env
}

// * Every dimension the wire-types module publishes must be answered by a
// * query. The allowlist is built from publicv1.BreakdownDimensions(), so a
// * dimension added there without a case in RunBreakdown would pass validation
// * and then 500 — this catches it at build time instead.
func TestEveryBreakdownDimensionIsServed(t *testing.T) {
	want := map[string]string{
		"page": "page", "entry_page": "entry", "exit_page": "exit", "referrer": "referrer",
		"channel": "channel", "country": "country", "region": "region", "browser": "browser",
		"os": "os", "device": "device", "language": "language",
		"utm_source": "utm", "utm_medium": "utm", "utm_campaign": "utm",
	}
	for _, dim := range publicv1.BreakdownDimensions() {
		t.Run(dim, func(t *testing.T) {
			store := &mockBreakdownStore{site: brusselsSite(),
				channels: []*database.ChannelStat{{Channel: "Direct", Visitors: 1, Pageviews: 1}}}
			rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension="+dim))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
			}
			if store.called != want[dim] {
				t.Errorf("dimension %s answered by %q, want %q", dim, store.called, want[dim])
			}
			env := decodeBreakdown(t, rec.Body.Bytes())
			if env.Data.Dimension != dim || len(env.Data.Rows) != 1 {
				t.Errorf("data = %+v", env.Data)
			}
			if dim == "utm_source" || dim == "utm_medium" || dim == "utm_campaign" {
				if store.gotUTMDim != dim {
					t.Errorf("utm query asked for %q, want %q", store.gotUTMDim, dim)
				}
			}
		})
	}
}

// * The excluded dimensions are filterable, not groupable, and the refusal
// * must say so — the caller is often an assistant that will read the message
// * and retry, so it has to name what IS accepted.
func TestBreakdownRefusesExcludedAndUnknownDimensions(t *testing.T) {
	for _, q := range []string{"", "dimension=", "dimension=city", "dimension=timezone",
		"dimension=screen_resolution", "dimension=utm_term", "dimension=utm_content",
		"dimension=event_name", "dimension=PAGE"} {
		t.Run(q, func(t *testing.T) {
			store := &mockBreakdownStore{site: brusselsSite()}
			rec := callAuthed(t, breakdownRouter(store), breakdownPath(q))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400; body %s", rec.Code, rec.Body.String())
			}
			if store.called != "" {
				t.Errorf("a refused dimension still queried %q", store.called)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"type":"invalid_request"`) || !strings.Contains(body, "utm_campaign") {
				t.Errorf("refusal must be the public error envelope naming the accepted dimensions: %s", body)
			}
		})
	}
}

// * The internal filters= DSL must be refused, never ignored: ignoring it
// * answers with the whole site's ranking to a caller who asked for a slice.
// * Found on staging before release (the route first shipped ignoring it).
func TestBreakdownRefusesLegacyFilterSyntax(t *testing.T) {
	for _, q := range []string{"dimension=page&filters=country==BE", "dimension=page&filters=",
		"dimension=page&filter=country==BE&filters=v2:country|BE"} {
		t.Run(q, func(t *testing.T) {
			store := &mockBreakdownStore{site: brusselsSite()}
			rec := callAuthed(t, breakdownRouter(store), breakdownPath(q))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400; body %s", rec.Code, rec.Body.String())
			}
			if store.called != "" {
				t.Errorf("a refused request still queried %q", store.called)
			}
			if !strings.Contains(rec.Body.String(), `"code":"legacy_filter_syntax"`) {
				t.Errorf("want legacy_filter_syntax, got %s", rec.Body.String())
			}
		})
	}
}

func TestBreakdownLimit(t *testing.T) {
	cases := []struct {
		q    string
		code int
		want int
	}{
		{"", http.StatusOK, 20},
		{"&limit=1", http.StatusOK, 1},
		{"&limit=100", http.StatusOK, 100},
		{"&limit=0", http.StatusBadRequest, 0},
		{"&limit=101", http.StatusBadRequest, 0},
		{"&limit=ten", http.StatusBadRequest, 0},
	}
	for _, tc := range cases {
		store := &mockBreakdownStore{site: brusselsSite()}
		rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension=browser"+tc.q))
		if rec.Code != tc.code {
			t.Errorf("%q: status %d, want %d; %s", tc.q, rec.Code, tc.code, rec.Body.String())
			continue
		}
		if tc.code == http.StatusOK && store.gotLimit != tc.want {
			t.Errorf("%q: limit passed %d, want %d", tc.q, store.gotLimit, tc.want)
		}
		if tc.code == http.StatusBadRequest && !strings.Contains(rec.Body.String(), `"code":"invalid_limit"`) {
			t.Errorf("%q: want invalid_limit, got %s", tc.q, rec.Body.String())
		}
	}
}

// * The site owner's "hide unknown locations" choice is honoured through the
// * API exactly as on the dashboard — and only where it means something.
func TestBreakdownHonoursHideUnknownLocations(t *testing.T) {
	for _, hide := range []bool{true, false} {
		for _, dim := range []string{"country", "region"} {
			site := brusselsSite()
			site.HideUnknownLocations = hide
			store := &mockBreakdownStore{site: site}
			rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension="+dim))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d", dim, rec.Code)
			}
			if store.gotHide == nil || *store.gotHide != hide {
				t.Errorf("%s with HideUnknownLocations=%v passed %v", dim, hide, store.gotHide)
			}
		}
	}
}

// * A region name alone is ambiguous (Limburg is in Belgium and the
// * Netherlands), so region rows carry their country; other rows do not.
func TestBreakdownRegionRowsCarryCountry(t *testing.T) {
	store := &mockBreakdownStore{site: brusselsSite()}
	rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension=region"))
	if !strings.Contains(rec.Body.String(), `{"value":"Limburg","country":"BE","visitors":1,"pageviews":1,"instrument":"measured"}`) {
		t.Errorf("region row = %s", rec.Body.String())
	}
	rec = callAuthed(t, breakdownRouter(&mockBreakdownStore{site: brusselsSite()}), breakdownPath("dimension=browser"))
	if strings.Contains(rec.Body.String(), `"country"`) {
		t.Errorf("a browser row carries country: %s", rec.Body.String())
	}
}

// * The channel query takes no LIMIT (a fixed taxonomy), so the caller's limit
// * is applied to its result instead of being silently ignored.
func TestBreakdownChannelHonoursLimit(t *testing.T) {
	store := &mockBreakdownStore{site: brusselsSite(), channels: []*database.ChannelStat{
		{Channel: "Direct", Visitors: 9}, {Channel: "Organic Search", Visitors: 5}, {Channel: "Social", Visitors: 2},
	}}
	env := decodeBreakdown(t, callAuthed(t, breakdownRouter(store), breakdownPath("dimension=channel&limit=2")).Body.Bytes())
	if len(env.Data.Rows) != 2 || env.Data.Rows[1].Value != "Organic Search" {
		t.Errorf("rows = %+v", env.Data.Rows)
	}
}

// * No privacy floor (ruling D3): a filtered one-visitor row comes back
// * with its real count, meta.suppressed stays false, and min_cell_size is not
// * advertised on a route that does not apply it.
func TestBreakdownHasNoFloor(t *testing.T) {
	store := &mockBreakdownStore{site: brusselsSite()}
	rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension=browser&filter=country==DE&period=30d"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"visitors":1`, `"suppressed":false`, `"range":{`, `"period":"30d"`, `"timezone":"Europe/Brussels"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
	if strings.Contains(body, "min_cell_size") {
		t.Errorf("breakdown advertises a floor it does not apply: %s", body)
	}
	if len(store.gotFilters) != 1 || store.gotFilters[0].Dimension != "country" {
		t.Errorf("filters passed = %+v", store.gotFilters)
	}
}

// * An empty range is an empty list, never null.
func TestBreakdownEmptyIsAnEmptyList(t *testing.T) {
	store := &mockBreakdownStore{site: brusselsSite(), emptyResult: true}
	rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension=page"))
	if !strings.Contains(rec.Body.String(), `"rows":[]`) {
		t.Errorf("empty breakdown must serialize rows as [], got %s", rec.Body.String())
	}
}

func TestBreakdownQueryFailureIsAServerError(t *testing.T) {
	store := &mockBreakdownStore{site: brusselsSite(), err: errors.New("boom")}
	rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension=browser"))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"code":"breakdown_query_failed"`) {
		t.Errorf("status %d body %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("an internal error leaked into the response: %s", rec.Body.String())
	}
}

// * The published price: ceil(days/7) × (1 + filter dims) × 3 × (5 if filtered).
// * The breakdown dimension is the shape, not an extra dimension.
func TestBreakdownQuotaCost(t *testing.T) {
	const route = "/api/public/v1/sites/:id/breakdown"
	tests := []struct {
		name  string
		query string
		want  int64
	}{
		{"30 days unfiltered — the design's worked figure", "dimension=country&period=30d", 15},
		{"one week unfiltered", "dimension=page&period=7d", 3},
		{"no range is the 7-day default", "dimension=page", 3},
		{"one week, one filter", "dimension=page&period=7d&filter=country==BE", 30},
		{"30 days, one filter", "dimension=country&period=30d&filter=browser==Firefox", 150},
		{"30 days, two filter dimensions", "dimension=os&period=30d&filter=country==BE&filter=browser==Firefox", 225},
		{"a year unfiltered", "dimension=page&period=year", 159},
		{"unparseable range errs upward", "dimension=page&from=yesterday&to=today", 159},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := costForRoute(t, route, tt.query); got != tt.want {
				t.Errorf("cost = %d, want %d", got, tt.want)
			}
		})
	}
}
