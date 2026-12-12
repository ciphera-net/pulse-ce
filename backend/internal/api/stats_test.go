package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * Valid UUID used in tests so handlers pass param validation.
const testSiteIDUUID = "00000000-0000-0000-0000-000000000001"

// * mockStatsQueryStore mocks StatsQueryStore for handler tests.
type mockStatsQueryStore struct {
	getSiteByID                  func(ctx context.Context, siteID string) (*database.Site, error)
	getStatsForDateRange         func(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*database.Stats, error)
	getFilteredStatsForDateRange func(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) (*database.Stats, error)
	dataWindows                  func(ctx context.Context, site *database.Site, now time.Time) (database.SiteDataWindows, error)
}

// GetSiteDataWindows serves period=all. Default: every surface has 1 Mar–today.
func (m *mockStatsQueryStore) GetSiteDataWindows(ctx context.Context, site *database.Site, now time.Time) (database.SiteDataWindows, error) {
	if m.dataWindows != nil {
		return m.dataWindows(ctx, site, now)
	}
	w := database.SiteDataWindows{}
	for _, s := range database.AllSurfaces {
		w[s] = &database.DayWindow{From: "2026-03-01", Through: now.UTC().Format("2006-01-02")}
	}
	return w, nil
}

func (m *mockStatsQueryStore) GetSiteByID(ctx context.Context, siteID string) (*database.Site, error) {
	if m.getSiteByID != nil {
		return m.getSiteByID(ctx, siteID)
	}
	return nil, nil
}

// LoadImportScope: the mocked sites have no imported history.
func (m *mockStatsQueryStore) LoadImportScope(ctx context.Context, site *database.Site) (*database.ImportScope, error) {
	return &database.ImportScope{SiteID: site.ID, Timezone: site.Timezone}, nil
}

func (m *mockStatsQueryStore) GetStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*database.Stats, error) {
	if m.getStatsForDateRange != nil {
		return m.getStatsForDateRange(ctx, siteID, startDate, endDate, timezone)
	}
	return nil, nil
}

func (m *mockStatsQueryStore) GetFilteredStatsForDateRange(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) (*database.Stats, error) {
	if m.getFilteredStatsForDateRange != nil {
		return m.getFilteredStatsForDateRange(ctx, siteID, startDate, endDate, filters)
	}
	return nil, nil
}

func TestGetStatsHandler_InvalidID_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockStatsQueryStore{}
	router := gin.New()
	router.GET("/sites/:id/stats", GetStatsHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/sites/not-a-uuid/stats", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid UUID, got %d", w.Code)
	}
}

func TestGetStatsHandler_SiteNotFound_Returns404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockStatsQueryStore{
		getSiteByID: func(ctx context.Context, siteID string) (*database.Site, error) {
			return nil, nil
		},
	}
	router := gin.New()
	router.GET("/sites/:id/stats", GetStatsHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/stats", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", w.Code)
	}
}

func TestGetStatsHandler_AccessDenied_Returns403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: testSiteIDUUID, Domain: "example.com", UserID: "other-user",
		IsPublic: false, PasswordHash: database.Site{}.PasswordHash,
	}
	db := &mockStatsQueryStore{
		getSiteByID: func(ctx context.Context, siteID string) (*database.Site, error) {
			return site, nil
		},
	}
	router := gin.New()
	router.GET("/sites/:id/stats", GetStatsHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/stats", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
}

// A public-scoped read (public site, no org context) refuses an arbitrary date range
// BEFORE parsing it (F1) — so this exercises the public-scoped guard, not date parsing.
func TestGetStatsHandler_PublicScopedRejectsDateRange_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: testSiteIDUUID, Domain: "example.com", UserID: "u1",
		IsPublic: true, PasswordHash: database.Site{}.PasswordHash,
	}
	db := &mockStatsQueryStore{
		getSiteByID: func(ctx context.Context, siteID string) (*database.Site, error) {
			return site, nil
		},
	}
	router := gin.New()
	router.GET("/sites/:id/stats", GetStatsHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/stats?start_date=2026-08-01&end_date=2026-08-02", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "fixed periods only") {
		t.Errorf("body should explain the public-scoped restriction, got %s", w.Body.String())
	}
}

// A MEMBER read reaches parseDateRange, so an unparseable date is a genuine parse 400
// there — the coverage the public-scoped test above no longer provides.
func TestGetStatsHandler_MemberInvalidStartDate_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	org := "00000000-0000-0000-0000-0000000000ab"
	site := &database.Site{
		ID: testSiteIDUUID, Domain: "example.com", UserID: "u1",
		OrganizationID: &org, IsPublic: true,
	}
	db := &mockStatsQueryStore{
		getSiteByID: func(ctx context.Context, siteID string) (*database.Site, error) {
			return site, nil
		},
	}
	router := gin.New()
	router.Use(setOrg(org)) // authenticated as the owning org → member read
	router.GET("/sites/:id/stats", GetStatsHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/stats?start_date=invalid", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for an invalid date on a member read, got %d", w.Code)
	}
}

func TestGetStatsHandler_ValidRequest_Returns200(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: testSiteIDUUID, Domain: "example.com", UserID: "u1",
		IsPublic: true, PasswordHash: database.Site{}.PasswordHash,
	}
	stats := &database.Stats{Pageviews: 10, Visitors: 5, BounceRate: f64p(50), AvgDuration: f64p(30), AvgScrollDepth: f64p(0), AvgVisibleDuration: f64p(0)}
	db := &mockStatsQueryStore{
		getSiteByID: func(ctx context.Context, siteID string) (*database.Site, error) {
			return site, nil
		},
		getStatsForDateRange: func(ctx context.Context, siteID string, startDate, endDate time.Time, timezone string) (*database.Stats, error) {
			return stats, nil
		},
	}
	router := gin.New()
	router.GET("/sites/:id/stats", GetStatsHandler(db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/stats", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var got database.Stats
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Pageviews != 10 || got.Visitors != 5 {
		t.Errorf("stats: pageviews=%d visitors=%d", got.Pageviews, got.Visitors)
	}
}

// * Ensure *database.Client implements StatsQueryStore at compile time.
var _ StatsQueryStore = (*database.Client)(nil)

// * ParseFilters value unescaping: v2-prefixed input has values
// * percent-escaped by the frontend for the format's delimiters ("," "|" ";")
// * and "%". Unprefixed input is the legacy format and must parse byte-for-byte
// * as it always did — ingest stores page paths containing literal %2C/%7C/%3B/%25
// * (url.Values.Encode on retained query strings), and legacy bookmarked URLs
// * filtering on those paths must keep matching them.
func TestParseFilters_ValueUnescaping(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name  string
		param string // inner filter format, as produced by lib/filters.ts
		want  []database.DimensionFilter
	}{
		{
			"v2 plain values",
			"v2:browser|is|Chrome,country|is|US;GB",
			[]database.DimensionFilter{
				{Dimension: "browser", Operator: "is", Values: []string{"Chrome"}},
				{Dimension: "country", Operator: "is", Values: []string{"US", "GB"}},
			},
		},
		{
			"v2 escaped comma in value",
			"v2:page|is|/a%2Cb",
			[]database.DimensionFilter{
				{Dimension: "page", Operator: "is", Values: []string{"/a,b"}},
			},
		},
		{
			"v2 escaped pipe and semicolon in value",
			"v2:utm_campaign|contains|summer%7Csale%3B50",
			[]database.DimensionFilter{
				{Dimension: "utm_campaign", Operator: "contains", Values: []string{"summer|sale;50"}},
			},
		},
		{
			"v2 escaped percent in value",
			"v2:page|contains|100%25",
			[]database.DimensionFilter{
				{Dimension: "page", Operator: "contains", Values: []string{"100%"}},
			},
		},
		{
			"v2 value that is literally an escape sequence",
			"v2:page|is|%252C",
			[]database.DimensionFilter{
				{Dimension: "page", Operator: "is", Values: []string{"%2C"}},
			},
		},
		{
			"v2 multi-value with one escaped value",
			"v2:country|is|US;a%3Bb",
			[]database.DimensionFilter{
				{Dimension: "country", Operator: "is", Values: []string{"US", "a;b"}},
			},
		},
		{
			"legacy plain filters unchanged",
			"browser|is|Chrome,country|is|US;GB",
			[]database.DimensionFilter{
				{Dimension: "browser", Operator: "is", Values: []string{"Chrome"}},
				{Dimension: "country", Operator: "is", Values: []string{"US", "GB"}},
			},
		},
		{
			"legacy value containing escape-like sequences stays verbatim",
			"page|is|/search?q=a%2Cb",
			[]database.DimensionFilter{
				{Dimension: "page", Operator: "is", Values: []string{"/search?q=a%2Cb"}},
			},
		},
		{
			"legacy value with literal %25 and %7C stays verbatim",
			"page|contains|/promo%25off;/p%7Cq",
			[]database.DimensionFilter{
				{Dimension: "page", Operator: "contains", Values: []string{"/promo%25off", "/p%7Cq"}},
			},
		},
		{
			"legacy url-encoded page path passes through",
			"page|contains|/caf%C3%A9",
			[]database.DimensionFilter{
				{Dimension: "page", Operator: "contains", Values: []string{"/caf%C3%A9"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// * Transport-encode exactly like the frontend's URLSearchParams;
			// * gin decodes this outer layer before ParseFilters sees the param.
			q := url.Values{}
			q.Set("filters", tc.param)

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/?"+q.Encode(), nil)
			markSiteMember(c, true) // parser behaviour is the member/authenticated path

			got, ok := ParseFilters(c)
			if !ok {
				t.Fatalf("ParseFilters rejected %q: %s", tc.param, w.Body.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseFilters(%q) = %+v, want %+v", tc.param, got, tc.want)
			}
		})
	}
}

func TestParseFilters_MalformedStill400s(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, param := range []string{"badformat", "page|bogus_op|/x", "nosuchdim|is|x", "page|is|", "v2:badformat", "v2:nosuchdim|is|x"} {
		q := url.Values{}
		q.Set("filters", param)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/?"+q.Encode(), nil)
		markSiteMember(c, true) // reach the malformed-parse path, not the public-surface refusal

		if _, ok := ParseFilters(c); ok {
			t.Errorf("ParseFilters(%q) accepted, want 400", param)
		}
		if w.Code != http.StatusBadRequest {
			t.Errorf("ParseFilters(%q) wrote %d, want 400", param, w.Code)
		}
	}
}

// f64p builds a *float64 literal for the nullable Stats averages (F11).
func f64p(v float64) *float64 { return &v }
