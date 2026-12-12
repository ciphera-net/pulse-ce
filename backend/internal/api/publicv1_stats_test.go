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
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
)

// noImports answers a store double's imported-history scope: a site with no import, which is what
// every mocked store here describes. Embedded, so a double satisfies the M4 store interfaces
// without each one restating it.
type noImports struct{}

func (noImports) LoadImportScope(_ context.Context, site *database.Site) (*database.ImportScope, error) {
	return &database.ImportScope{SiteID: site.ID, Timezone: site.Timezone}, nil
}

func (noImports) DimensionProvenance(_ context.Context, scope *database.ImportScope, _ string, start, end time.Time, filtered bool) (database.ImportedProvenance, error) {
	return scope.Provenance(start, end, filtered), nil
}

type mockStatsStore struct {
	noImports
	site          *database.Site
	stats         *database.Stats
	err           error
	filteredCalls int
	plainCalls    int
	gotStart      time.Time
	gotEnd        time.Time
}

func (m *mockStatsStore) GetSiteByID(_ context.Context, _ string) (*database.Site, error) {
	return m.site, nil
}

func (m *mockStatsStore) GetStatsForDateRange(_ context.Context, _ string, start, end time.Time, _ string) (*database.Stats, error) {
	m.plainCalls++
	m.gotStart, m.gotEnd = start, end
	return m.stats, m.err
}

func (m *mockStatsStore) GetFilteredStatsForDateRange(_ context.Context, _ string, start, end time.Time, _ []database.DimensionFilter) (*database.Stats, error) {
	m.filteredCalls++
	m.gotStart, m.gotEnd = start, end
	return m.stats, m.err
}

type mockRealtime struct {
	count    int
	countErr error
	pages    []realtime.PageVisitors
	pagesErr error
	gotLimit int
}

func (m *mockRealtime) GetActiveVisitorsCount(context.Context, string) (int, error) {
	return m.count, m.countErr
}
func (m *mockRealtime) GetActiveVisitorsByPage(_ context.Context, _ string, limit int) ([]realtime.PageVisitors, error) {
	m.gotLimit = limit
	return m.pages, m.pagesErr
}

func brusselsSite() *database.Site {
	org := testOrgA
	return &database.Site{ID: testSiteA, OrganizationID: &org, Timezone: "Europe/Brussels", Slug: "granted"}
}

func statsRouter(store PublicStatsStore, key *database.APIKey) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: key}))
	g.GET("/sites/:id/stats", APIKeyStatsHandler(store))
	return r
}

func realtimeRouter(db SiteAccessStore, tracker RealtimeReader, key *database.APIKey) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: key}))
	g.GET("/sites/:id/realtime", APIKeyRealtimeHandler(db, tracker))
	return r
}

func statsPath(query string) string {
	p := "/api/public/v1/sites/" + testSiteA + "/stats"
	if query != "" {
		p += "?" + query
	}
	return p
}

// * The range must be resolved on the server, in the SITE's timezone, and
// * echoed. A client resolving "the last 7 days" locally would use its own
// * timezone and silently disagree with the dashboard — the same query
// * returning different numbers depending on where it ran, with nothing in the
// * response to reveal it.
func TestStatsResolvesPeriodServerSideAndEchoesIt(t *testing.T) {
	store := &mockStatsStore{site: brusselsSite(), stats: &database.Stats{Visitors: 1284, Pageviews: 3401}}

	rec := callAuthed(t, statsRouter(store, liveKey()), statsPath("period=7d"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var env publicv1.StatsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if env.Meta.Range == nil {
		t.Fatal("meta.range absent; a caller cannot print what it actually asked for")
	}
	if env.Meta.Range.Timezone != "Europe/Brussels" {
		t.Errorf("range resolved in %q, want the site's Europe/Brussels", env.Meta.Range.Timezone)
	}
	if env.Meta.Range.Period != "7d" {
		t.Errorf("range.period = %q, want the period echoed back", env.Meta.Range.Period)
	}
	if env.Meta.Range.From == "" || env.Meta.Range.To == "" {
		t.Errorf("range dates missing: %+v", env.Meta.Range)
	}

	// * Seven days inclusive: today plus the six before it, which is what
	// * ResolvePeriod produces and what the dashboard shows for the same input.
	from, _ := time.Parse("2006-01-02", env.Meta.Range.From)
	to, _ := time.Parse("2006-01-02", env.Meta.Range.To)
	if days := int(to.Sub(from).Hours()/24) + 1; days != 7 {
		t.Errorf("7d resolved to %d days (%s..%s)", days, env.Meta.Range.From, env.Meta.Range.To)
	}

	if env.Data.Visitors == nil || *env.Data.Visitors != 1284 {
		t.Errorf("visitors = %v, want 1284", env.Data.Visitors)
	}
	if store.filteredCalls != 0 {
		t.Errorf("an unfiltered request used the filtered query path")
	}
}

// * No range at all is the most ordinary call on the surface. It gets the
// * documented default rather than an error — and the response still says
// * exactly which days it covered, so the default is never silent.
func TestStatsDefaultsToADocumentedPeriod(t *testing.T) {
	store := &mockStatsStore{site: brusselsSite(), stats: &database.Stats{Visitors: 10}}
	rec := callAuthed(t, statsRouter(store, liveKey()), statsPath(""))

	var env publicv1.StatsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Meta.Range == nil || env.Meta.Range.Period != defaultPublicPeriod {
		t.Errorf("no-range request did not report its default: %+v", env.Meta.Range)
	}
}

func TestStatsRangeValidation(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		wantCode string
	}{
		{"unknown period", "period=decade", "unknown_period"},
		{"dashboard-only period is not public", "period=today", "unknown_period"},
		{"period and dates together", "period=7d&from=2026-08-01&to=2026-08-07", "conflicting_range"},
		{"half a range", "from=2026-08-01", "invalid_date_range"},
		{"inverted range", "from=2026-08-07&to=2026-08-01", "invalid_date_range"},
		{"over the cap", "from=2024-01-01&to=2026-08-07", "invalid_date_range"},
		{"malformed date", "from=01-08-2026&to=07-08-2026", "invalid_date_range"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &mockStatsStore{site: brusselsSite(), stats: &database.Stats{}}
			rec := callAuthed(t, statsRouter(store, liveKey()), statsPath(tt.query))

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.wantCode) {
				t.Errorf("body %s does not carry code %q", rec.Body.String(), tt.wantCode)
			}
			if store.plainCalls+store.filteredCalls != 0 {
				t.Errorf("a rejected request still ran a query")
			}
		})
	}
}

// * A filtered slice of one visitor is published like any other (D8, 21-10-2026: the
// * five-visitor floor that withheld every metric of a small filtered slice is gone), and so
// * is an EMPTY filtered slice: its zeros are real, where the floor withheld a true zero too.
// * meta.suppressed stays on the wire, false, and min_cell_size is omitted, as /breakdown has
// * always done.
// *
// * MUTATION CHECK: withhold a filtered slice under five in the handler again, or only an empty
// * one, and that case's counts come back null with suppressed true.
func TestStatsFilteredSmallSliceIsPublished(t *testing.T) {
	tests := []struct {
		name  string
		stats database.Stats
		want  []string
	}{
		{"one visitor", database.Stats{Visitors: 1, Pageviews: 7, BounceRate: f64p(100)},
			[]string{`"visitors":1`, `"pageviews":7`, `"bounce_rate":100`, `"suppressed":false`}},
		{"no visitor", database.Stats{},
			[]string{`"visitors":0`, `"pageviews":0`, `"bounce_rate":0`, `"suppressed":false`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stats := tt.stats
			store := &mockStatsStore{site: brusselsSite(), stats: &stats}

			rec := callAuthed(t, statsRouter(store, liveKey()),
				statsPath("period=30d&filter=city==Bruges&filter=screen_resolution==3440x1440"))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
			}

			body := rec.Body.String()
			for _, want := range tt.want {
				if !strings.Contains(body, want) {
					t.Errorf("want %s in %s", want, body)
				}
			}
			if strings.Contains(body, "min_cell_size") {
				t.Errorf("min_cell_size is omitted now that nothing is withheld: %s", body)
			}

			var env publicv1.StatsEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if env.Meta.Suppressed {
				t.Error("meta.suppressed is true; nothing is withheld any more")
			}
			if env.Data.Visitors == nil || *env.Data.Visitors != tt.stats.Visitors {
				t.Errorf("data.visitors = %v, want %d", env.Data.Visitors, tt.stats.Visitors)
			}
			if env.Meta.Range == nil {
				t.Error("the response has to say what range it covered")
			}
			if store.filteredCalls != 1 {
				t.Errorf("filtered query path used %d times, want 1", store.filteredCalls)
			}
		})
	}
}

// * A store that answers nothing and no error has broken its contract. That is a 500, never a
// * body of nulls, which a client would read as numbers nobody measured.
func TestStatsWithNoResultFromTheStoreFailsVisibly(t *testing.T) {
	rec := callAuthed(t, statsRouter(&mockStatsStore{site: brusselsSite()}, liveKey()), statsPath("period=30d"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "stats_query_failed") {
		t.Errorf("body = %s", rec.Body.String())
	}
}

// * An unfiltered whole-site total is published however small, as it was even while the
// * five-visitor floor withheld filtered slices (until 21-10-2026, D8): one number describing
// * an entire site is a population, not a person.
func TestStatsUnfilteredIsNeverWithheld(t *testing.T) {
	store := &mockStatsStore{site: brusselsSite(), stats: &database.Stats{Visitors: 1, Pageviews: 1}}
	rec := callAuthed(t, statsRouter(store, liveKey()), statsPath("period=7d"))

	var env publicv1.StatsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Meta.Suppressed {
		t.Error("an unfiltered whole-site total was withheld")
	}
	if env.Data.Visitors == nil || *env.Data.Visitors != 1 {
		t.Errorf("visitors = %v, want 1", env.Data.Visitors)
	}
}

// * Cross-tenant and out-of-scope both return 404, never 403. A 403 confirms
// * the site exists, which is an answer the API must not give about a site the
// * caller cannot read.
func TestStatsOutOfScopeSiteIs404(t *testing.T) {
	otherOrg := testOrgB
	cases := map[string]*database.Site{
		"site belongs to another tenant": {ID: testSiteA, OrganizationID: &otherOrg, Timezone: "UTC"},
		"site does not exist":            nil,
	}

	for name, site := range cases {
		t.Run(name, func(t *testing.T) {
			store := &mockStatsStore{site: site, stats: &database.Stats{}}
			rec := callAuthed(t, statsRouter(store, liveKey()), statsPath("period=7d"))

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "forbidden") {
				t.Errorf("response hinted the site exists: %s", rec.Body.String())
			}
		})
	}
}

// * A key scoped to one site must not reach another, even inside its own
// * organization. This is the assertion that fails silently if the handler is
// * ever switched to verifySiteAccess, which authorizes on organizationID.
func TestStatsSiteOutsideKeyScopeIs404(t *testing.T) {
	org := testOrgA
	store := &mockStatsStore{
		site:  &database.Site{ID: testSiteB, OrganizationID: &org, Timezone: "UTC"},
		stats: &database.Stats{},
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: liveKey()})) // scoped to testSiteA
	g.GET("/sites/:id/stats", APIKeyStatsHandler(store))

	rec := callAuthed(t, r, "/api/public/v1/sites/"+testSiteB+"/stats?period=7d")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for a site outside the key's scope; body %s", rec.Code, rec.Body.String())
	}
	if store.plainCalls+store.filteredCalls != 0 {
		t.Errorf("an out-of-scope request still ran a stats query")
	}
}

func TestStatsSurfacesQueryFailure(t *testing.T) {
	store := &mockStatsStore{site: brusselsSite(), err: errors.New("boom")}
	rec := callAuthed(t, statsRouter(store, liveKey()), statsPath("period=7d"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"type":"server_error"`) {
		t.Errorf("error body %s does not use the documented shape", rec.Body.String())
	}
}

func realtimePath(query string) string {
	p := "/api/public/v1/sites/" + testSiteA + "/realtime"
	if query != "" {
		p += "?" + query
	}
	return p
}

// * Realtime accepts no filters, permanently. A filtered five-minute window is
// * the shortest path from "aggregates only" to describing one person's current
// * session. Refused loudly rather than ignored: a silently dropped filter has
// * the caller believing a number that answers a different question.
func TestRealtimeRefusesFilters(t *testing.T) {
	tracker := &mockRealtime{count: 42}
	rec := callAuthed(t,
		realtimeRouter(&mockStatsStore{site: brusselsSite()}, tracker, liveKey()),
		realtimePath("filter=country==BE"))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "filters_not_supported_on_realtime") {
		t.Errorf("body %s does not carry the documented code", rec.Body.String())
	}
	if tracker.gotLimit != 0 {
		t.Error("a refused request still queried the tracker")
	}
}

// * Every page is listed with its count, however small (D8, 21-10-2026: the five-visitor floor
// * on top paths is gone). meta stays, with suppressed false and no suppressed_rows or
// * suppressed_total.
// *
// * MUTATION CHECK: drop paths under five again and the 1- and 2-visitor pages go missing.
func TestRealtimeListsEveryPath(t *testing.T) {
	tracker := &mockRealtime{
		count: 3,
		pages: []realtime.PageVisitors{
			{Path: "/", Visitors: 9},
			{Path: "/checkout/confirm", Visitors: 1},
			{Path: "/account", Visitors: 2},
		},
	}

	rec := callAuthed(t,
		realtimeRouter(&mockStatsStore{site: brusselsSite()}, tracker, liveKey()),
		realtimePath(""))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var env publicv1.RealtimeEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if env.Data.Visitors != 3 {
		t.Errorf("visitors = %d, want the site total 3", env.Data.Visitors)
	}
	if len(env.Data.TopPaths) != 3 || env.Data.TopPaths[1].Path != "/checkout/confirm" || env.Data.TopPaths[1].Visitors != 1 {
		t.Fatalf("top_paths = %+v, want every page with its count", env.Data.TopPaths)
	}
	if env.Meta.Suppressed || env.Meta.SuppressedRows != nil || env.Meta.SuppressedTotal != nil {
		t.Errorf("meta = %+v, want nothing withheld", env.Meta)
	}
}

// * Empty is an array, and a site with no page in the window still reports its headline
// * number. Returning null would make a client that ranges over the list fail on the
// * quietest sites.
func TestRealtimeEmptyPathsSerializeAsArray(t *testing.T) {
	tracker := &mockRealtime{count: 2}
	rec := callAuthed(t,
		realtimeRouter(&mockStatsStore{site: brusselsSite()}, tracker, liveKey()),
		realtimePath(""))

	if got := rec.Body.String(); !strings.Contains(got, `"top_paths":[]`) {
		t.Errorf("an empty breakdown serialized as %s, want top_paths:[]", got)
	}
	if !strings.Contains(rec.Body.String(), `"visitors":2`) {
		t.Errorf("the headline count must survive an empty breakdown: %s", rec.Body.String())
	}
}

// * No reader means there is no answer. Returning zero would be a wrong one,
// * and the engineering rule is that a visible failure beats invented data.
// * (The typed-nil hazard of a nil *realtime.Tracker now sits in NewLivePresence,
// * pinned by TestNewLivePresenceWithoutRedisHasNoFallback.)
func TestRealtimeWithoutATrackerFailsVisibly(t *testing.T) {
	rec := callAuthed(t,
		realtimeRouter(&mockStatsStore{site: brusselsSite()}, nil, liveKey()),
		realtimePath(""))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 rather than an invented zero; body %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"visitors":0`) {
		t.Errorf("reported a fabricated count: %s", rec.Body.String())
	}
}

// * The count is the headline and it succeeded. Failing the whole response
// * because the breakdown did would be worse than returning the number with an
// * honestly empty list.
func TestRealtimeSurvivesABreakdownFailure(t *testing.T) {
	tracker := &mockRealtime{count: 7, pagesErr: errors.New("redis scan failed")}
	rec := callAuthed(t,
		realtimeRouter(&mockStatsStore{site: brusselsSite()}, tracker, liveKey()),
		realtimePath(""))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var env publicv1.RealtimeEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Data.Visitors != 7 {
		t.Errorf("visitors = %d, want 7", env.Data.Visitors)
	}
}

func TestRealtimeOutOfScopeSiteIs404(t *testing.T) {
	otherOrg := testOrgB
	store := &mockStatsStore{site: &database.Site{ID: testSiteA, OrganizationID: &otherOrg}}
	tracker := &mockRealtime{count: 99}

	rec := callAuthed(t, realtimeRouter(store, tracker, liveKey()), realtimePath(""))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body %s", rec.Code, rec.Body.String())
	}
	if tracker.gotLimit != 0 {
		t.Error("an out-of-scope request still read the tracker")
	}
}

// * Two of eleven live sites store an empty timezone — the settings form
// * accepts it and it means "unset". Every read path already treats that as
// * UTC, but the public contract published the empty string: measured against
// * production on 07-08-2026, /stats returned meta.range.timezone: "".
// *
// * An empty string is not an IANA name. A caller cannot reproduce the range it
// * was just handed, and a client mapping the field onto a timezone type gets an
// * error instead of a value — so the response was unusable in exactly the way
// * the echo exists to prevent.
func TestStatsReportsTheTimezoneItActuallyUsed(t *testing.T) {
	org := testOrgA
	store := &mockStatsStore{
		site:  &database.Site{ID: testSiteA, OrganizationID: &org, Timezone: ""},
		stats: &database.Stats{Visitors: 72, Pageviews: 91},
	}

	rec := callAuthed(t, statsRouter(store, liveKey()), statsPath("period=7d"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}

	var env publicv1.StatsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Meta.Range == nil {
		t.Fatal("meta.range absent")
	}
	if env.Meta.Range.Timezone != "UTC" {
		t.Errorf("meta.range.timezone = %q, want UTC — the empty string is not a zone a caller can resolve", env.Meta.Range.Timezone)
	}
	if _, err := time.LoadLocation(env.Meta.Range.Timezone); err != nil {
		t.Errorf("meta.range.timezone %q does not load as a location: %v", env.Meta.Range.Timezone, err)
	}
}

// * A site that HAS a timezone must still report its own — the fallback must
// * not become the answer for everyone.
func TestStatsKeepsAConfiguredTimezone(t *testing.T) {
	store := &mockStatsStore{site: brusselsSite(), stats: &database.Stats{Visitors: 10}}
	rec := callAuthed(t, statsRouter(store, liveKey()), statsPath("period=7d"))

	var env publicv1.StatsEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Meta.Range.Timezone != "Europe/Brussels" {
		t.Errorf("meta.range.timezone = %q, want Europe/Brussels", env.Meta.Range.Timezone)
	}
}

func TestEffectiveSiteTimezone(t *testing.T) {
	tests := map[string]struct{ in, want string }{
		"unset": {"", "UTC"},
		"set":   {"Europe/Brussels", "Europe/Brussels"},
		"utc":   {"UTC", "UTC"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := EffectiveSiteTimezone(&database.Site{Timezone: tt.in}); got != tt.want {
				t.Errorf("EffectiveSiteTimezone(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
	// * A nil site is a caller bug, but returning "" from a helper whose whole
	// * purpose is never to return "" would put the empty string right back on
	// * the contract.
	if got := EffectiveSiteTimezone(nil); got != "UTC" {
		t.Errorf("EffectiveSiteTimezone(nil) = %q, want UTC", got)
	}
}
