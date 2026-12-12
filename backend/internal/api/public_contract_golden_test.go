package api

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/realtime"
)

// * The public contract's goldens (PULSE-103, M4 gate 2; design
// * an internal note §3.5a).
// *
// * For a site with NO imported history, every public body must be byte-identical to what it was
// * before imported history reached the wire, once only the keys M4 ADDS are removed:
// * meta.imported, a breakdown row's or an export row's `instrument`, and the MCP outputs'
// * top-level `imported` and per-row `instrument` — plus the X-Pulse-Imported-* export headers.
// *
// * 🔑 The goldens in testdata/public_contract/ were RECORDED AGAINST THE PRE-M4 CODE (origin/staging
// * 1e731da1, pulse-api-go v0.2.0 vendored) with -update-public-goldens, and committed on their own
// * before any handler changed, so the history proves where they came from — except the five
// * daily-series goldens (key_export_daily_*, member_export_daily_*, mcp_get_daily_series), re-recorded
// * on 11-10-2026 when the day series stopped reading stored days (goldenDailySite). They hold the
// * old bytes verbatim, not a stripped copy: nothing is removed from a golden, only from the new body.
// *
// * 🔁 Re-recorded on 21-10-2026 for D8 (the five-visitor floor removed from every surface): the ten
// * goldens whose VALUES the floor decided — rest_stats_filtered_small and mcp_get_stats_filtered_small
// * (renamed from *_filtered_floor: the Chrome slice of 2 is now published), rest_realtime (the 2-visitor
// * path listed, meta suppressed false), key_export_daily_{csv,json} and key_export_pages_filtered_{csv,
// * json} (small days' metrics and small rows kept, X-Pulse-Min-Cell-Size and every X-Pulse-Suppressed-*
// * at 0), mcp_get_daily_series and mcp_get_stats{,_filtered} (min_cell_size 0, withheld_days 0). Every
// * key is still there; only values changed, as the additive-only contract requires.
// *
// * The range is explicit (from/to), never a relative period, and the site's own ids are replaced by
// * placeholders, so a golden does not depend on the day the test runs or on the rows' random ids.

var updatePublicGoldens = flag.Bool("update-public-goldens", false,
	"rewrite internal/api/testdata/public_contract/*.golden from the code under test")

const (
	goldenFrom = "2026-07-01"
	goldenTo   = "2026-07-07"
	goldenDir  = "testdata/public_contract"
)

// goldenAddedKeys are the JSON paths M4 adds ("*" is every element of an array). Removing them from
// a new body must give back the pre-M4 bytes. A path that does not exist in a body is a no-op, so
// one list serves every surface.
var goldenAddedKeys = [][]string{
	{"meta", "imported"},                // REST envelopes (/me, /sites, /stats, /realtime, /breakdown)
	{"data", "rows", "*", "instrument"}, // REST /breakdown rows
	{"*", "instrument"},                 // export JSON rows
}

// * 🔴 The MCP goldens strip NOTHING (design §3.5a M4-l). An MCP client validates structuredContent
// * against the tool list it cached when it connected, so for a site without an import the output must
// * be the pre-M4 bytes exactly, not "the pre-M4 bytes once the new keys are removed". Stripping
// * those keys is how this test passed while the release broke every connected assistant (26-09-2026).

// goldenAddedHeaderPrefix is the one header family M4 adds to the exports.
const goldenAddedHeaderPrefix = "X-Pulse-Imported-"

// goldenSession is one seeded native visit: its pageviews, in order, a minute apart.
type goldenSession struct {
	day                                                    int // 1..5 → 2026-07-01..05
	paths                                                  []string
	referrer                                               *string
	country, region, city, browser, os, device, lang, scrn string
	utmSource, utmMedium, utmCampaign                      *string
}

func goldenStr(s string) *string { return &s }

// goldenSessions: 13 visits over five days in three profiles, so every breakdown has several rows, a
// filtered /stats covers a large slice (browser==Firefox, 7 visitors) and a small one (browser==Chrome,
// 2: withheld until D8, 21-10-2026), and a filtered pages export holds rows of every size. The counts
// are chosen so no two rows of any ranking tie: a native ranking has no tie-break, and a golden
// must not depend on the order Postgres happens to return equal rows in.
var goldenSessions = func() []goldenSession {
	ff := func(day int, ref *string, utm bool, paths ...string) goldenSession {
		s := goldenSession{day: day, paths: paths, referrer: ref, country: "BE", region: "Flanders", city: "Ghent",
			browser: "Firefox", os: "Linux", device: "desktop", lang: "nl", scrn: "1920x1080"}
		if utm {
			s.utmSource, s.utmMedium, s.utmCampaign = goldenStr("news"), goldenStr("email"), goldenStr("launch")
		}
		return s
	}
	sf := func(day int, paths ...string) goldenSession {
		return goldenSession{day: day, paths: paths, country: "NL", region: "Utrecht", city: "Utrecht",
			browser: "Safari", os: "iOS", device: "mobile", lang: "fr", scrn: "390x844"}
	}
	ch := func(day int, utm bool, paths ...string) goldenSession {
		s := goldenSession{day: day, paths: paths, referrer: goldenStr("twitter.com"), country: "DE", region: "Bavaria", city: "Munich",
			browser: "Chrome", os: "Windows", device: "tablet", lang: "de", scrn: "1366x768"}
		if utm {
			s.utmSource, s.utmMedium, s.utmCampaign = goldenStr("tw"), goldenStr("social"), goldenStr("summer")
		}
		return s
	}
	google := goldenStr("google.com")
	return []goldenSession{
		ff(1, google, true, "/home", "/pricing"), ff(1, nil, true, "/home"), ff(2, google, false, "/home", "/blog", "/blog"),
		ff(2, nil, false, "/pricing"), ff(3, google, true, "/home"), ff(4, google, false, "/home", "/pricing", "/signup", "/signup", "/signup", "/about"),
		ff(3, google, false, "/home"),
		sf(1, "/home"), sf(3, "/blog", "/pricing"), sf(4, "/home"), sf(5, "/home", "/about", "/about"),
		ch(2, true, "/blog", "/home"), ch(5, false, "/home"),
	}
}()

// goldenDaily is the closed days the unfiltered daily series reads, seeded as raw events
// (goldenDailySite): four small days of 4, 3, 2 and 2 visitors (the key path and MCP withheld
// their per-visit metrics until D8, 21-10-2026) and a 6-visitor day whose duration and visible
// time were never measured (NULL).
var goldenDaily = []struct {
	date                     string
	visits                   int
	engaged, scroll, visible *float64
}{
	{"2026-07-01", 4, fptr(42), fptr(55), fptr(30)},
	{"2026-07-02", 3, fptr(12.5), fptr(40), fptr(20)},
	{"2026-07-03", 2, fptr(8), fptr(10), fptr(5)},
	{"2026-07-04", 6, nil, fptr(70), nil},
	{"2026-07-05", 2, fptr(20), fptr(60), fptr(25)},
}

func fptr(f float64) *float64 { return &f }

// goldenSite seeds the no-import site: Europe/Brussels, fixed created/last-event instants and the
// sessions above as raw events (the aggregate and every breakdown read events). The daily-series
// cases read goldenDailySite instead.
func goldenSite(t *testing.T, db *database.Client) (org string, site *database.Site) {
	t.Helper()
	first, _ := time.Parse("2006-01-02", goldenFrom)
	ensurePartitionsBack(t, db, monthsSince(first)+1)
	org = dbtesting.SeedOrg(t, db)
	s := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels',
		created_at = '2026-06-01T08:00:00Z', last_event_at = '2026-07-05T10:03:00Z' WHERE id = $1`, s.ID); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, s.ID)
	})
	for i, gs := range goldenSessions {
		session := fmt.Sprintf("golden%026d", i)
		at := time.Date(2026, 7, gs.day, 8, 0, 0, 0, time.UTC).Add(time.Duration(i) * 10 * time.Minute)
		for j, path := range gs.paths {
			if _, err := db.DB().Exec(`
				INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, region, city,
					browser, os, device_type, language, screen_resolution, utm_source, utm_medium, utm_campaign,
					timestamp, excluded)
				VALUES ($1, $2, $3, 'pageview', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, false)`,
				uuid.New().String(), s.ID, session, path, gs.referrer, gs.country, gs.region, gs.city,
				gs.browser, gs.os, gs.device, gs.lang, gs.scrn, gs.utmSource, gs.utmMedium, gs.utmCampaign,
				at.Add(time.Duration(j)*time.Minute)); err != nil {
				t.Fatalf("insert event: %v", err)
			}
		}
	}
	site, err := db.GetSiteByID(context.Background(), s.ID)
	if err != nil || site == nil {
		t.Fatalf("reload site: %v", err)
	}
	return org, site
}

// goldenDailySite seeds the site the daily-series cases read: same timezone and instants as
// goldenSite, and goldenDaily's days as raw events (single-pageview visits, so every day bounces
// 100 %). Its own site so the daily cases stay independent of goldenSite's sessions. The unfiltered
// day series computes every past day from raw events since the dashboard rollups were retired
// (PUL-17 Phase 2); until then these days were confirmed dashboard_daily rows (and frozen
// daily_stats rows before D2), which could hold numbers no real day has (one had more visitors
// than pageviews). The five daily-series goldens were re-recorded from this fixture on 11-10-2026;
// every other golden still holds the pre-M4 bytes.
func goldenDailySite(t *testing.T, db *database.Client) (org string, site *database.Site) {
	t.Helper()
	org = dbtesting.SeedOrg(t, db)
	s := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels',
		created_at = '2026-06-01T08:00:00Z', last_event_at = '2026-07-05T10:03:00Z' WHERE id = $1`, s.ID); err != nil {
		t.Fatalf("daily site setup: %v", err)
	}
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range goldenDaily {
		day, err := time.ParseInLocation("2006-01-02", d.date, brussels)
		if err != nil {
			t.Fatal(err)
		}
		dbtesting.SeedDayVisits(t, db, s.ID, day.Add(12*time.Hour), dbtesting.DayVisits{
			Visits: d.visits, EngagedDuration: d.engaged, ScrollDepth: d.scroll, VisibleDuration: d.visible,
		})
	}
	site, err = db.GetSiteByID(context.Background(), s.ID)
	if err != nil || site == nil {
		t.Fatalf("reload daily site: %v", err)
	}
	return org, site
}

// monthsSince is how many calendar months t lies before the current month: how far back the events
// partitions must reach for a fixed date.
func monthsSince(t time.Time) int {
	now := time.Now().UTC()
	return (now.Year()-t.Year())*12 + int(now.Month()) - int(t.Month())
}

// goldenKey is the API key every REST golden authenticates as: fixed, so /me is stable.
func goldenKey(org, siteID string) *database.APIKey {
	return &database.APIKey{
		ID: "golden-key", OrganizationID: org, Name: "Golden key", KeyLast4: "g0ld", RoleID: testRole,
		SiteIDs: []string{siteID}, ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// goldenRouter mounts the key surface and the member exports as main.go does, with the credential
// placed by a stand-in for the auth middleware (the goldens are about bodies, not authentication).
func goldenRouter(db *database.Client, org string, key *database.APIKey, rt RealtimeReader) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	pub := r.Group("/api/public/v1")
	pub.Use(func(c *gin.Context) { c.Set(ctxAPIKey, key); c.Next() })
	pub.GET("/me", APIKeyMeHandler(db))
	pub.GET("/sites", APIKeyListSitesHandler(db))
	pub.GET("/sites/:id/stats", APIKeyStatsHandler(db))
	pub.GET("/sites/:id/realtime", APIKeyRealtimeHandler(db, rt))
	pub.GET("/sites/:id/export/daily", APIKeyExportDailyHandler(db))
	pub.GET("/sites/:id/export/pages", APIKeyExportPagesHandler(db))
	pub.GET("/sites/:id/breakdown", APIKeyBreakdownHandler(db))

	member := r.Group("/api/v1")
	member.Use(setOrg(org))
	member.GET("/sites/:id/export/daily", ExportDailyHandler(db))
	member.GET("/sites/:id/export/pages", ExportPagesHandler(db))
	return r
}

// goldenCase is one recorded response.
type goldenCase struct {
	name string
	// rest is a path on goldenRouter; tool/args an MCP call.
	rest string
	tool string
	args map[string]any
	// dailySeries cases read goldenDailySite (the unfiltered day series' closed days).
	dailySeries bool
}

func goldenCases() []goldenCase {
	rng := "from=" + goldenFrom + "&to=" + goldenTo
	cases := []goldenCase{
		{name: "rest_me", rest: "/api/public/v1/me"},
		{name: "rest_sites", rest: "/api/public/v1/sites"},
		{name: "rest_stats", rest: "/api/public/v1/sites/{{site}}/stats?" + rng},
		{name: "rest_stats_filtered", rest: "/api/public/v1/sites/{{site}}/stats?" + rng + "&filter=browser==Firefox"},
		{name: "rest_stats_filtered_small", rest: "/api/public/v1/sites/{{site}}/stats?" + rng + "&filter=browser==Chrome"},
		{name: "rest_realtime", rest: "/api/public/v1/sites/{{site}}/realtime"},
	}
	for _, dim := range publicv1.BreakdownDimensions() {
		cases = append(cases, goldenCase{name: "rest_breakdown_" + dim, rest: "/api/public/v1/sites/{{site}}/breakdown?dimension=" + dim + "&" + rng})
	}
	cases = append(cases, goldenCase{name: "rest_breakdown_page_filtered", rest: "/api/public/v1/sites/{{site}}/breakdown?dimension=page&" + rng + "&filter=country==BE"})
	for _, f := range []string{"json", "csv"} {
		cases = append(cases,
			goldenCase{name: "key_export_daily_" + f, rest: "/api/public/v1/sites/{{site}}/export/daily?" + rng + "&format=" + f, dailySeries: true},
			goldenCase{name: "key_export_pages_" + f, rest: "/api/public/v1/sites/{{site}}/export/pages?" + rng + "&format=" + f},
			goldenCase{name: "key_export_pages_filtered_" + f, rest: "/api/public/v1/sites/{{site}}/export/pages?" + rng + "&format=" + f + "&filter=browser==Firefox"},
			goldenCase{name: "member_export_daily_" + f, rest: "/api/v1/sites/{{site}}/export/daily?" + rng + "&format=" + f, dailySeries: true},
			goldenCase{name: "member_export_pages_" + f, rest: "/api/v1/sites/{{site}}/export/pages?" + rng + "&format=" + f},
		)
	}
	mcpRange := func(extra map[string]any) map[string]any {
		args := map[string]any{"site_id": "{{site}}", "from": goldenFrom, "to": goldenTo}
		for k, v := range extra {
			args[k] = v
		}
		return args
	}
	cases = append(cases,
		goldenCase{name: "mcp_get_stats", tool: "get_stats", args: mcpRange(nil)},
		goldenCase{name: "mcp_get_stats_filtered", tool: "get_stats", args: mcpRange(map[string]any{"filters": []string{"browser==Firefox"}})},
		goldenCase{name: "mcp_get_stats_filtered_small", tool: "get_stats", args: mcpRange(map[string]any{"filters": []string{"browser==Chrome"}})},
		goldenCase{name: "mcp_get_daily_series", tool: "get_daily_series", args: mcpRange(nil), dailySeries: true},
	)
	for _, dim := range publicv1.BreakdownDimensions() {
		cases = append(cases, goldenCase{name: "mcp_get_breakdown_" + dim, tool: "get_breakdown", args: mcpRange(map[string]any{"dimension": dim})})
	}
	return cases
}

// goldenMCP is an MCP client session against the real tools over the real store.
func goldenMCP(t *testing.T, db *database.Client, key *database.APIKey, rt RealtimeReader) (*mcp.ClientSession, *miniredis.Miniredis) {
	t.Helper()
	token, _, _, _ := apikey.Generate(apikey.PrefixLive)
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	r := gin.New()
	MountMCP(r, MCPDeps{
		Store: db, Keys: &mcpKeyStore{key: key}, Redis: rc, Quota: stubBilling{plan: "free"},
		Usage: &mcpUsageRecorder{}, Realtime: rt, Docs: fakeDocs{},
		BaseURL: "https://pulse-api.ciphera.net", Version: "test",
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	c := mcp.NewClient(&mcp.Implementation{Name: "pulse-golden", Version: "0"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: token, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, mr
}

// goldenResponse is what a golden records: the status, the X-Pulse-* headers and the body.
type goldenResponse struct {
	status  int
	headers []string // "Name: value", sorted
	body    []byte
}

func (g goldenResponse) encode() []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "status: %d\n", g.status)
	for _, h := range g.headers {
		b.WriteString(h + "\n")
	}
	b.WriteString("\n")
	b.Write(g.body)
	return b.Bytes()
}

func decodeGolden(t *testing.T, raw []byte) goldenResponse {
	t.Helper()
	head, body, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		t.Fatalf("malformed golden")
	}
	var g goldenResponse
	lines := strings.Split(string(head), "\n")
	if _, err := fmt.Sscanf(lines[0], "status: %d", &g.status); err != nil {
		t.Fatalf("malformed golden status %q: %v", lines[0], err)
	}
	g.headers = append(g.headers, lines[1:]...)
	g.body = body
	return g
}

// pulseHeaders lists a response's X-Pulse-* headers as sorted "Name: value" lines.
func pulseHeaders(h http.Header) []string {
	var out []string
	for name, vals := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "X-Pulse-") {
			for _, v := range vals {
				out = append(out, http.CanonicalHeaderKey(name)+": "+v)
			}
		}
	}
	sort.Strings(out)
	return out
}

// placeholders replaces the seeded rows' random ids so a golden is stable across runs.
func placeholders(b []byte, site *database.Site, org string) []byte {
	b = bytes.ReplaceAll(b, []byte(site.ID), []byte("{{site}}"))
	return bytes.ReplaceAll(b, []byte(org), []byte("{{org}}"))
}

func recordGoldenCase(t *testing.T, gc goldenCase, router *gin.Engine, session *mcp.ClientSession, mr *miniredis.Miniredis, site *database.Site, org string) goldenResponse {
	t.Helper()
	if gc.rest != "" {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, strings.ReplaceAll(gc.rest, "{{site}}", site.ID), nil))
		return goldenResponse{status: w.Code, headers: pulseHeaders(w.Header()), body: placeholders(w.Body.Bytes(), site, org)}
	}
	// * The per-second burst budget is not what this test is about: every call starts on a fresh
	// * meter.
	mr.FlushAll()
	args := map[string]any{}
	for k, v := range gc.args {
		if v == "{{site}}" {
			v = site.ID
		}
		args[k] = v
	}
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: gc.tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", gc.name, err)
	}
	status := http.StatusOK
	if res.IsError {
		status = http.StatusInternalServerError
	}
	// * Content[1] is the serialized structured output, byte for byte what the tool marshalled
	// * (addMCPTool); Content[0] is the human summary.
	var body []byte
	if len(res.Content) == 2 {
		if tc, ok := res.Content[1].(*mcp.TextContent); ok {
			body = []byte(tc.Text)
		}
	}
	if body == nil {
		t.Fatalf("%s: no structured output text (error=%v): %+v", gc.name, res.IsError, res.Content)
	}
	return goldenResponse{status: status, body: placeholders(body, site, org)}
}

// TestPublicContractGoldensWithoutAnImport is gate 2: every public surface, for a site with no
// imported history, answers exactly its pre-M4 bytes once M4's added keys are removed.
//
// MUTATION CHECKS: rename or drop any pre-existing field, reorder two keys, change a CSV column, or
// emit any new key or X-Pulse-* header other than the ones goldenAddedKeys/goldenAddedHeaderPrefix
// name, and the matching case goes red.
func TestPublicContractGoldensWithoutAnImport(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site := goldenSite(t, db)
	if site.ImportThrough != nil {
		t.Fatalf("the golden site must have no import")
	}
	key := goldenKey(org, site.ID)
	rt := &mockRealtime{count: 7, pages: []realtime.PageVisitors{{Path: "/home", Visitors: 5}, {Path: "/blog", Visitors: 2}}}
	router := goldenRouter(db, org, key, rt)
	session, mr := goldenMCP(t, db, key, rt)
	dailyOrg, dailySite := goldenDailySite(t, db)
	dailyKey := goldenKey(dailyOrg, dailySite.ID)
	dailyRouter := goldenRouter(db, dailyOrg, dailyKey, rt)
	dailySession, dailyMR := goldenMCP(t, db, dailyKey, rt)

	if *updatePublicGoldens {
		if err := os.MkdirAll(goldenDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, gc := range goldenCases() {
		t.Run(gc.name, func(t *testing.T) {
			r, sess, m, st, o := router, session, mr, site, org
			if gc.dailySeries {
				r, sess, m, st, o = dailyRouter, dailySession, dailyMR, dailySite, dailyOrg
			}
			got := recordGoldenCase(t, gc, r, sess, m, st, o)
			path := filepath.Join(goldenDir, gc.name+".golden")
			if *updatePublicGoldens {
				// * Record what the comparison below compares: the code under test emits M4's keys
				// * and headers now, and a golden holds the shape without them (the pre-M4 bytes,
				// * or for a re-recorded case the same shape from today's code).
				rec := goldenResponse{status: got.status, headers: withoutAddedHeaders(got.headers), body: got.body}
				if json.Valid(rec.body) && gc.tool == "" {
					stripped, err := stripJSONPaths(rec.body, goldenAddedKeys)
					if err != nil {
						t.Fatalf("strip: %v", err)
					}
					rec.body = stripped
				}
				if err := os.WriteFile(path, rec.encode(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden: %v", err)
			}
			want := decodeGolden(t, raw)
			if got.status != want.status {
				t.Fatalf("status %d, golden %d\nbody: %s", got.status, want.status, got.body)
			}
			if gotH := withoutAddedHeaders(got.headers); strings.Join(gotH, "\n") != strings.Join(want.headers, "\n") {
				t.Errorf("X-Pulse-* headers changed:\n got  %q\n want %q", gotH, want.headers)
			}
			body := got.body
			if json.Valid(body) && gc.tool == "" {
				stripped, err := stripJSONPaths(body, goldenAddedKeys)
				if err != nil {
					t.Fatalf("strip: %v", err)
				}
				body = stripped
			}
			if !bytes.Equal(body, want.body) {
				t.Errorf("body changed once M4's added keys are removed:\n got  %s\n want %s", body, want.body)
			}
		})
	}
}

func withoutAddedHeaders(h []string) []string {
	out := []string{}
	for _, line := range h {
		if !strings.HasPrefix(line, goldenAddedHeaderPrefix) {
			out = append(out, line)
		}
	}
	return out
}

// ─── An order-preserving JSON path remover ───────────────────────────────────
//
// encoding/json cannot remove a key and give back the same bytes: a map loses the key order. This
// parses into an ordered tree (numbers kept as their literal text) and re-encodes it compactly with
// the same escaping encoding/json — and so gin's c.JSON and the MCP wrapper — applies.

type ojNode struct {
	kind   byte // '{', '[', or 0 for a scalar
	keys   []string
	vals   []*ojNode
	scalar json.RawMessage
}

func parseOJ(dec *json.Decoder) (*ojNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		n := &ojNode{kind: byte(v)}
		for dec.More() {
			if v == '{' {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				n.keys = append(n.keys, k.(string))
			}
			child, err := parseOJ(dec)
			if err != nil {
				return nil, err
			}
			n.vals = append(n.vals, child)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return n, nil
	case json.Number:
		return &ojNode{scalar: json.RawMessage(v.String())}, nil
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return &ojNode{scalar: raw}, nil
	}
}

func (n *ojNode) remove(path []string) {
	if len(path) == 0 || n == nil {
		return
	}
	switch n.kind {
	case '[':
		if path[0] == "*" {
			for _, v := range n.vals {
				v.remove(path[1:])
			}
		}
	case '{':
		for i := 0; i < len(n.keys); i++ {
			if n.keys[i] != path[0] {
				continue
			}
			if len(path) == 1 {
				n.keys = append(n.keys[:i], n.keys[i+1:]...)
				n.vals = append(n.vals[:i], n.vals[i+1:]...)
				i--
				continue
			}
			n.vals[i].remove(path[1:])
		}
	}
}

func (n *ojNode) encode(b *bytes.Buffer) {
	switch n.kind {
	case '{':
		b.WriteByte('{')
		for i, k := range n.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			b.Write(kb)
			b.WriteByte(':')
			n.vals[i].encode(b)
		}
		b.WriteByte('}')
	case '[':
		b.WriteByte('[')
		for i, v := range n.vals {
			if i > 0 {
				b.WriteByte(',')
			}
			v.encode(b)
		}
		b.WriteByte(']')
	default:
		b.Write(n.scalar)
	}
}

// stripJSONPaths removes paths from a JSON document and re-encodes it compactly. A trailing newline
// (none of these surfaces writes one, but a golden must not depend on it) is preserved.
func stripJSONPaths(body []byte, paths [][]string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	root, err := parseOJ(dec)
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		root.remove(p)
	}
	var b bytes.Buffer
	root.encode(&b)
	if bytes.HasSuffix(body, []byte("\n")) {
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// The remover must give back the bytes encoding/json wrote when there is nothing to remove, or a
// green golden would prove nothing.
func TestStripJSONPathsIsTheIdentityWithNothingToRemove(t *testing.T) {
	for _, v := range []any{
		map[string]any{"b": 1, "a": []any{1.5, "x<y>&", nil, true}, "c": map[string]any{}},
		[]any{},
		publicv1.StatsEnvelope{Meta: publicv1.Meta{Range: &publicv1.Range{From: "2026-07-01", To: "2026-07-07", Timezone: "Europe/Brussels"}}},
	} {
		body, _ := json.Marshal(v)
		got, err := stripJSONPaths(body, [][]string{{"nope"}, {"*", "nope"}})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, body) {
			t.Errorf("identity broke:\n got  %s\n want %s", got, body)
		}
	}
	got, err := stripJSONPaths([]byte(`{"meta":{"range":null,"imported":{"included":false}},"data":{"rows":[{"value":"a","instrument":"measured"}]}}`), goldenAddedKeys)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"meta":{"range":null},"data":{"rows":[{"value":"a"}]}}`; string(got) != want {
		t.Errorf("strip = %s, want %s", got, want)
	}
}
