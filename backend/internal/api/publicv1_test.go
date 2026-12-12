package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

func filterContext(t *testing.T, query string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/?"+query, nil)
	return c, rec
}

// * The public filter syntax is repeated parameters, not a comma-joined list,
// * because these values are real page paths and referrers — they contain
// * commas, pipes and percent signs routinely. A joined list would need an
// * escaping scheme, which is precisely the trap the internal DSL fell into and
// * had to grow a "v2:" prefix to climb out of.
func TestParsePublicFilters(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		want    []database.DimensionFilter
		wantErr string
	}{
		{
			name:  "absent",
			query: "",
			want:  nil,
		},
		{
			name:  "single equality",
			query: "filter=country==BE",
			want:  []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
		},
		{
			name:  "negation",
			query: "filter=browser!=Firefox",
			want:  []database.DimensionFilter{{Dimension: "browser", Operator: "is_not", Values: []string{"Firefox"}}},
		},
		{
			// * The value is a page path carrying a query string with a comma
			// * in it — the exact input a comma-joined syntax would split down
			// * the middle and then fail to match against the stored path.
			name:  "value containing a comma survives intact",
			query: "filter=page%3D%3D%2Fsearch%3Fq%3Da%2Cb",
			want:  []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/search?q=a,b"}}},
		},
		{
			name:  "repeating a dimension ORs its values",
			query: "filter=country==BE&filter=country==NL",
			want:  []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE", "NL"}}},
		},
		{
			name:  "two dimensions is the documented maximum",
			query: "filter=country==BE&filter=browser==Firefox",
			want: []database.DimensionFilter{
				{Dimension: "country", Operator: "is", Values: []string{"BE"}},
				{Dimension: "browser", Operator: "is", Values: []string{"Firefox"}},
			},
		},
		{
			name:    "three dimensions is refused",
			query:   "filter=city==Bruges&filter=browser==Firefox&filter=screen_resolution==3440x1440",
			wantErr: "too_many_filter_dimensions",
		},
		{
			// * Many values on ONE dimension broadens a query rather than
			// * narrowing it, so the cap must count dimensions and not
			// * parameters. Getting this backwards would refuse safe queries
			// * and permit the dangerous ones.
			name:  "many values on one dimension are not capped",
			query: "filter=country==BE&filter=country==NL&filter=country==DE&filter=country==FR",
			want:  []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE", "NL", "DE", "FR"}}},
		},
		{
			name:    "unknown dimension",
			query:   "filter=planet==Earth",
			wantErr: "unknown_filter_dimension",
		},
		{
			// * event_name is a valid INTERNAL dimension, and the pageview
			// * handlers strip it before querying. Accepting it here would
			// * silently do nothing, which is a worse answer than refusing.
			name:    "internal-only dimension is not public",
			query:   "filter=event_name==signup",
			wantErr: "unknown_filter_dimension",
		},
		{
			name:    "missing operator",
			query:   "filter=country",
			wantErr: "invalid_filter",
		},
		{
			name:    "empty value",
			query:   "filter=country==",
			wantErr: "empty_filter_value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := filterContext(t, tt.query)
			got, ok := ParsePublicFilters(c)

			if tt.wantErr != "" {
				if ok {
					t.Fatalf("expected refusal with code %q, got filters %+v", tt.wantErr, got)
				}
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status = %d, want 400", rec.Code)
				}
				if !strings.Contains(rec.Body.String(), tt.wantErr) {
					t.Errorf("body %s does not carry code %q", rec.Body.String(), tt.wantErr)
				}
				return
			}

			if !ok {
				t.Fatalf("unexpected refusal: %s", rec.Body.String())
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %d filters %+v, want %d %+v", len(got), got, len(tt.want), tt.want)
			}
			for i := range got {
				if got[i].Dimension != tt.want[i].Dimension || got[i].Operator != tt.want[i].Operator {
					t.Errorf("filter %d = %s %s, want %s %s", i,
						got[i].Dimension, got[i].Operator, tt.want[i].Dimension, tt.want[i].Operator)
				}
				if strings.Join(got[i].Values, "|") != strings.Join(tt.want[i].Values, "|") {
					t.Errorf("filter %d values = %v, want %v", i, got[i].Values, tt.want[i].Values)
				}
			}
		})
	}
}

// * Every size is published, filtered or not (D8, 21-10-2026: the five-visitor floor that
// * withheld a filtered slice under five, every metric and a true zero too, is gone). A one-visitor
// * slice and an empty one now answer differently, which is the point: the numbers are accurate.
// *
// * MUTATION CHECK: withhold any metric below five again and the 1- and 4-visitor cases go red; turn
// * a zero into a null and the zero case does.
func TestMapPublicStatsPublishesEverySize(t *testing.T) {
	for _, stats := range []database.Stats{
		{Visitors: 1, Pageviews: 7, BounceRate: f64p(100)},
		{Visitors: 4, Pageviews: 40, BounceRate: f64p(25)},
		{Visitors: 5, Pageviews: 40, BounceRate: f64p(20)},
		{Visitors: 0, Pageviews: 0},
	} {
		got := MapPublicStats(stats)
		if got.Visitors == nil || *got.Visitors != stats.Visitors {
			t.Errorf("visitors = %v, want %d", got.Visitors, stats.Visitors)
		}
		if got.Pageviews == nil || *got.Pageviews != stats.Pageviews {
			t.Errorf("pageviews = %v, want %d", got.Pageviews, stats.Pageviews)
		}
		want := 0.0
		if stats.BounceRate != nil {
			want = *stats.BounceRate
		}
		if got.BounceRate == nil || *got.BounceRate != want {
			t.Errorf("%d visitors: bounce_rate = %v, want %v", stats.Visitors, got.BounceRate, want)
		}
	}
}

// costForRoute prices a request the way production does: by registering the
// route template on a real gin engine and letting the router populate
// FullPath.
//
// Constructing the context by hand would not do — gin's fullPath is unexported
// and only the router sets it. Going through the router is also what proves the
// assumption the whole dispatch rests on: that gin resolves the route BEFORE
// running the middleware chain, so a cost function bound at group construction
// can still tell which handler it is about to price.
func costForRoute(t *testing.T, template, query string) int64 {
	t.Helper()
	gin.SetMode(gin.TestMode)

	const siteID = "11111111-1111-1111-1111-111111111111"
	url := strings.ReplaceAll(template, ":id", siteID)
	if query != "" {
		url += "?" + query
	}

	var units int64
	var seen string
	r := gin.New()
	r.Use(func(c *gin.Context) {
		seen = c.FullPath()
		units = PublicV1QuotaCost(c).Units()
		c.Next()
	})
	r.GET(template, func(c *gin.Context) { c.Status(http.StatusOK) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, url, nil))

	if seen != template {
		t.Fatalf("FullPath was %q inside middleware, want %q — the cost dispatch depends on the route being resolved first", seen, template)
	}
	return units
}

// * The quota middleware binds ONE cost function for the whole group at
// * construction, so every route's price is dispatched by template here. A
// * route added without a case falls to the default — and the default must be
// * the most expensive shape on the surface, not the cheapest. An unmetered
// * endpoint on a credential-based bulk-read API is invisible until it arrives
// * as a bill or an outage.
func TestPublicV1QuotaCostDefaultsToTheMostExpensiveShape(t *testing.T) {
	export := costForRoute(t, "/api/public/v1/sites/:id/export/daily", "")
	unknown := costForRoute(t, "/api/public/v1/sites/:id/not/yet/costed", "")

	if unknown != export {
		t.Errorf("an unpriced route cost %d units against the export shape's %d; the default must be the most expensive, so a forgotten route is over-charged and noticed rather than served free",
			unknown, export)
	}
	if unknown <= 1 {
		t.Errorf("the default price is %d units — effectively free, which is what the default exists to prevent", unknown)
	}
}

// * The cheap shapes. None of these touches the events table: /me is served
// * from the record the auth middleware already loaded, /sites is one indexed
// * read, /realtime is a Redis window with no date range to scale by.
func TestPublicV1QuotaCostCheapRoutes(t *testing.T) {
	for _, route := range []string{
		"/api/public/v1/me",
		"/api/public/v1/sites",
		"/api/public/v1/sites/:id/realtime",
	} {
		if got := costForRoute(t, route, ""); got != 1 {
			t.Errorf("%s priced at %d units, want 1", route, got)
		}
	}
}

// * The published figure. The help centre tells customers a one-week export
// * costs 20 units, so the arithmetic behind that sentence is a contract too.
func TestExportQuotaCostMatchesPublishedFigure(t *testing.T) {
	if got := costForRoute(t, "/api/public/v1/sites/:id/export/daily", "from=2026-08-01&to=2026-08-07"); got != 20 {
		t.Errorf("a one-week export cost %d units; the documentation says 20", got)
	}
}

// * PULSE-33: a filtered pages export is priced by the filter it ACTUALLY
// * carries. The pricer used to read the legacy `filters` parameter — which the
// * pages export refuses with a 400 — so every real filtered export was charged
// * as unfiltered with no dimensions, at least ×5 under the published formula.
func TestExportQuotaCostPricesTheFilterItCarries(t *testing.T) {
	const pages = "/api/public/v1/sites/:id/export/pages"
	const week = "from=2026-08-01&to=2026-08-07" // 7 days inclusive = 1 week

	tests := []struct {
		name  string
		route string
		query string
		want  int64
	}{
		// * ceil(7/7)=1 × (1+0) × 20.
		{"unfiltered pages export", pages, week, 20},
		// * 1 × (1+1) × 20 × 5.
		{"one filter", pages, week + "&filter=country==BE", 200},
		// * 1 × (1+2) × 20 × 5.
		{"two dimensions", pages, week + "&filter=country==BE&filter=browser!=Firefox", 300},
		// * Dimensions are counted DISTINCT, as on /stats: two values of one
		// * dimension are one dimension, but the query is still filtered.
		{"one dimension twice", pages, week + "&filter=country==BE&filter=country!=DE", 200},
		// * The legacy syntax is refused by the handler; it must not be what
		// * prices the call, in either direction.
		{"legacy filters= does not price", pages, week + "&filters=v2:country==BE", 20},
		// * The daily export ignores filter= entirely (it reads the whole site),
		// * so it is never charged the filtered multiplier.
		{"daily export ignores filters", "/api/public/v1/sites/:id/export/daily", week + "&filter=country==BE", 20},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := costForRoute(t, tt.route, tt.query); got != tt.want {
				t.Errorf("cost = %d units, want %d", got, tt.want)
			}
		})
	}
}

// * Both exports require from/to and INCLUDE the `to` day, so the pricer counts
// * inclusively too. Counting to−from priced a one-day export (from=to) as the
// * 30-day fallback and under-priced any range one day past a whole week.
func TestExportQuotaCostCountsTheToDay(t *testing.T) {
	const daily = "/api/public/v1/sites/:id/export/daily"

	tests := []struct {
		name  string
		query string
		want  int64
	}{
		{"one day", "from=2026-08-01&to=2026-08-01", 20},        // 1 week
		{"exactly a week", "from=2026-08-01&to=2026-08-07", 20}, // 1 week
		{"eight days", "from=2026-08-01&to=2026-08-08", 40},     // 2 weeks
		{"thirty days", "from=2026-08-01&to=2026-08-30", 100},   // ceil(30/7)=5
		// * A range the handler will refuse falls back to the 30-day price.
		{"missing to", "from=2026-08-01", 100},
		{"inverted", "from=2026-08-07&to=2026-08-01", 100},
		{"unparseable", "from=yesterday&to=today", 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := costForRoute(t, daily, tt.query); got != tt.want {
				t.Errorf("cost = %d units, want %d", got, tt.want)
			}
		})
	}
}

// * Pricing runs before validation, so it must err upward. A caller who can
// * make the range unparseable must not thereby make the request cheap —
// * otherwise the cheapest way to ask for a year is to ask for it wrongly.
func TestStatsQuotaCostErrsUpward(t *testing.T) {
	// * ceil(366/7) = 53 weeks × (1 + 0 dimensions) × aggregate weight 1.
	const yearUnfiltered = 53

	tests := []struct {
		name  string
		query string
		want  int64
	}{
		{"one week unfiltered", "period=7d", 1},
		{"a year unfiltered", "period=year", yearUnfiltered},
		{"one week, one filter", "period=7d&filter=country==BE", 10},
		{"one week, two filters", "period=7d&filter=country==BE&filter=browser==Firefox", 15},

		// * Absent is not malformed. No range at all is the documented default
		// * (defaultPublicPeriod), which the handler resolves and echoes back,
		// * so pricing it as a year would over-charge the most ordinary call on
		// * the surface. Everything genuinely unanswerable still errs upward.
		{"no range at all is the default, not the maximum", "", 1},

		{"half a range", "from=2026-08-01", yearUnfiltered},
		{"unparseable range", "from=yesterday&to=tomorrow", yearUnfiltered},
		{"unknown period", "period=decade", yearUnfiltered},
		{"inverted range", "from=2026-08-07&to=2026-08-01", yearUnfiltered},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := costForRoute(t, "/api/public/v1/sites/:id/stats", tt.query); got != tt.want {
				t.Errorf("cost = %d units, want %d", got, tt.want)
			}
		})
	}
}
