package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The event filter's dashboard reads, end to end (design: an internal note
// 15-11-2026-event-and-outbound-link-filter-design.md, section 11 step 2): real HTTP requests through the
// real handlers, ClickHouse answering, on rows only ClickHouse holds. internal/database proves the build;
// this proves the WIRING: each route parses the conditions, its gate and arm carry them to the build, and
// the dashboard's Redis and shared-build keys keep "is" and "is not" apart. A route still on ParseFilters
// answers 400, never with the condition left out.
// ══════════════════════════════════════════════════════════════════════════════════════════════

func ecE2EInsert(t *testing.T, siteID string, day time.Time) {
	t.Helper()
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	rows := []struct {
		session, event, path, props string
		at                          time.Time
	}{
		// A: /home, /pricing, signup pro. B: /blog, /home, an outbound link. C: /home alone.
		// D: /pricing, signup team, /home 40 minutes later. E: /blog, signup pro. I: a signup and no pageview.
		{"A", "pageview", "/home", "", at(10, 0)}, {"A", "pageview", "/pricing", "", at(10, 5)},
		{"A", "signup", "/pricing", `{"plan":"pro"}`, at(10, 6)},
		{"B", "pageview", "/blog", "", at(11, 0)}, {"B", "pageview", "/home", "", at(11, 2)},
		{"B", "outbound_link", "/home", `{"url":"https://github.com/ciphera"}`, at(11, 3)},
		{"C", "pageview", "/home", "", at(12, 0)},
		{"D", "pageview", "/pricing", "", at(13, 0)}, {"D", "signup", "/pricing", `{"plan":"team"}`, at(13, 1)},
		{"D", "pageview", "/home", "", at(13, 40)},
		{"E", "pageview", "/blog", "", at(14, 0)}, {"E", "signup", "/blog", `{"plan":"pro"}`, at(14, 1)},
		{"I", "signup", "/", `{"plan":"pro"}`, at(15, 0)},
	}
	for _, r := range rows {
		var props any
		if r.props != "" {
			props = r.props
		}
		session := r.session + "-" + siteID
		if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events
			(id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, created_at, excluded, properties, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), siteID, session, session, r.event, r.path, "desktop", r.at, r.at, false, props, uint64(1), uint8(0)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if err := precut.StampAhead(context.Background(), ch, 0); err != nil {
		t.Fatalf("watermark: %v", err)
	}
}

func ecE2EInstallRouter(t *testing.T, cc *chdash.Client) {
	t.Helper()
	// A shared-build store, as in production, so the card routes share builds by key: a key that ignored the
	// conditions would hand one route's build to another's request.
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second,
		SharedBuilds: chdash.NewSharedBuildStore()})
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			CHStatsSurface: config.CHReadOn, CHSeriesSurface: config.CHReadOn, CHListsSurface: config.CHReadOn,
			CHGoalsSurface: config.CHReadOn, CHCampaignsSurface: config.CHReadOn, CHEventPropertiesSurface: config.CHReadOn,
			database.CHRealtimeSurface: config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
}

func TestEventConditionsReachTheDashboardReadsOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	ecE2EInsert(t, siteID, day)
	ecE2EInstallRouter(t, cc)
	dashboardCache, _, _ := newWarmerDeps(t)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	r.GET("/sites/:id/stats", GetStatsHandler(db))
	r.GET("/sites/:id/daily", GetDailyStatsHandler(db))
	r.GET("/sites/:id/pages", GetTopPagesHandler(db))
	r.GET("/sites/:id/goals/stats", GetGoalStatsHandler(db))
	r.GET("/sites/:id/goals/:eventName/properties/:propName", GetEventPropertyValuesHandler(db))
	r.GET("/sites/:id/pages-table", GetPagesTableHandler(db))

	get := func(path, filters string) (int, map[string]json.RawMessage) {
		t.Helper()
		target := "/sites/" + siteID + path + "?start_date=2026-11-10&end_date=2026-11-10&limit=50&interval=hour"
		if filters != "" {
			target += "&filters=" + url.QueryEscape(filters)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		var body map[string]json.RawMessage
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusOK {
			t.Logf("%s %s: %d %s", path, filters, w.Code, w.Body.String())
		}
		return w.Code, body
	}
	const isSignup, notSignup = "v2:event|is|signup", "v2:event|is_not|signup"

	type headline struct{ Visitors, Pageviews, Visits int }
	dashboard := func(filters string) (headline, []string) {
		t.Helper()
		code, body := get("/dashboard", filters)
		if code != http.StatusOK {
			t.Fatalf("dashboard %q: %d", filters, code)
		}
		var h headline
		var pages []struct{ Path string }
		_ = json.Unmarshal(body["stats"], &h)
		_ = json.Unmarshal(body["top_pages"], &pages)
		var paths []string
		for _, p := range pages {
			paths = append(paths, p.Path)
		}
		sort.Strings(paths)
		return h, paths
	}
	// The unfiltered dashboard first, so a key that ignored the conditions would serve it to both below.
	all, _ := dashboard("")
	is, isPages := dashboard(isSignup)
	not, notPages := dashboard(notSignup)
	if all != (headline{5, 8, 6}) {
		t.Fatalf("the unfiltered dashboard = %+v, want 5 visitors, 8 pageviews, 6 visits", all)
	}
	if is != (headline{3, 5, 4}) || not != (headline{2, 3, 2}) {
		t.Errorf("dashboard: Event is signup %+v, is not %+v; want {3 5 4} and {2 3 2}", is, not)
	}
	if want := []string{"/blog", "/home", "/pricing"}; len(isPages) != 3 || isPages[0] != want[0] || isPages[2] != want[2] {
		t.Errorf("dashboard top pages under Event is signup = %v, want %v", isPages, want)
	}
	if want := []string{"/blog", "/home"}; len(notPages) != 2 || notPages[0] != want[0] || notPages[1] != want[1] {
		t.Errorf("dashboard top pages under Event is not signup = %v, want %v", notPages, want)
	}

	// The card routes, each through its own gate and arm.
	if code, body := get("/stats", isSignup); code != http.StatusOK {
		t.Errorf("/stats: %d", code)
	} else {
		var s struct{ Visitors, Pageviews int }
		raw := body["stats"]
		if raw == nil {
			b, _ := json.Marshal(body)
			raw = b
		}
		_ = json.Unmarshal(raw, &s)
		if s.Visitors != 3 || s.Pageviews != 5 {
			t.Errorf("/stats under Event is signup = %+v, want 3 visitors and 5 pageviews", s)
		}
	}
	if code, body := get("/daily", isSignup); code != http.StatusOK {
		t.Errorf("/daily: %d", code)
	} else {
		var series []struct{ Pageviews int }
		_ = json.Unmarshal(body["stats"], &series)
		sum := 0
		for _, b := range series {
			sum += b.Pageviews
		}
		if sum != 5 {
			t.Errorf("/daily under Event is signup sums to %d pageviews, want 5", sum)
		}
	}
	if code, body := get("/pages", notSignup); code != http.StatusOK {
		t.Errorf("/pages: %d", code)
	} else {
		var pages []struct {
			Path     string
			Visitors int
		}
		_ = json.Unmarshal(body["pages"], &pages)
		got := map[string]int{}
		for _, p := range pages {
			got[p.Path] = p.Visitors
		}
		if len(got) != 2 || got["/home"] != 2 || got["/blog"] != 1 {
			t.Errorf("/pages under Event is not signup = %v, want /home 2 and /blog 1", got)
		}
	}
	if code, body := get("/goals/stats", isSignup); code != http.StatusOK {
		t.Errorf("/goals/stats: %d", code)
	} else {
		var goals []struct {
			EventName string `json:"event_name"`
			Count     int
		}
		_ = json.Unmarshal(body["goal_counts"], &goals)
		got := map[string]int{}
		for _, g := range goals {
			got[g.EventName] = g.Count
		}
		if got["signup"] != 4 || got["outbound_link"] != 0 {
			t.Errorf("/goals/stats under Event is signup = %v, want signup 4 (I's included) and no outbound link", got)
		}
	}
	if code, body := get("/goals/signup/properties/plan", isSignup); code != http.StatusOK {
		t.Errorf("property values: %d", code)
	} else {
		var values []struct {
			Value string
			Count int
		}
		_ = json.Unmarshal(body["values"], &values)
		got := map[string]int{}
		for _, v := range values {
			got[v.Value] = v.Count
		}
		if len(got) != 2 || got["pro"] != 3 || got["team"] != 1 {
			t.Errorf("signup's plan values under Event is signup = %v, want pro 3 and team 1", got)
		}
	}

	// Another event's values among the visitors who signed up: B pressed the only link and did not sign up, so
	// there are none (without the condition the route would list B's github link).
	if code, body := get("/goals/outbound_link/properties/url", isSignup); code != http.StatusOK {
		t.Errorf("outbound_link's url values: %d", code)
	} else {
		var values []struct{ Value string }
		_ = json.Unmarshal(body["values"], &values)
		if len(values) != 0 {
			t.Errorf("outbound_link's url values under Event is signup = %+v, want none", values)
		}
	}

	// The card routes again, the other way round, each now on a build another route may have made.
	if code, body := get("/pages", isSignup); code == http.StatusOK {
		var pages []struct{ Path string }
		_ = json.Unmarshal(body["pages"], &pages)
		if len(pages) != 3 {
			t.Errorf("/pages under Event is signup after the other routes = %d rows, want 3 (/blog, /home, /pricing)", len(pages))
		}
	} else {
		t.Errorf("/pages: %d", code)
	}
	if code, body := get("/goals/stats", notSignup); code == http.StatusOK {
		var goals []struct {
			EventName string `json:"event_name"`
			Count     int
		}
		_ = json.Unmarshal(body["goal_counts"], &goals)
		for _, g := range goals {
			if g.EventName == "signup" && g.Count != 0 {
				t.Errorf("/goals/stats under Event is not signup counts %d signups", g.Count)
			}
		}
	} else {
		t.Errorf("/goals/stats: %d", code)
	}

	// A route that does not honour conditions yet answers 400, never with the condition left out.
	if code, body := get("/pages-table", isSignup); code != http.StatusBadRequest {
		t.Errorf("the Pages table with an event condition: %d, want 400", code)
	} else {
		var msg string
		_ = json.Unmarshal(body["error"], &msg)
		if msg != errFilterEventNotHere {
			t.Errorf("the Pages table's 400 says %q, want %q", msg, errFilterEventNotHere)
		}
	}

	// With no ClickHouse engine, conditions have no answer: the dashboard and a card answer 422, never the Postgres
	// path with the condition left out.
	SetDashboardEngineConfig(DashboardEngineConfig{})
	database.SetCHReadModeResolver(nil)
	SetCHReadRouterClient(nil)
	// A condition no request above used, so the dashboard's Redis cache (which rightly still holds the earlier
	// ClickHouse answers) cannot answer for the engine.
	const fresh = "v2:event|is|outbound_link"
	for _, path := range []string{"/dashboard", "/pages", "/stats"} {
		if code, _ := get(path, fresh); code != http.StatusUnprocessableEntity {
			t.Errorf("%s with an event condition and no ClickHouse engine: %d, want 422", path, code)
		}
	}
	if code, _ := get("/pages", ""); code != http.StatusOK {
		t.Errorf("control: /pages without a condition and no ClickHouse engine: %d, want 200 from Postgres", code)
	}
}

// The Journeys reads under an event condition (design section 7): journey_flows keeps one row per session, so
// a condition keeps the journeys of the visitors who did the event (or did not), over the request's own
// instants. journeysE2ESetup's day holds two sessions: home-1 (/ then /pricing) signs up that day; ch-only
// (/ch-only-marker then /x) signed up two days earlier, outside the range, and presses an outbound link that
// day.
func TestEventConditionsReachTheJourneysOnClickHouse(t *testing.T) {
	e := journeysE2ESetup(t)
	t.Cleanup(func() { database.SetJourneyFirstDayCHArm(nil) })
	e.route(e.cc, map[string]config.CHReadMode{CHJourneysReadSurface: config.CHReadOn})

	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	for _, r := range []struct {
		session, event, props string
		at                    time.Time
	}{
		{"home-1", "signup", `{"plan":"pro"}`, e.day.Add(10 * time.Hour)},
		{"ch-only", "signup", `{"plan":"pro"}`, e.earlyDay.Add(10 * time.Hour)},
		{"ch-only", "outbound_link", `{"url":"https://github.com/ciphera"}`, e.day.Add(11 * time.Hour)},
	} {
		if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events
			(id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, created_at, excluded, properties, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), e.siteID, r.session, r.session, r.event, "/", "desktop", r.at, r.at, false, r.props, uint64(1), uint8(0)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}

	entryPoints := func(filters string) []string {
		t.Helper()
		code, body, _ := e.get(t, "/journeys/entry-points?"+e.dayQuery()+"&filters="+url.QueryEscape(filters))
		if code != http.StatusOK {
			t.Fatalf("entry points under %q: %d %s", filters, code, body)
		}
		var resp struct {
			EntryPoints []database.EntryPoint `json:"entry_points"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		paths := []string{}
		for _, p := range resp.EntryPoints {
			paths = append(paths, p.Path)
		}
		sort.Strings(paths)
		return paths
	}
	// The Sankey's footer and the pages of its first two columns.
	flow := func(query, filters string) (int, []string) {
		t.Helper()
		code, body, _ := e.get(t, "/journeys/flow?"+e.dayQuery()+query+"&filters="+url.QueryEscape(filters))
		if code != http.StatusOK {
			t.Fatalf("flow %s under %q: %d %s", query, filters, code, body)
		}
		var f database.JourneyFlow
		if err := json.Unmarshal([]byte(body), &f); err != nil {
			t.Fatal(err)
		}
		pages := []string{}
		for i, col := range f.Columns {
			if i > 1 {
				break
			}
			for _, p := range col.Top {
				pages = append(pages, p.Path)
			}
		}
		sort.Strings(pages)
		return f.TotalSessions, pages
	}
	same := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	for _, tc := range []struct {
		filters string
		entries []string
	}{
		{"v2:event|is|signup", []string{"/"}},
		{"v2:event|is_not|signup", []string{"/ch-only-marker"}},
		{"v2:event|is|outbound_link", []string{"/ch-only-marker"}},
		{"v2:event_property:signup:plan|is|pro", []string{"/"}},
		{"v2:event_property:signup:plan|is|team", []string{}},
		{"v2:event|is|signup,event|is|outbound_link", []string{}},
	} {
		if got := entryPoints(tc.filters); !same(got, tc.entries) {
			t.Errorf("entry points under %q = %v, want %v", tc.filters, got, tc.entries)
		}
	}

	if n, pages := flow("", "v2:event|is|signup"); n != 1 || !same(pages, []string{"/", "/pricing"}) {
		t.Errorf("flow under Event is signup: %d sessions, pages %v; want 1 and [/ /pricing]", n, pages)
	}
	if n, pages := flow("", "v2:event|is_not|signup"); n != 1 || !same(pages, []string{"/ch-only-marker", "/x"}) {
		t.Errorf("flow under Event is not signup: %d sessions, pages %v; want 1 and [/ch-only-marker /x]", n, pages)
	}
	// With an entry page as well: the marker session did not sign up that day, so nothing is left.
	if n, pages := flow("&entry_path=%2Fch-only-marker", "v2:event|is|signup"); n != 0 || len(pages) != 0 {
		t.Errorf("flow by the marker entry page under Event is signup: %d sessions, pages %v; want none", n, pages)
	}
	// The control: unfiltered, both sessions.
	if n, _ := flow("", ""); n != 2 {
		t.Errorf("flow unfiltered: %d sessions, want 2", n)
	}
}

// A funnel's page under an event condition, end to end through its four handlers (design section 7). The
// fixture's funnel /home then /pricing: A enters and completes and D enters after its /pricing, both signed up;
// B and C enter and did not sign up. A closed day under a condition never reads the unfiltered rollup.
func TestEventConditionsReachTheFunnelPageOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	ecE2EInsert(t, siteID, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	ecE2EInstallRouter(t, cc)
	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "event-conditions-e2e", "",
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
		target := "/sites/" + siteID + path
		if strings.Contains(target, "?") {
			target += "&"
		} else {
			target += "?"
		}
		target += "start_date=2026-11-10&end_date=2026-11-10&filters=" + url.QueryEscape(filters)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s under %q: %d %s", path, filters, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	const isSignup, notSignup = "v2:event|is|signup", "v2:event|is_not|signup"
	steps := func(s *database.FunnelStats) []int {
		var v []int
		for _, st := range s.Steps {
			v = append(v, st.Visitors)
		}
		return v
	}

	for _, tc := range []struct {
		filters string
		want    []int
	}{{isSignup, []int{2, 1}}, {notSignup, []int{2, 0}}} {
		var one database.FunnelStats
		get("/funnels/"+funnel.ID+"/stats", tc.filters, &one)
		if got := steps(&one); len(got) != 2 || got[0] != tc.want[0] || got[1] != tc.want[1] {
			t.Errorf("funnel stats under %q = %v, want %v", tc.filters, got, tc.want)
		}
		var all struct {
			Stats map[string]*database.FunnelStats `json:"stats"`
		}
		get("/funnels/stats", tc.filters, &all)
		if s := all.Stats[funnel.ID]; s == nil {
			t.Errorf("all funnel stats under %q: no entry for the funnel (%v)", tc.filters, all.Stats)
		} else if got := steps(s); len(got) != 2 || got[0] != tc.want[0] || got[1] != tc.want[1] {
			t.Errorf("all funnel stats under %q = %v, want %v", tc.filters, got, tc.want)
		}
		var trends database.FunnelTrends
		get("/funnels/"+funnel.ID+"/trends", tc.filters, &trends)
		entered := 0
		for _, n := range trends.Entered {
			entered += n
		}
		if entered != tc.want[0] {
			t.Errorf("funnel trends under %q: %d entered, want %d", tc.filters, entered, tc.want[0])
		}
		var breakdown database.FunnelBreakdown
		get("/funnels/"+funnel.ID+"/breakdown?step=1&dimension=device", tc.filters, &breakdown)
		entrants, completed := 0, 0
		for _, e := range breakdown.Entries {
			entrants += e.Entrants
			if e.Visitors != nil {
				completed += *e.Visitors
			}
		}
		if entrants != tc.want[0] || completed != tc.want[1] {
			t.Errorf("funnel breakdown under %q: %d entrants and %d completed, want %v", tc.filters, entrants, completed, tc.want)
		}
	}

	// With no ClickHouse engine a condition has no answer: each funnel read is a 422, never the Postgres scan with
	// the condition left out (with Postgres events retired, as in production, and without).
	SetDashboardEngineConfig(DashboardEngineConfig{})
	database.SetCHReadModeResolver(nil)
	SetCHReadRouterClient(nil)
	for _, path := range []string{"/funnels/" + funnel.ID + "/stats", "/funnels/stats", "/funnels/" + funnel.ID + "/trends", "/funnels/" + funnel.ID + "/breakdown?step=1&dimension=device"} {
		target := "/sites/" + siteID + path
		if strings.Contains(target, "?") {
			target += "&"
		} else {
			target += "?"
		}
		for _, retired := range []bool{false, true} {
			database.SetPostgresEventsRetired(retired)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target+"start_date=2026-11-10&end_date=2026-11-10&filters="+url.QueryEscape(isSignup), nil))
			database.SetPostgresEventsRetired(false)
			if w.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s under a condition with no ClickHouse engine (Postgres events retired: %v): %d %s, want 422", path, retired, w.Code, w.Body.String())
			}
		}
	}
}

// The member export under an event condition (design section 7: "wherever we have the filter"): every
// table reads the condition through its own ClickHouse read (the series, a ranked list, a UTM table, the
// goals card, the event properties), and a table that cannot follow it makes the export a 422 naming it,
// never a file with the condition left out. The fixture is ecE2EInsert's visitors with a campaign tag on
// three first pageviews: A (signed up) and C (did not) came from a newsletter, B (did not) from social.
func TestEventConditionsReachTheExportOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	for _, r := range []struct {
		session, event, path, utm, props string
		at                               time.Time
	}{
		{"A", "pageview", "/home", "newsletter", "", at(10, 0)}, {"A", "pageview", "/pricing", "", "", at(10, 5)},
		{"A", "signup", "/pricing", "", `{"plan":"pro"}`, at(10, 6)},
		{"B", "pageview", "/blog", "social", "", at(11, 0)}, {"B", "pageview", "/home", "", "", at(11, 2)},
		{"B", "outbound_link", "/home", "", `{"url":"https://github.com/ciphera"}`, at(11, 3)},
		{"C", "pageview", "/home", "newsletter", "", at(12, 0)},
		{"D", "pageview", "/pricing", "", "", at(13, 0)}, {"D", "signup", "/pricing", "", `{"plan":"team"}`, at(13, 1)},
		{"D", "pageview", "/home", "", "", at(13, 40)},
		{"E", "pageview", "/blog", "", "", at(14, 0)}, {"E", "signup", "/blog", "", `{"plan":"pro"}`, at(14, 1)},
		{"I", "signup", "/", "", `{"plan":"pro"}`, at(15, 0)},
	} {
		var props, utm any
		if r.props != "" {
			props = r.props
		}
		if r.utm != "" {
			utm = r.utm
		}
		session := r.session + "-" + siteID
		if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events
			(id, site_id, session_id, visitor_id, event_name, path, device_type, utm_source, timestamp, created_at, excluded, properties, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), siteID, session, session, r.event, r.path, "desktop", utm, r.at, r.at, false, props, uint64(1), uint8(0)); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if err := precut.StampAhead(context.Background(), ch, 0); err != nil {
		t.Fatalf("watermark: %v", err)
	}
	if _, err := db.CreateGoal(dbtesting.FixtureCtx(context.Background()), siteID, "Sign-ups", "signup"); err != nil {
		t.Fatalf("create goal: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM goals WHERE site_id = $1`, siteID) })
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second,
		SharedBuilds: chdash.NewSharedBuildStore()})
	rc := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHExportSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/export", ExportSiteHandler(db))
	export := func(filters string, extra url.Values) (int, siteExportJSON, string) {
		t.Helper()
		// * The named events are asked for as `goals`, the table's name until 17-11-2026 and what the app
		// * deployed before the rename still sends: the answer names the table named_events all the same.
		q := url.Values{"tables": {"daily,pages,utm_source,goals,events,event_properties"}, "from": {"2026-11-10"}, "to": {"2026-11-10"},
			"format": {"json"}, "filters": {filters}}
		for k, v := range extra {
			q[k] = v
		}
		w := exportGet(t, r, siteID, q)
		if w.Code != http.StatusOK {
			return w.Code, siteExportJSON{}, w.Body.String()
		}
		return w.Code, decodeExportJSON(t, w), ""
	}
	rows := func(doc siteExportJSON, table string) string {
		return strings.Join(rowStrings(doc.Tables[table].Rows), "\n")
	}
	firstCells := func(doc siteExportJSON, table string, n int) string {
		var out []string
		for _, row := range doc.Tables[table].Rows {
			cells := make([]string, 0, n)
			for _, c := range row[:n] {
				cells = append(cells, fmt.Sprint(c))
			}
			out = append(out, strings.Join(cells, "|"))
		}
		sort.Strings(out)
		return strings.Join(out, "\n")
	}

	code, is, body := export("v2:event|is|signup", nil)
	if code != http.StatusOK {
		t.Fatalf("export under Event is signup: %d %s", code, body)
	}
	if got := firstCells(is, "daily", 4); got != "2026-11-10|3|4|5" {
		t.Errorf("daily under Event is signup = %q, want 3 visitors, 4 visits, 5 pageviews", got)
	}
	if got := firstCells(is, "pages", 2); got != "/blog|1\n/home|2\n/pricing|2" {
		t.Errorf("pages under Event is signup = %q", got)
	}
	if got := firstCells(is, "utm_source", 2); got != "newsletter|1" {
		t.Errorf("utm_source under Event is signup = %q, want A's newsletter alone", got)
	}
	if got := rows(is, "named_events"); got != "signup|Sign-ups|4|4" {
		t.Errorf("named_events under Event is signup = %q", got)
	}
	if _, old := is.Tables["goals"]; old {
		t.Error("the export answers under the key goals: a request by the old name must still be answered as named_events")
	}
	if got := rows(is, "events"); got != "signup|4|4" {
		t.Errorf("events under Event is signup = %q, want the signups alone (B's link is not among these visitors)", got)
	}
	if got := firstCells(is, "event_properties", 4); got != "signup|plan|pro|3\nsignup|plan|team|1" {
		t.Errorf("event properties under Event is signup = %q", got)
	}
	if notes := strings.Join(is.Notes, "\n"); !strings.Contains(notes, `Filters: event is "signup".`) || !strings.Contains(notes, exportEventFilterNote) {
		t.Errorf("notes do not describe the event filter:\n%s", notes)
	}

	code, not, body := export("v2:event|is_not|signup", nil)
	if code != http.StatusOK {
		t.Fatalf("export under Event is not signup: %d %s", code, body)
	}
	if got := firstCells(not, "daily", 4); got != "2026-11-10|2|2|3" {
		t.Errorf("daily under Event is not signup = %q, want 2 visitors, 2 visits, 3 pageviews", got)
	}
	if got := firstCells(not, "utm_source", 2); got != "newsletter|1\nsocial|1" {
		t.Errorf("utm_source under Event is not signup = %q, want C's newsletter and B's social", got)
	}
	if got := rows(not, "named_events"); got != "" {
		t.Errorf("named_events under Event is not signup = %q, want none", got)
	}
	if got := rows(not, "events"); got != "outbound_link|1|1" {
		t.Errorf("events under Event is not signup = %q, want B's link alone", got)
	}
	if got := firstCells(not, "event_properties", 4); got != "outbound_link|url|https://github.com/ciphera|1" {
		t.Errorf("event properties under Event is not signup = %q", got)
	}

	// A weekly series reads per-day state and cannot follow the condition, so the export names it and ships nothing.
	// A 1,000-row ranking reads ClickHouse at that size since R63 (16-11-2026, chListLimitEligibleFor) and follows it.
	code, _, body = export("v2:event|is|signup", url.Values{"tables": {"daily,pages,events"}, "grain": {"week"}, "limit": {"1000"}})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("a weekly, 1,000-row export under a condition: %d %s, want 422", code, body)
	}
	var refusal struct {
		Error, Code string
		Tables      []string
	}
	_ = json.Unmarshal([]byte(body), &refusal)
	if refusal.Code != "export_event_filter_tables" || strings.Join(refusal.Tables, ",") != "daily" ||
		refusal.Error != "The Daily table can't be filtered by an event with these settings. Leave it out of the export or remove the event filter." {
		t.Errorf("the refusal = %+v, want daily alone named (pages and events can follow it)", refusal)
	}
	// The same export without the condition is no refusal of this kind (the test lane still has its Postgres leaves).
	if code, _, body := export("", url.Values{"tables": {"daily,pages,events"}, "grain": {"week"}, "limit": {"1000"}}); code != http.StatusOK {
		t.Errorf("control: the same export without a condition: %d %s", code, body)
	}

	// With no ClickHouse engine no table can follow the condition: every one is named. As in production after the
	// ingest cut, where a Postgres leaf is refused before it runs (database.RouteIneligible), so a table must refuse
	// the condition itself to be named rather than fail the export.
	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	SetDashboardEngineConfig(DashboardEngineConfig{})
	database.SetCHReadModeResolver(nil)
	SetCHReadRouterClient(nil)
	code, _, body = export("v2:event|is|signup", nil)
	refusal.Tables = nil
	_ = json.Unmarshal([]byte(body), &refusal)
	if code != http.StatusUnprocessableEntity || strings.Join(refusal.Tables, ",") != "daily,pages,utm_source,named_events,events,event_properties" {
		t.Errorf("an export under a condition with no ClickHouse engine: %d, tables %v; want 422 naming every table", code, refusal.Tables)
	}
}

// An export whose read ClickHouse refuses (here every build: a one-row budget) answers the dashboard's own 422 for
// that refusal, with or without an event condition, never a bare 500. The row guard returns its own error and
// never falls back to Postgres (PUL-16), so it is not a refusal of the condition and names no table.
func TestExportOverTheRowGuardAnswersTheDashboardsRefusal(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 1)
	ecE2EInsert(t, siteID, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	rc := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHExportSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/export", ExportSiteHandler(db))
	for _, filters := range []string{"v2:event|is|signup", "v2:device|is|desktop"} {
		w := exportGet(t, r, siteID, url.Values{"tables": {"pages"}, "from": {"2026-11-10"}, "to": {"2026-11-10"}, "format": {"json"},
			"filters": {filters}})
		var body struct{ Error string }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusUnprocessableEntity || body.Error != "This range is too large to break down. Choose a shorter range." {
			t.Errorf("an export past the row guard under %q: %d %s, want the dashboard's 422", filters, w.Code, w.Body.String())
		}
	}
}
