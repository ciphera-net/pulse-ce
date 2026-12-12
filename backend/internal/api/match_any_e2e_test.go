package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// "Match any" end to end (design: an internal note, section 7): real HTTP
// requests through the real handlers, ClickHouse answering, on rows only ClickHouse holds. Two filters, "Page is
// /pricing" and "Device is mobile", each fit two visitors and share one: Match all keeps one, Match any keeps three
// (two plus two less the one both hold), for the visitors and the pageviews alike. The dashboard's Redis and
// shared-build keys keep the two modes apart, and a route still on ParseFilters answers one 400.
// ══════════════════════════════════════════════════════════════════════════════════════════════

func maE2EInsert(t *testing.T, siteID string, day time.Time) {
	t.Helper()
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	rows := []struct {
		session, device, path string
		at                    time.Time
	}{
		// S1 desktop: /home, /pricing. S2 mobile: /blog. S3 mobile: /pricing. S4 desktop: /blog. S5 tablet: /home.
		{"S1", "desktop", "/home", at(9, 0)}, {"S1", "desktop", "/pricing", at(9, 4)},
		{"S2", "mobile", "/blog", at(10, 0)},
		{"S3", "mobile", "/pricing", at(11, 0)},
		{"S4", "desktop", "/blog", at(12, 0)},
		{"S5", "tablet", "/home", at(13, 0)},
	}
	for _, r := range rows {
		session := r.session + "-" + siteID
		if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events
			(id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, created_at, excluded, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), siteID, session, session, "pageview", r.path, r.device, r.at, r.at, false, uint64(1), uint8(0)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if err := precut.StampAhead(context.Background(), ch, 0); err != nil {
		t.Fatalf("watermark: %v", err)
	}
}

func TestMatchAnyReachesTheDashboardReadsOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	maE2EInsert(t, siteID, day)
	ecE2EInstallRouter(t, cc)
	dashboardCache, _, _ := newWarmerDeps(t)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	r.GET("/sites/:id/stats", GetStatsHandler(db))
	r.GET("/sites/:id/daily", GetDailyStatsHandler(db))
	r.GET("/sites/:id/pages", GetTopPagesHandler(db))
	r.GET("/sites/:id/pages-table", GetPagesTableHandler(db))
	// Every list a card of the dashboard reads on its own (its full list, and its list in realtime).
	lists := map[string]gin.HandlerFunc{
		"/referrers": GetTopReferrersHandler(db), "/channels": GetChannelsHandler(db), "/countries": GetCountriesHandler(db),
		"/cities": GetCitiesHandler(db), "/regions": GetRegionsHandler(db), "/languages": GetLanguagesHandler(db),
		"/timezones": GetTimezonesHandler(db), "/browsers": GetBrowsersHandler(db), "/os": GetOSHandler(db),
		"/devices": GetDevicesHandler(db), "/screen-resolutions": GetScreenResolutionsHandler(db),
		"/entry-pages": GetEntryPagesHandler(db), "/exit-pages": GetExitPagesHandler(db),
		"/campaigns": GetCampaignsHandler(db), "/goals/stats": GetGoalStatsHandler(db),
	}
	for path, handler := range lists {
		r.GET("/sites/:id"+path, handler)
	}

	get := func(path, filters string) (int, map[string]json.RawMessage, string) {
		t.Helper()
		target := "/sites/" + siteID + path + "?start_date=2026-11-10&end_date=2026-11-10&limit=50&interval=hour"
		if filters != "" {
			target += "&filters=" + url.QueryEscape(filters)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		var body map[string]json.RawMessage
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body, w.Body.String()
	}
	type headline struct{ Visitors, Pageviews, Visits int }
	dashboard := func(filters string) (headline, map[string]int) {
		t.Helper()
		code, body, raw := get("/dashboard", filters)
		if code != http.StatusOK {
			t.Fatalf("dashboard %q: %d %s", filters, code, raw)
		}
		var h headline
		var pages []struct {
			Path     string
			Visitors int
		}
		_ = json.Unmarshal(body["stats"], &h)
		_ = json.Unmarshal(body["top_pages"], &pages)
		byPath := map[string]int{}
		for _, p := range pages {
			byPath[p.Path] = p.Visitors
		}
		return h, byPath
	}
	stats := func(filters string) headline {
		t.Helper()
		code, body, raw := get("/stats", filters)
		if code != http.StatusOK {
			t.Fatalf("stats %q: %d %s", filters, code, raw)
		}
		var h headline
		inner := body["stats"]
		if inner == nil {
			inner, _ = json.Marshal(body)
		}
		_ = json.Unmarshal(inner, &h)
		return h
	}

	const pricing, mobile = "page|is|/pricing", "device|is|mobile"
	all, any := "v2:"+pricing+","+mobile, "any:v2:"+pricing+","+mobile

	// All first, so a key that ignored the mode would serve its numbers to Any below.
	whole, _ := dashboard("")
	allH, allPages := dashboard(all)
	anyH, anyPages := dashboard(any)
	pricingH, _ := dashboard("v2:" + pricing)
	mobileH, _ := dashboard("v2:" + mobile)

	if whole.Visitors != 5 || whole.Pageviews != 6 {
		t.Fatalf("the unfiltered dashboard = %+v, want 5 visitors and 6 pageviews", whole)
	}
	if pricingH.Visitors != 2 || mobileH.Visitors != 2 || allH.Visitors != 1 || allH.Pageviews != 1 {
		t.Fatalf("dashboard: /pricing %+v, mobile %+v, all of both %+v; want 2, 2 and 1 visitor", pricingH, mobileH, allH)
	}
	if anyH.Visitors != 3 || anyH.Pageviews != 3 || anyH.Visits != 3 {
		t.Errorf("dashboard under Match any = %+v, want 3 visitors, 3 pageviews, 3 visits", anyH)
	}
	// Inclusion-exclusion: any of A and B is A plus B less both.
	if anyH.Visitors != pricingH.Visitors+mobileH.Visitors-allH.Visitors ||
		anyH.Pageviews != pricingH.Pageviews+mobileH.Pageviews-allH.Pageviews {
		t.Errorf("Match any %+v is not /pricing %+v plus mobile %+v less both %+v", anyH, pricingH, mobileH, allH)
	}
	// Its pages: S1's and S3's /pricing, S2's /blog. Not /home (S1's /home fits neither filter; S5 is a tablet).
	if anyPages["/pricing"] != 2 || anyPages["/blog"] != 1 || anyPages["/home"] != 0 || allPages["/pricing"] != 1 || allPages["/blog"] != 0 {
		t.Errorf("top pages: any %v, all %v; want any /pricing 2 and /blog 1, all /pricing 1", anyPages, allPages)
	}

	// /stats takes the same mode through its own gate and arm.
	if s := stats(any); s.Visitors != 3 || s.Pageviews != 3 {
		t.Errorf("/stats under Match any = %+v, want 3 visitors, 3 pageviews", s)
	}
	if s := stats(all); s.Visitors != 1 {
		t.Errorf("/stats under Match all = %+v, want 1 visitor", s)
	}

	// /daily: the series' buckets sum to the union's pageviews.
	if code, body, raw := get("/daily", any); code != http.StatusOK {
		t.Errorf("/daily under Match any: %d %s", code, raw)
	} else {
		var series []struct{ Pageviews int }
		_ = json.Unmarshal(body["stats"], &series)
		sum := 0
		for _, b := range series {
			sum += b.Pageviews
		}
		if sum != 3 {
			t.Errorf("/daily under Match any sums to %d pageviews, want 3", sum)
		}
	}

	// The pages list route.
	code, body, raw := get("/pages", any)
	if code != http.StatusOK {
		t.Fatalf("/pages under Match any: %d %s", code, raw)
	}
	var list []struct {
		Path     string
		Visitors int
	}
	_ = json.Unmarshal(body["pages"], &list)
	got := map[string]int{}
	for _, p := range list {
		got[p.Path] = p.Visitors
	}
	if got["/pricing"] != 2 || got["/blog"] != 1 || got["/home"] != 0 {
		t.Errorf("/pages under Match any = %v, want /pricing 2 and /blog 1", got)
	}

	// Every card's own list answers under Match any: a 200, never a refusal the page would draw as a broken card and
	// never a 5xx. (A list that could not form the union must refuse by the type's rule, and would fail here.)
	for path := range lists {
		if code, _, raw := get(path, any); code != http.StatusOK {
			t.Errorf("%s under Match any: %d %s, want 200", path, code, raw)
		}
	}
	// And one of them counted: the devices of the union are S1's desktop (its /pricing row) and the two phones. Match
	// all keeps the one phone on /pricing; the tablet fits neither filter.
	devices := func(filters string) map[string]int {
		t.Helper()
		code, body, raw := get("/devices", filters)
		if code != http.StatusOK {
			t.Fatalf("/devices %q: %d %s", filters, code, raw)
		}
		var rows []struct {
			Device   string
			Visitors int
		}
		_ = json.Unmarshal(body["devices"], &rows)
		out := map[string]int{}
		for _, row := range rows {
			out[row.Device] = row.Visitors
		}
		return out
	}
	if got := devices(any); got["desktop"] != 1 || got["mobile"] != 2 || got["tablet"] != 0 {
		t.Errorf("/devices under Match any = %v, want desktop 1, mobile 2 and no tablet", got)
	}
	if got := devices(all); got["mobile"] != 1 || got["desktop"] != 0 {
		t.Errorf("/devices under Match all = %v, want mobile 1 alone", got)
	}

	// A route still on ParseFilters holds a flat list, which cannot carry the mode: one 400, never All's answer.
	if code, _, raw := get("/pages-table", any); code != http.StatusBadRequest || !strings.Contains(raw, errFilterAnyNotHere) {
		t.Errorf("/pages-table under Match any: %d %s, want 400 %q", code, raw, errFilterAnyNotHere)
	}
}

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The dashboard's other filtered reads under Match any: a funnel's page, the Journeys and an opened event's
// properties. Each compiles the page's filters itself (chfilter.CompileMatch in the funnel arms and the Journeys'
// compile, compileDashboardFilter in the property arms), so each needs its own proof that the mode reaches its
// statement: a read that dropped it would answer 200 with Match all's numbers, which no status check sees. Every case
// below is therefore a COUNT, and the fixtures are drawn so that Match any's answer differs from Match all's, from
// each filter's own and from the unfiltered one.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// maE2EInsertVisits seeds seven visitors whose every row carries one country and one device. "Country is Norway"
// fits V1, V3 and V4; "Device is mobile" fits V2, V3 and V5; V3 alone fits both; V6 and V7 fit neither. Each opens
// /home, then a second page (/pricing is the funnel's second step), and signs up on a plan:
//
//	V1 Norway, desktop  /home /pricing  pro       V5 Sweden, mobile   /home /docs     team
//	V2 Sweden, mobile   /home /pricing  team      V6 Sweden, desktop  /home /pricing  free
//	V3 Norway, mobile   /home /pricing  pro       V7 Sweden, desktop  /home /about    free
//	V4 Norway, desktop  /home /blog     pro
func maE2EInsertVisits(t *testing.T, siteID string, day time.Time) {
	t.Helper()
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	visits := []struct{ session, country, device, second, plan string }{
		{"V1", "NO", "desktop", "/pricing", "pro"}, {"V2", "SE", "mobile", "/pricing", "team"},
		{"V3", "NO", "mobile", "/pricing", "pro"}, {"V4", "NO", "desktop", "/blog", "pro"},
		{"V5", "SE", "mobile", "/docs", "team"}, {"V6", "SE", "desktop", "/pricing", "free"},
		{"V7", "SE", "desktop", "/about", "free"},
	}
	for i, v := range visits {
		start := day.Add(time.Duration(9+i) * time.Hour)
		session := v.session + "-" + siteID
		for _, row := range []struct {
			event, path string
			props       any
			at          time.Time
		}{
			{"pageview", "/home", nil, start},
			{"pageview", v.second, nil, start.Add(5 * time.Minute)},
			{"signup", v.second, `{"plan":"` + v.plan + `"}`, start.Add(6 * time.Minute)},
		} {
			if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events
				(id, site_id, session_id, visitor_id, event_name, path, country, device_type, timestamp, created_at, excluded, properties, _version, _deleted)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				uuid.New().String(), siteID, session, session, row.event, row.path, v.country, v.device, row.at, row.at, false, row.props, uint64(1), uint8(0)); err != nil {
				t.Fatalf("insert: %v", err)
			}
		}
	}
	if err := precut.StampAhead(context.Background(), ch, 0); err != nil {
		t.Fatalf("watermark: %v", err)
	}
}

// The two filters of maE2EInsertVisits' visitors, and the four pages a test reads them as.
const maNorway, maMobile = "country|is|NO", "device|is|mobile"

var maVisitPages = []struct{ name, filters string }{
	{"Country is Norway", "v2:" + maNorway},
	{"Device is mobile", "v2:" + maMobile},
	{"Match all", "v2:" + maNorway + "," + maMobile},
	{"Match any", "any:v2:" + maNorway + "," + maMobile},
}

// A funnel's four reads, the dashboard's funnels card first (/funnels/stats). The funnel is /home then /pricing:
// of the union's five visitors (V1 to V5) three go on to /pricing, and V4 and V5 leave for /blog and /docs. Match
// all keeps V3 alone, who completes, so it has no exit page at all.
func TestMatchAnyReachesTheFunnelsOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	maE2EInsertVisits(t, siteID, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	ecE2EInstallRouter(t, cc)
	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "match-any-e2e", "",
		[]database.FunnelStep{{Name: "Home", Value: "/home", Type: "exact"}, {Name: "Pricing", Value: "/pricing", Type: "exact"}})
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}
	database.SetFunnelCHArms(cc.FunnelCHArms(5*time.Second, time.Second))
	t.Cleanup(func() { database.SetFunnelCHArms(nil) })
	rc := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHFunnelsSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/funnels/stats", GetAllFunnelStatsHandler(db))
	r.GET("/sites/:id/funnels/:funnelID/stats", GetFunnelStatsHandler(db))
	r.GET("/sites/:id/funnels/:funnelID/trends", GetFunnelTrendsHandler(db))
	r.GET("/sites/:id/funnels/:funnelID/breakdown", GetFunnelBreakdownHandler(db))
	get := func(path, filters string, out any) {
		t.Helper()
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		target := "/sites/" + siteID + path + sep + "start_date=2026-11-10&end_date=2026-11-10&filters=" + url.QueryEscape(filters)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s under %q: %d %s", path, filters, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	steps := func(s *database.FunnelStats) [2]int {
		if s == nil || len(s.Steps) != 2 {
			return [2]int{-1, -1}
		}
		return [2]int{s.Steps[0].Visitors, s.Steps[1].Visitors}
	}

	want := map[string]struct {
		steps [2]int         // entered, reached /pricing
		exits map[string]int // where the visitors who stopped at /home went
	}{
		"Country is Norway": {[2]int{3, 2}, map[string]int{"/blog": 1}},
		"Device is mobile":  {[2]int{3, 2}, map[string]int{"/docs": 1}},
		"Match all":         {[2]int{1, 1}, map[string]int{}},
		"Match any":         {[2]int{5, 3}, map[string]int{"/blog": 1, "/docs": 1}},
	}
	got := map[string][2]int{}
	for _, page := range maVisitPages {
		w := want[page.name]

		// The dashboard's card.
		var all struct {
			Stats map[string]*database.FunnelStats `json:"stats"`
		}
		get("/funnels/stats", page.filters, &all)
		got[page.name] = steps(all.Stats[funnel.ID])
		if got[page.name] != w.steps {
			t.Errorf("/funnels/stats under %s = %v, want %v", page.name, got[page.name], w.steps)
		}

		// The funnel's own page: its steps with their exit pages, its trend and a breakdown.
		var one database.FunnelStats
		get("/funnels/"+funnel.ID+"/stats", page.filters, &one)
		if s := steps(&one); s != w.steps {
			t.Errorf("the funnel's stats under %s = %v, want %v", page.name, s, w.steps)
		}
		exits := map[string]int{}
		for _, step := range one.Steps {
			for _, exit := range step.ExitPages {
				exits[exit.Path] += exit.Visitors
			}
		}
		if len(exits) != len(w.exits) {
			t.Errorf("the funnel's exit pages under %s = %v, want %v", page.name, exits, w.exits)
		}
		for path, n := range w.exits {
			if exits[path] != n {
				t.Errorf("the funnel's exit pages under %s = %v, want %v", page.name, exits, w.exits)
			}
		}

		var trends database.FunnelTrends
		get("/funnels/"+funnel.ID+"/trends", page.filters, &trends)
		// The trend carries each bucket's entrants and its rate; the completions are their product.
		entered, completed := 0, 0
		for i := range trends.Entered {
			entered += trends.Entered[i]
			if i < len(trends.Overall) && trends.Overall[i] != nil {
				completed += int(math.Round(*trends.Overall[i] * float64(trends.Entered[i]) / 100))
			}
		}
		if entered != w.steps[0] || completed != w.steps[1] {
			t.Errorf("the funnel's trend under %s: %d entered and %d completed, want %v", page.name, entered, completed, w.steps)
		}

		var breakdown database.FunnelBreakdown
		get("/funnels/"+funnel.ID+"/breakdown?step=1&dimension=device", page.filters, &breakdown)
		entrants, reached := 0, 0
		for _, e := range breakdown.Entries {
			entrants += e.Entrants
			if e.Visitors != nil {
				reached += *e.Visitors
			}
		}
		if entrants != w.steps[0] || reached != w.steps[1] {
			t.Errorf("the funnel's breakdown under %s: %d entrants and %d reached, want %v", page.name, entrants, reached, w.steps)
		}
	}
	// Inclusion-exclusion at each step: any of A and B is A plus B less both.
	for i := 0; i < 2; i++ {
		if got["Match any"][i] != got["Country is Norway"][i]+got["Device is mobile"][i]-got["Match all"][i] {
			t.Errorf("step %d: Match any %v is not Norway %v plus mobile %v less both %v", i+1,
				got["Match any"], got["Country is Norway"], got["Device is mobile"], got["Match all"])
		}
	}
}

// An opened event's properties (the Events card's second level): signup's keys and the values of its plan. The union
// holds five signups, three on pro (V1, V3, V4) and two on team (V2, V5); the two free plans fit neither filter.
func TestMatchAnyReachesTheEventPropertiesOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	maE2EInsertVisits(t, siteID, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	ecE2EInstallRouter(t, cc)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/goals/:eventName/properties", GetEventPropertyKeysHandler(db))
	r.GET("/sites/:id/goals/:eventName/properties/:propName", GetEventPropertyValuesHandler(db))
	counts := func(path, field, name, filters string) map[string]int {
		t.Helper()
		target := "/sites/" + siteID + path + "?start_date=2026-11-10&end_date=2026-11-10&limit=50"
		if filters != "" {
			target += "&filters=" + url.QueryEscape(filters)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s under %q: %d %s", path, filters, w.Code, w.Body.String())
		}
		var body map[string][]map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out := map[string]int{}
		for _, row := range body[field] {
			label, _ := row[name].(string)
			n, _ := row["count"].(float64)
			out[label] = int(n)
		}
		return out
	}
	same := func(got, want map[string]int) bool {
		if len(got) != len(want) {
			return false
		}
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		return true
	}

	pages := append([]struct{ name, filters string }{{"no filter", ""}}, maVisitPages...)
	want := map[string]struct {
		keys   int            // signups carrying a plan
		values map[string]int // by plan
	}{
		"no filter":         {7, map[string]int{"pro": 3, "team": 2, "free": 2}},
		"Country is Norway": {3, map[string]int{"pro": 3}},
		"Device is mobile":  {3, map[string]int{"team": 2, "pro": 1}},
		"Match all":         {1, map[string]int{"pro": 1}},
		"Match any":         {5, map[string]int{"pro": 3, "team": 2}},
	}
	for _, page := range pages {
		w := want[page.name]
		if got := counts("/goals/signup/properties", "keys", "key", page.filters); !same(got, map[string]int{"plan": w.keys}) {
			t.Errorf("signup's keys under %s = %v, want plan %d", page.name, got, w.keys)
		}
		if got := counts("/goals/signup/properties/plan", "values", "value", page.filters); !same(got, w.values) {
			t.Errorf("signup's plan values under %s = %v, want %v", page.name, got, w.values)
		}
	}
}

// The Journeys under Match any: journey_flows keeps one row per session with its country and device, so the union is
// the sessions that fit either filter. Four sessions on a day of their own, each from another entry page:
//
//	J1 Norway, desktop  /a then /b        J3 Norway, mobile   /e then /f
//	J2 Sweden, mobile   /c then /d        J4 Sweden, desktop  /g then /h
func TestMatchAnyReachesTheJourneysOnClickHouse(t *testing.T) {
	e := journeysE2ESetup(t)
	t.Cleanup(func() { database.SetJourneyFirstDayCHArm(nil) })
	e.route(e.cc, map[string]config.CHReadMode{CHJourneysReadSurface: config.CHReadOn})

	day := e.day.AddDate(0, 0, 1)
	str := func(s string) *string { return &s }
	rows := chjourneys.DayRows{SiteID: e.siteID, Day: day}
	for _, j := range []struct{ session, country, device, from, to string }{
		{"J1", "NO", "desktop", "/a", "/b"}, {"J2", "SE", "mobile", "/c", "/d"},
		{"J3", "NO", "mobile", "/e", "/f"}, {"J4", "SE", "desktop", "/g", "/h"},
	} {
		rows.Flows = append(rows.Flows, chjourneys.FlowRow{SessionID: j.session, PageSequence: []string{j.from, j.to},
			EntryPath: j.from, ExitPath: j.to, Pageviews: 2, Country: str(j.country), DeviceType: str(j.device)})
		rows.Transitions = append(rows.Transitions, chjourneys.TransitionRow{FromPath: j.from, ToPath: j.to, StepIndex: 0, SessionCount: 1})
	}
	if _, err := e.store.WriteDayRows(context.Background(), rows); err != nil {
		t.Fatal(err)
	}

	query := "start_date=" + day.Format("2006-01-02") + "&end_date=" + day.Format("2006-01-02")
	read := func(path, filters string, out any) {
		t.Helper()
		target := path + "?" + query
		if filters != "" {
			target += "&filters=" + url.QueryEscape(filters)
		}
		code, body, _ := e.get(t, target)
		if code != http.StatusOK {
			t.Fatalf("%s under %q: %d %s", path, filters, code, body)
		}
		if err := json.Unmarshal([]byte(body), out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	same := func(got map[string]int, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for _, path := range want {
			if got[path] != 1 {
				return false
			}
		}
		return true
	}

	pages := append([]struct{ name, filters string }{{"no filter", ""}}, maVisitPages...)
	want := map[string][]string{ // the entry pages of the sessions each page keeps
		"no filter":         {"/a", "/c", "/e", "/g"},
		"Country is Norway": {"/a", "/e"},
		"Device is mobile":  {"/c", "/e"},
		"Match all":         {"/e"},
		"Match any":         {"/a", "/c", "/e"},
	}
	for _, page := range pages {
		w := want[page.name]

		// The dashboard's Journeys tab.
		var flow database.JourneyFlow
		read("/journeys/flow", page.filters, &flow)
		first := map[string]int{}
		if len(flow.Columns) > 0 {
			for _, p := range flow.Columns[0].Top {
				first[p.Path] = p.Sessions
			}
		}
		if flow.TotalSessions != len(w) || !same(first, w) {
			t.Errorf("/journeys/flow under %s: %d sessions entering at %v, want %d at %v", page.name, flow.TotalSessions, first, len(w), w)
		}

		// The Journeys page's entry points, through the same compile.
		var entries struct {
			EntryPoints []database.EntryPoint `json:"entry_points"`
		}
		read("/journeys/entry-points", page.filters, &entries)
		points := map[string]int{}
		for _, p := range entries.EntryPoints {
			points[p.Path] = p.SessionCount
		}
		if !same(points, w) {
			t.Errorf("/journeys/entry-points under %s = %v, want one session at each of %v", page.name, points, w)
		}
	}
}
