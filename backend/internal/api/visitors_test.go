package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * Tests for the Visitors surface (an internal note).
// *
// * The first three need no database: they are structural pins on where these endpoints
// * may be mounted, and they are the ones that matter most, because the failure they
// * prevent is silent and permanent.

// TestVisitorsAreNotOnThePublicShareSurface pins §4.5's first exclusion.
//
// The anonymous share group is readable by anybody holding the link, and Pulse runs a
// LIVE PUBLIC DEMO through it. A visitor endpoint there would publish one row per person.
// This asserts against gin's ACTUAL registered routes after the real constructor runs —
// not against PublicSharePaths, which is the list the code itself reads and would
// therefore agree with any mistake.
func TestVisitorsAreNotOnThePublicShareSurface(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := NewPublicShareGroup(r, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	// The production list (PUL-34), demo routes included: the demo is public too.
	registerPublicShareRoutes(g, (*redis.Client)(nil), &config.Config{}, (*database.Client)(nil), shareTestSites(), productionShareList(t))

	for _, route := range r.Routes() {
		if strings.Contains(route.Path, "visitor") {
			t.Errorf("a visitor-grain route is mounted on the ANONYMOUS share surface: %s %s\n"+
				"Every row of that surface is readable by anybody with the share link, and a row here is one person. "+
				"If this was deliberate it is a privacy decision, not a routing one — see routes.go's PublicShareRoutes comment.",
				route.Method, route.Path)
		}
	}
}

// TestPublicShareRoutesStructIsStillExactlyFive became TestCustomerShareLinksAreServedExactlyTheirFiveEndpoints
// (public_share_routes_test.go) when the closed struct became a page-tagged list (PUL-34): the mutation it
// guarded (a customer's link served one more endpoint) now fails there.

// TestVisitorsAreMountedOnlyOnTheProtectedGroup reads cmd/server/main.go and asserts that
// every registration mentioning a visitors path is a StatsRoute — i.e. on `protected`,
// behind AuthMiddleware/RequireAuth/EnsureMembership/CSRF — and never on the anonymous
// share group or the API-key Public Read API.
//
// A source scan rather than a route walk because main.go registers the Public Read API
// inline; there is no constructor a test could replay. It is the same discipline as
// TestOnlyShareHandlersUseVerifySiteAccess: the property is stated where a future edit
// would have to break it.
func TestVisitorsAreMountedOnlyOnTheProtectedGroup(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}

	found := 0
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") || !strings.Contains(trimmed, "/visitors") {
			continue
		}
		if !strings.Contains(trimmed, "api.StatsRoute(") {
			t.Errorf("a visitors route is registered outside the protected stats group:\n  %s\n"+
				"Visitor-grain reads belong on `protected` only — never publicAPI (Public Read API) "+
				"and never the anonymous share group.", trimmed)
			continue
		}
		if strings.Contains(trimmed, "publicAPI") || strings.Contains(trimmed, "public.GET") {
			t.Errorf("visitors route on a public group: %s", trimmed)
		}
		found++
	}
	// The 4 of §4, plus the Visitors page's strip (/sites/:id/visitors/summary, 20-11-2026): counts only, but it
	// reads the same per-visitor rows, so it stays on `protected` with them.
	if found != 5 {
		t.Errorf("found %d visitors routes in main.go, want the 4 of §4 and the strip — a missing one means this "+
			"test stopped watching an endpoint, not that the endpoint is safe", found)
	}
}

// ---------------------------------------------------------------------------
// DB-backed behaviour. These need TEST_DATABASE_URL and a MIGRATED database
// (dbtesting.OpenDB self-skips without one).
// ---------------------------------------------------------------------------

// visitorFixture is a site with the toggle on, plus the router the tests drive.
type visitorFixture struct {
	db     *database.Client
	site   *database.Site
	org    string
	router *gin.Engine
}

func newVisitorFixture(t *testing.T, tracker VisitorRealtimeReader) *visitorFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	// SeedSite writes only the NOT NULL minimum, so the collection settings and the
	// toggle are set explicitly here — a test that relied on column defaults would be
	// asserting about the schema's defaults rather than about this surface.
	if _, err := db.DB().Exec(`
		UPDATE sites SET visitor_views_enabled = true, timezone = 'UTC',
			collect_page_paths = true, collect_referrers = true, collect_device_info = true,
			collect_geo_data = 'full', collect_screen_resolution = true, collect_audience_data = true
		WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("enable visitor views: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	r := gin.New()
	r.Use(setOrg(org))
	r.GET("/sites/:id/visitors", GetVisitorsHandler(db, tracker))
	r.GET("/sites/:id/visitors/:key", GetVisitorProfileHandler(db, tracker))
	r.GET("/sites/:id/visitors/:key/visits", GetVisitorVisitsHandler(db))
	r.GET("/sites/:id/visitors/:key/visits/:visitKey/events", GetVisitEventsHandler(db))

	return &visitorFixture{db: db, site: site, org: org, router: r}
}

func (f *visitorFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// eventSpec is one row to insert. Zero values mean "leave the column NULL/default".
type eventSpec struct {
	sessionID string
	visitorID string
	at        time.Time
	name      string
	path      string
	country   string
	region    string
	city      string
	props     string
	verdictID string
}

// ensureEventPartition creates the monthly partition a fixture row needs.
//
// It does NOT use create_monthly_partition(N), the idiom the cerberus tests use, because
// that function computes its month from CURRENT_DATE. These fixtures are anchored to the
// IDENTITY EPOCH (a fixed instant in August 2026), so a run in any later month would ask
// for a partition nobody created and fail with "no partition of relation events found for
// row" — a failure about the calendar, not about the surface. Naming matches migration
// 063's convention exactly so the two cannot produce different tables for one month.
func ensureEventPartition(t *testing.T, db *database.Client, when time.Time) {
	t.Helper()
	start := time.Date(when.UTC().Year(), when.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	name := fmt.Sprintf("events_y%dm%02d", start.Year(), int(start.Month()))
	if _, err := db.DB().Exec(fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s PARTITION OF events FOR VALUES FROM ('%s') TO ('%s')`,
		name, start.Format("2006-01-02"), end.Format("2006-01-02"))); err != nil {
		t.Fatalf("ensure partition %s: %v", name, err)
	}
}

func (f *visitorFixture) insert(t *testing.T, specs ...eventSpec) {
	t.Helper()
	for _, s := range specs {
		ensureEventPartition(t, f.db, s.at)
		name := s.name
		if name == "" {
			name = "pageview"
		}
		p := s.path
		if p == "" {
			p = "/"
		}
		props := s.props
		if props == "" {
			props = "{}"
		}
		var visitorID, country, region, city, verdict any
		if s.visitorID != "" {
			visitorID = s.visitorID
		}
		if s.country != "" {
			country = s.country
		}
		if s.region != "" {
			region = s.region
		}
		if s.city != "" {
			city = s.city
		}
		if s.verdictID != "" {
			verdict = s.verdictID
		}
		if _, err := f.db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type,
				browser, os, language, screen_resolution, referrer, timezone,
				country, region, city, properties, timestamp, cerberus_verdict_id, excluded)
			VALUES ($1,$2,$3,$4,$5,$6,'desktop','Firefox','Linux','en-US','1920x1080','https://google.com/','Europe/Brussels',
				$7,$8,$9,$10::jsonb,$11,$12,false)`,
			uuid.New().String(), f.site.ID, s.sessionID, visitorID, name, p,
			country, region, city, props, s.at, verdict); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
}

// afterFloor returns an instant safely inside the identity era, so a fixture's rows are
// never silently clamped away by the range floor the surface applies.
func afterFloor(offset time.Duration) time.Time {
	return database.VisitorIdentityEpoch.Add(time.Hour).Add(offset)
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
		t.Fatalf("decode body (%d): %v\n%s", w.Code, err, w.Body.String())
	}
}

// rangeQuery spans the whole identity era to today, so a test's assertion is about the
// behaviour under test and not about which window it happened to pick.
func rangeQuery() string {
	return fmt.Sprintf("?start_date=%s&end_date=%s",
		database.VisitorIdentityEpoch.Format("2006-01-02"),
		time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02"))
}

// TestVisitorsToggleOffIs403 pins D2: the gate is a 403 with a code, not an empty list.
//
// The distinction is the whole point. An empty 200 would tell a site owner "nobody has
// visited", which is a false statement about their traffic; the truth is "you have not
// turned this on", and only a 403 can say it.
func TestVisitorsToggleOffIs403(t *testing.T) {
	f := newVisitorFixture(t, nil)
	f.insert(t, eventSpec{sessionID: strings.Repeat("a", 32), visitorID: strings.Repeat("b", 32), at: afterFloor(0)})

	if _, err := f.db.DB().Exec(`UPDATE sites SET visitor_views_enabled = false WHERE id = $1`, f.site.ID); err != nil {
		t.Fatalf("disable: %v", err)
	}

	paths := []string{
		"/sites/" + f.site.ID + "/visitors",
		"/sites/" + f.site.ID + "/visitors/" + strings.Repeat("b", 32),
		"/sites/" + f.site.ID + "/visitors/" + strings.Repeat("b", 32) + "/visits",
		"/sites/" + f.site.ID + "/visitors/" + strings.Repeat("b", 32) + "/visits/" + strings.Repeat("a", 32) + ":1/events",
	}
	for _, p := range paths {
		w := f.get(t, p+rangeQuery())
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403 — the toggle must refuse, never answer emptily", p, w.Code)
		}
		var body map[string]string
		decodeBody(t, w, &body)
		if body["error"] != "visitor_views_disabled" {
			t.Errorf("%s: error = %q, want visitor_views_disabled", p, body["error"])
		}
	}
}

// TestVisitorsUnknownSortIs400 pins the sort contract (§3): explicit allowlist, and an
// unknown value is a REFUSAL. Rybbit silently falls back to last_seen; a caller who asked
// for a sort that does not exist then reads a differently-ordered list believing it is
// what they asked for.
func TestVisitorsUnknownSortIs400(t *testing.T) {
	f := newVisitorFixture(t, nil)

	for _, sort := range []string{"duration", "visitor_key", "", "last_seen; DROP TABLE events", "LAST_SEEN"} {
		w := f.get(t, "/sites/"+f.site.ID+"/visitors"+rangeQuery()+"&sort="+url.QueryEscape(sort))
		if w.Code != http.StatusBadRequest {
			t.Errorf("sort=%q: got %d, want 400 (no silent fallback)", sort, w.Code)
		}
	}
	for sort := range database.VisitorSortColumns {
		w := f.get(t, "/sites/"+f.site.ID+"/visitors"+rangeQuery()+"&sort="+url.QueryEscape(sort))
		if w.Code != http.StatusOK {
			t.Errorf("sort=%q: got %d, want 200 — the allowlist must actually admit its own members: %s", sort, w.Code, w.Body.String())
		}
	}
}

// TestVisitorsRangeIsClampedToTheIdentityFloor pins D4.
//
// The failure it prevents is not an error, it is a WRONG ANSWER THAT LOOKS RIGHT: before
// the epoch every row has visitor_id NULL, the COALESCE falls back to session_id, and
// per-DAY identities render under a per-MONTH label. So a pre-epoch row must not appear,
// and range_floor must say where the answer really begins.
func TestVisitorsRangeIsClampedToTheIdentityFloor(t *testing.T) {
	f := newVisitorFixture(t, nil)

	preEpoch := database.VisitorIdentityEpoch.Add(-72 * time.Hour)
	f.insert(t,
		eventSpec{sessionID: strings.Repeat("1", 32), at: preEpoch},                                          // no visitor_id: the pre-rebuild shape
		eventSpec{sessionID: strings.Repeat("2", 32), visitorID: strings.Repeat("d", 32), at: afterFloor(0)}, //
	)

	w := f.get(t, "/sites/"+f.site.ID+"/visitors?start_date=2026-01-01&end_date="+time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02"))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Visitors   []database.VisitorListRow `json:"visitors"`
		Total      int                       `json:"total"`
		RangeFloor string                    `json:"range_floor"`
	}
	decodeBody(t, w, &body)

	if body.RangeFloor != database.VisitorIdentityEpoch.UTC().Format(time.RFC3339) {
		t.Errorf("range_floor = %q, want the identity epoch %q", body.RangeFloor, database.VisitorIdentityEpoch.UTC().Format(time.RFC3339))
	}
	if body.Total != 1 {
		t.Errorf("total = %d, want 1 — the pre-epoch session leaked past the floor", body.Total)
	}
	for _, v := range body.Visitors {
		if v.VisitorKey == strings.Repeat("1", 32) {
			t.Error("a pre-epoch session_id appeared as a visitor: its identity is per-DAY and would be labelled per-MONTH")
		}
		if v.FirstSeen.Before(database.VisitorIdentityEpoch) {
			t.Errorf("visitor %s first_seen %s is before the floor", v.VisitorKey, v.FirstSeen)
		}
	}
}

// TestVisitorsExcludeCerberusConvictedSessions pins the standard visibility predicate.
//
// Cerberus convicts at SESSION granularity, so this uses a visitor with TWO sessions and
// convicts one: the visitor must still appear, with only the clean session's pageviews
// counted. A test that convicted the visitor's only session would pass just as well
// against a query that dropped the whole visitor for the wrong reason.
func TestVisitorsExcludeCerberusConvictedSessions(t *testing.T) {
	f := newVisitorFixture(t, nil)

	verdictID := uuid.New().String()
	if _, err := f.db.DB().Exec(`
		INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength,
			evidence_from, evidence_to, enforce_from, promoted_at, expires_at)
		VALUES ($1,'session',$2,$3,'enforcing','conclusive',
			$4,$4,$5,$4,$6)`,
		verdictID, strings.Repeat("9", 32), f.site.ID,
		afterFloor(0), afterFloor(-time.Hour), afterFloor(720*time.Hour)); err != nil {
		t.Fatalf("insert verdict: %v", err)
	}
	t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM cerberus_verdicts WHERE id = $1`, verdictID) })

	vkey := strings.Repeat("e", 32)
	f.insert(t,
		eventSpec{sessionID: strings.Repeat("8", 32), visitorID: vkey, at: afterFloor(0), path: "/clean"},
		eventSpec{sessionID: strings.Repeat("8", 32), visitorID: vkey, at: afterFloor(time.Minute), path: "/clean-2"},
		eventSpec{sessionID: strings.Repeat("9", 32), visitorID: vkey, at: afterFloor(2 * time.Minute), path: "/convicted", verdictID: verdictID},
	)

	w := f.get(t, "/sites/"+f.site.ID+"/visitors"+rangeQuery())
	var body struct {
		Visitors []database.VisitorListRow `json:"visitors"`
	}
	decodeBody(t, w, &body)

	if len(body.Visitors) != 1 {
		t.Fatalf("got %d visitors, want 1: %s", len(body.Visitors), w.Body.String())
	}
	if got := body.Visitors[0].Pageviews; got != 2 {
		t.Errorf("pageviews = %d, want 2 — the convicted session's pageview is visible", got)
	}
	if got := body.Visitors[0].Visits; got != 1 {
		t.Errorf("visits = %d, want 1 — the convicted session counted as a visit", got)
	}

	// The trail must refuse the convicted session outright, not merely omit it from counts.
	w = f.get(t, "/sites/"+f.site.ID+"/visitors/"+vkey+"/visits/"+strings.Repeat("9", 32)+":1/events"+rangeQuery())
	var trail struct {
		Events []database.VisitEvent `json:"events"`
		Total  int                   `json:"total"`
	}
	decodeBody(t, w, &trail)
	if trail.Total != 0 {
		t.Errorf("convicted session's trail returned %d events, want 0", trail.Total)
	}
}

// TestVisitorsMonthStraddleIsOneRowPerMonth pins the design-level month decision (§3).
//
// visitor_id rotates per site-local month, so the SAME person is genuinely two identities
// across a boundary and the surface must say so rather than pretend to a continuity it
// cannot have. One row per (visitor, month), each labelled with its month.
func TestVisitorsMonthStraddleIsOneRowPerMonth(t *testing.T) {
	f := newVisitorFixture(t, nil)

	augustKey := strings.Repeat("a", 31) + "1"
	septemberKey := strings.Repeat("a", 31) + "2"
	septemberDay := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC)
	f.insert(t,
		eventSpec{sessionID: strings.Repeat("3", 32), visitorID: augustKey, at: afterFloor(0)},
		eventSpec{sessionID: strings.Repeat("4", 32), visitorID: septemberKey, at: septemberDay},
	)

	w := f.get(t, "/sites/"+f.site.ID+"/visitors?start_date=2026-08-26&end_date=2026-09-30&sort=first_seen&order=asc")
	var body struct {
		Visitors []database.VisitorListRow `json:"visitors"`
		Total    int                       `json:"total"`
	}
	decodeBody(t, w, &body)

	if body.Total != 2 {
		t.Fatalf("total = %d, want 2 (one row per identity-month): %s", body.Total, w.Body.String())
	}
	wantMonths := map[string]string{augustKey: "2026-08", septemberKey: "2026-09"}
	for _, v := range body.Visitors {
		want, ok := wantMonths[v.VisitorKey]
		if !ok {
			t.Errorf("unexpected visitor %s", v.VisitorKey)
			continue
		}
		if v.Month != want {
			t.Errorf("visitor %s month = %q, want %q", v.VisitorKey, v.Month, want)
		}
	}
}

// TestVisitEventsRefuseAnotherVisitorsSession pins the authorization inside visit_key.
//
// visit_key is documented as opaque, but opacity is a client-side courtesy. A caller who
// swaps the session half for a session belonging to a DIFFERENT visitor of the same site
// must get nothing — the query filters on the visitor key too.
func TestVisitEventsRefuseAnotherVisitorsSession(t *testing.T) {
	f := newVisitorFixture(t, nil)

	mine, theirs := strings.Repeat("c", 32), strings.Repeat("f", 32)
	mySession, theirSession := strings.Repeat("5", 32), strings.Repeat("6", 32)
	f.insert(t,
		eventSpec{sessionID: mySession, visitorID: mine, at: afterFloor(0), path: "/mine"},
		eventSpec{sessionID: theirSession, visitorID: theirs, at: afterFloor(time.Minute), path: "/theirs"},
	)

	// Sanity: my own trail is readable, so a zero below means refusal and not an empty fixture.
	w := f.get(t, "/sites/"+f.site.ID+"/visitors/"+mine+"/visits/"+mySession+":1/events"+rangeQuery())
	var ownTrail struct {
		Total int `json:"total"`
	}
	decodeBody(t, w, &ownTrail)
	if ownTrail.Total != 1 {
		t.Fatalf("own trail total = %d, want 1: %s", ownTrail.Total, w.Body.String())
	}

	w = f.get(t, "/sites/"+f.site.ID+"/visitors/"+mine+"/visits/"+theirSession+":1/events"+rangeQuery())
	var crossed struct {
		Events []database.VisitEvent `json:"events"`
		Total  int                   `json:"total"`
	}
	decodeBody(t, w, &crossed)
	if crossed.Total != 0 || len(crossed.Events) != 0 {
		t.Errorf("reading another visitor's session through an edited visit_key returned %d events — "+
			"the visitor key must be part of the WHERE clause, not just the session id", crossed.Total)
	}
}

// TestVisitorGeoRespectsCollectGeoDataLevels pins D7 against the likeliest plausible bug:
// collect_geo_data is a THREE-VALUED string, not a boolean, and "country" must not leak
// region or city.
func TestVisitorGeoRespectsCollectGeoDataLevels(t *testing.T) {
	f := newVisitorFixture(t, nil)
	vkey := strings.Repeat("7", 32)
	f.insert(t, eventSpec{sessionID: strings.Repeat("b", 32), visitorID: vkey, at: afterFloor(0),
		country: "BE", region: "Flanders", city: "Ghent"})

	cases := []struct {
		level                       string
		wantCountry, wantRegionCity bool
	}{
		{"full", true, true},
		{"country", true, false},
		{"none", false, false},
	}
	for _, tc := range cases {
		if _, err := f.db.DB().Exec(`UPDATE sites SET collect_geo_data = $1 WHERE id = $2`, tc.level, f.site.ID); err != nil {
			t.Fatalf("set geo level: %v", err)
		}
		w := f.get(t, "/sites/"+f.site.ID+"/visitors"+rangeQuery())
		var body struct {
			Visitors []database.VisitorListRow `json:"visitors"`
		}
		decodeBody(t, w, &body)
		if len(body.Visitors) != 1 {
			t.Fatalf("%s: got %d visitors", tc.level, len(body.Visitors))
		}
		v := body.Visitors[0]
		if (v.Country != nil) != tc.wantCountry {
			t.Errorf("collect_geo_data=%s: country present = %v, want %v", tc.level, v.Country != nil, tc.wantCountry)
		}
		if (v.Region != nil) != tc.wantRegionCity {
			t.Errorf("collect_geo_data=%s: region present = %v, want %v", tc.level, v.Region != nil, tc.wantRegionCity)
		}
		if (v.City != nil) != tc.wantRegionCity {
			t.Errorf("collect_geo_data=%s: city present = %v, want %v — 'country' must not leak a city", tc.level, v.City != nil, tc.wantRegionCity)
		}
	}
}

// TestVisitEventsCarryFullPropertiesIncludingNonStrings pins D6 plus the defensive decode.
//
// Production has only string-valued properties today (measured 30-08-2026), but the
// payload is authored by the customer's own site. A number in it must not 500 the trail,
// which is what JSONBMap (map[string]string) would do on Scan.
func TestVisitEventsCarryFullPropertiesIncludingNonStrings(t *testing.T) {
	f := newVisitorFixture(t, nil)
	vkey := strings.Repeat("0", 31) + "a"
	session := strings.Repeat("7", 31) + "b"
	f.insert(t,
		eventSpec{sessionID: session, visitorID: vkey, at: afterFloor(0), path: "/pricing"},
		eventSpec{sessionID: session, visitorID: vkey, at: afterFloor(time.Minute), name: "signup_click", path: "/pricing",
			props: `{"plan":"pro","seats":4,"trial":true,"meta":{"src":"table"}}`},
	)

	w := f.get(t, "/sites/"+f.site.ID+"/visitors/"+vkey+"/visits/"+session+":1/events"+rangeQuery())
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Events []database.VisitEvent `json:"events"`
	}
	decodeBody(t, w, &body)
	if len(body.Events) != 2 {
		t.Fatalf("got %d events, want 2: %s", len(body.Events), w.Body.String())
	}

	var custom *database.VisitEvent
	for i := range body.Events {
		if body.Events[i].Type == "custom" {
			custom = &body.Events[i]
		}
	}
	if custom == nil {
		t.Fatal("no custom event in the trail — event_name is the only type discriminator events has")
	}
	if custom.EventName != "signup_click" {
		t.Errorf("event_name = %q, want signup_click", custom.EventName)
	}
	// The nested object arrives as jsonb's own canonical text (Postgres re-renders jsonb
	// with a space after the colon), which is exactly the point: the decoder passes
	// non-string values through as their JSON text rather than failing the whole trail.
	want := map[string]string{"plan": "pro", "seats": "4", "trial": "true", "meta": `{"src": "table"}`}
	for k, v := range want {
		if custom.Properties[k] != v {
			t.Errorf("properties[%q] = %q, want %q", k, custom.Properties[k], v)
		}
	}
	if len(custom.Properties) != len(want) {
		t.Errorf("properties has %d keys, want %d — D6 says FULL properties", len(custom.Properties), len(want))
	}
}

// stubTracker drives active-now without a Redis.
type stubTracker struct{ sessions []string }

func (s stubTracker) GetActiveSessionIDs(string) ([]string, error) { return s.sessions, nil }

// TestVisitorsActiveNowIsPerVisitorNotPerSession pins D5's dot.
//
// The tracker holds SESSIONS. The roster's dot is per VISITOR, so an active session has
// to be resolved through the same dedup key the rows use, or a live reader shows as idle
// on their own row.
func TestVisitorsActiveNowIsPerVisitorNotPerSession(t *testing.T) {
	liveSession, idleSession := strings.Repeat("1", 31)+"c", strings.Repeat("2", 31)+"d"
	liveKey, idleKey := strings.Repeat("3", 31)+"e", strings.Repeat("4", 31)+"f"

	f := newVisitorFixture(t, stubTracker{sessions: []string{liveSession}})
	// ActiveVisitorKeys looks back 30 minutes from now, so the live row must be recent.
	f.insert(t,
		eventSpec{sessionID: liveSession, visitorID: liveKey, at: time.Now().Add(-2 * time.Minute)},
		eventSpec{sessionID: idleSession, visitorID: idleKey, at: time.Now().Add(-3 * time.Hour)},
	)

	w := f.get(t, "/sites/"+f.site.ID+"/visitors?minutes=1440")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Visitors  []database.VisitorListRow `json:"visitors"`
		ActiveNow int                       `json:"active_now"`
	}
	decodeBody(t, w, &body)

	if body.ActiveNow != 1 {
		t.Errorf("active_now = %d, want 1", body.ActiveNow)
	}
	seen := map[string]bool{}
	for _, v := range body.Visitors {
		seen[v.VisitorKey] = true
		switch v.VisitorKey {
		case liveKey:
			if !v.ActiveNow {
				t.Error("the live visitor's row is not marked active — the session set was not resolved to visitor keys")
			}
		case idleKey:
			if v.ActiveNow {
				t.Error("an idle visitor is marked active")
			}
		}
	}
	if !seen[liveKey] || !seen[idleKey] {
		t.Errorf("rolling window missed a row: %s", w.Body.String())
	}
}

// TestVisitorsMinutesRejectsAMixedRange pins that two range specifications are a refusal,
// not a silent preference for one of them.
func TestVisitorsMinutesRejectsAMixedRange(t *testing.T) {
	f := newVisitorFixture(t, nil)
	for _, q := range []string{
		"?minutes=30&start_date=2026-08-26",
		"?minutes=30&end_date=2026-08-30",
		"?minutes=30&period=7d",
		"?minutes=4",
		"?minutes=1441",
		"?minutes=abc",
	} {
		if w := f.get(t, "/sites/"+f.site.ID+"/visitors"+q); w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", q, w.Code)
		}
	}
}

// TestVisitorProfileIsA404ForAnUnknownKey pins that absence and conviction are
// indistinguishable — the 404/200 boundary must not become an oracle for "is this hash a
// real visitor of this site".
func TestVisitorProfileIsA404ForAnUnknownKey(t *testing.T) {
	f := newVisitorFixture(t, nil)
	f.insert(t, eventSpec{sessionID: strings.Repeat("9", 31) + "a", visitorID: strings.Repeat("8", 31) + "b", at: afterFloor(0)})

	w := f.get(t, "/sites/"+f.site.ID+"/visitors/"+strings.Repeat("0", 32)+rangeQuery())
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown key: got %d, want 404", w.Code)
	}
	// A malformed key is a 400 — it is a shape error, not a lookup miss.
	if w := f.get(t, "/sites/"+f.site.ID+"/visitors/not-a-key"+rangeQuery()); w.Code != http.StatusBadRequest {
		t.Errorf("malformed key: got %d, want 400", w.Code)
	}
}

// TestVisitorCollectionSettingsApplyToVisitsAndTrail pins D7 on the two endpoints that had no
// collection-settings filter at all.
//
// 🔴 WHY THIS EXISTS. The roster honoured collect_page_paths (applyVisitorAttributes);
// the visits list filtered only `referrer`, and the trail filtered nothing — so a site
// that had switched page-path collection OFF got an em dash on the roster and the real
// historical URLs of one identified person one click deeper. The asymmetry INSIDE the
// visits handler is what marks it as an oversight: the author was demonstrably applying
// D7 on the line above.
//
// The rule D7 states, and the reason a read-side filter is the right place for it: the
// columns can hold values collected BEFORE the owner narrowed the setting. Ingest only
// changes what it writes GOING FORWARD (events.go stores "/" once the toggle is off), so
// history is exactly the data the setting cannot retroactively unwrite.
//
// The fixture is deliberately LOPSIDED so no assertion can pass by coincidence:
//   - a site-authored property ("plan") must SURVIVE the suppression, so a fix that
//     simply dropped every property fails;
//   - the referrer must survive collect_page_paths=false, so a fix that nils everything
//     in the loop fails;
//   - entry and exit paths differ, so a fix that nils one and not the other fails.
func TestVisitorCollectionSettingsApplyToVisitsAndTrail(t *testing.T) {
	f := newVisitorFixture(t, nil)
	vkey := strings.Repeat("a", 31) + "1"
	session := strings.Repeat("b", 31) + "2"

	f.insert(t,
		eventSpec{sessionID: session, visitorID: vkey, at: afterFloor(0), path: "/private/report"},
		// The tracking script auto-injects `url` and `page_path` onto custom events, and
		// ingest stores req.Props verbatim with no collect_page_paths gate — so these keys
		// are present in the column even for a site that collects no paths. They are the
		// path under another name; `plan` is the owner's own data and D6 keeps it.
		eventSpec{sessionID: session, visitorID: vkey, at: afterFloor(time.Minute), name: "download",
			path:  "/private/report",
			props: `{"url":"https://x.test/private/report","page_path":"/private/report","plan":"pro"}`},
		eventSpec{sessionID: session, visitorID: vkey, at: afterFloor(2 * time.Minute), path: "/private/exit"},
	)

	visitsOf := func(t *testing.T) database.VisitRow {
		t.Helper()
		w := f.get(t, "/sites/"+f.site.ID+"/visitors/"+vkey+"/visits"+rangeQuery())
		if w.Code != http.StatusOK {
			t.Fatalf("visits: got %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Visits []database.VisitRow `json:"visits"`
		}
		decodeBody(t, w, &body)
		if len(body.Visits) != 1 {
			t.Fatalf("got %d visits, want 1: %s", len(body.Visits), w.Body.String())
		}
		return body.Visits[0]
	}
	trailOf := func(t *testing.T) []database.VisitEvent {
		t.Helper()
		w := f.get(t, "/sites/"+f.site.ID+"/visitors/"+vkey+"/visits/"+session+":1/events"+rangeQuery())
		if w.Code != http.StatusOK {
			t.Fatalf("trail: got %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Events []database.VisitEvent `json:"events"`
		}
		decodeBody(t, w, &body)
		if len(body.Events) != 3 {
			t.Fatalf("got %d trail events, want 3: %s", len(body.Events), w.Body.String())
		}
		return body.Events
	}
	setFlag := func(t *testing.T, col string, on bool) {
		t.Helper()
		if _, err := f.db.DB().Exec(`UPDATE sites SET `+col+` = $1 WHERE id = $2`, on, f.site.ID); err != nil {
			t.Fatalf("set %s=%v: %v", col, on, err)
		}
	}

	// ── POSITIVE CONTROL. Without it, every "must be nil" below passes against an
	// empty response, which is the negative-test-with-no-positive shape that has
	// already produced a false green on this feature.
	v := visitsOf(t)
	if v.EntryPath == nil || *v.EntryPath != "/private/report" {
		t.Fatalf("baseline entry_path = %v, want /private/report", v.EntryPath)
	}
	if v.ExitPath == nil || *v.ExitPath != "/private/exit" {
		t.Fatalf("baseline exit_path = %v, want /private/exit", v.ExitPath)
	}
	if v.Referrer == nil {
		t.Fatal("baseline referrer is nil — the fixture cannot test suppression")
	}
	events := trailOf(t)
	for i, e := range events {
		if e.Path == nil {
			t.Fatalf("baseline trail event %d has no path", i)
		}
	}
	var custom *database.VisitEvent
	for i := range events {
		if events[i].Type == "custom" {
			custom = &events[i]
		}
	}
	if custom == nil || len(custom.Properties) != 3 {
		t.Fatalf("baseline custom event properties = %v, want 3 keys", custom)
	}

	// ── collect_page_paths OFF. Paths go, the referrer STAYS.
	setFlag(t, "collect_page_paths", false)
	v = visitsOf(t)
	if v.EntryPath != nil {
		t.Errorf("entry_path = %q with collect_page_paths=false — the roster hides it and this must too", *v.EntryPath)
	}
	if v.ExitPath != nil {
		t.Errorf("exit_path = %q with collect_page_paths=false", *v.ExitPath)
	}
	if v.Referrer == nil {
		t.Error("referrer was suppressed by collect_page_paths — the two settings are separate")
	}
	events = trailOf(t)
	for i, e := range events {
		if e.Path != nil {
			t.Errorf("trail event %d path = %q with collect_page_paths=false — this is the per-person "+
				"URL history the setting exists to withhold", i, *e.Path)
		}
	}
	custom = nil
	for i := range events {
		if events[i].Type == "custom" {
			custom = &events[i]
		}
	}
	if custom == nil {
		t.Fatal("the custom event vanished — suppression must remove VALUES, never rows")
	}
	if _, ok := custom.Properties["url"]; ok {
		t.Errorf("property 'url' survived collect_page_paths=false: %q", custom.Properties["url"])
	}
	if _, ok := custom.Properties["page_path"]; ok {
		t.Errorf("property 'page_path' survived collect_page_paths=false: %q", custom.Properties["page_path"])
	}
	if custom.Properties["plan"] != "pro" {
		t.Errorf("the site's OWN property was dropped (plan=%q) — D6 keeps the owner's payload; "+
			"only the auto-injected path keys go", custom.Properties["plan"])
	}

	// ── collect_referrers OFF as well, so the pre-existing filter is still pinned.
	setFlag(t, "collect_referrers", false)
	if v := visitsOf(t); v.Referrer != nil {
		t.Errorf("referrer = %q with collect_referrers=false", *v.Referrer)
	}
}

// TestVisitorsCrossTenantReadsAreForbidden is the executable statement that this
// surface is member-strict. Until it existed, the ONLY evidence was that
// `verifySiteOwnership` appears on visitors.go:104 when a human reads the file.
//
// 🔴 WHY A SOURCE SCAN IS NOT ENOUGH. The two guards this surface already had —
// TestOnlyShareHandlersUseVerifySiteAccess (AST-scans for the identifier
// `verifySiteAccess`) and TestVisitorsAreMountedOnlyOnTheProtectedGroup (scans
// main.go for the registration) — both stay GREEN through a total removal of the
// access check. They assert where the code is written, not what it does. Every
// sibling read path here acquired its cross-tenant test as the output of an
// incident (TestFunnelReadsCrossTenantAreForbidden,
// TestDashboardReadsCrossTenantAreForbidden, TestRoleCrossTenantIDOR_QueryLayer,
// TestSitesOverviewCrossTenantIsScoped). This one gets it before.
//
// 🔴 AND IT ASSERTS THE REASON, NOT JUST THE STATUS. A bare `w.Code == 403`
// passes for the wrong reason: the TOGGLE gate also answers 403, so an edit that
// reordered the ownership check after it would keep a status-only test green
// while ownership stopped being checked first. The body distinguishes them —
// "Access denied" is the ownership refusal, "visitor_views_disabled" is the
// feature gate — and the toggle here is ON, so seeing the latter IS the failure.
func TestVisitorsCrossTenantReadsAreForbidden(t *testing.T) {
	f := newVisitorFixture(t, nil) // toggle ON, site owned by f.org
	vkey := strings.Repeat("d", 31) + "3"
	session := strings.Repeat("e", 31) + "4"
	f.insert(t, eventSpec{sessionID: session, visitorID: vkey, at: afterFloor(0), path: "/private"})

	paths := []string{
		"/sites/" + f.site.ID + "/visitors",
		"/sites/" + f.site.ID + "/visitors/" + vkey,
		"/sites/" + f.site.ID + "/visitors/" + vkey + "/visits",
		"/sites/" + f.site.ID + "/visitors/" + vkey + "/visits/" + session + ":1/events",
	}

	// POSITIVE CONTROL, in the same run. Without it every 403 below could be a
	// broken fixture — a site that does not exist refuses everyone equally, and
	// a negative test with no positive is the shape that has already produced a
	// false green on this feature.
	for _, p := range paths {
		if w := f.get(t, p+rangeQuery()); w.Code != http.StatusOK {
			t.Fatalf("OWNER got %d for %s — the fixture is broken, so the refusals below prove nothing: %s",
				w.Code, p, w.Body.String())
		}
	}

	// A different tenant, over the same database and the same site.
	other := dbtesting.SeedOrg(t, f.db)
	stranger := gin.New()
	stranger.Use(setOrg(other))
	stranger.GET("/sites/:id/visitors", GetVisitorsHandler(f.db, nil))
	stranger.GET("/sites/:id/visitors/:key", GetVisitorProfileHandler(f.db, nil))
	stranger.GET("/sites/:id/visitors/:key/visits", GetVisitorVisitsHandler(f.db))
	stranger.GET("/sites/:id/visitors/:key/visits/:visitKey/events", GetVisitEventsHandler(f.db))

	for _, p := range paths {
		w := httptest.NewRecorder()
		stranger.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p+rangeQuery(), nil))

		if w.Code != http.StatusForbidden {
			t.Errorf("%s: another organisation got %d, want 403 — this endpoint returns one "+
				"identified person's country, city, device, referrer and full event trail: %s",
				p, w.Code, w.Body.String())
			continue
		}
		var body map[string]string
		decodeBody(t, w, &body)
		if body["error"] == "visitor_views_disabled" {
			t.Errorf("%s: the 403 came from the TOGGLE, not from site ownership. The toggle is ON "+
				"for this fixture, so the ownership check did not run.", p)
		}
		if body["error"] != "Access denied" {
			t.Errorf("%s: 403 body = %q, want \"Access denied\" (verifySiteOwnership's refusal)", p, body["error"])
		}
		// Nothing about the visitor may appear in a refusal.
		if strings.Contains(w.Body.String(), vkey) || strings.Contains(w.Body.String(), "/private") {
			t.Errorf("%s: the refusal body leaked visitor data: %s", p, w.Body.String())
		}
	}
}

// TestVisitorWireCarriesTheSitesTimezoneAndResetInstant pins the two fields added to end
// the client's timezone guessing (audit §2.4).
//
// The defect: every date on this surface was rendered in the READER's zone against data
// Postgres had bucketed in the SITE's. The same visitor read "First seen 28 Aug" from
// Auckland and "27 Aug" from Brussels, and an identity that had already expired was still
// captioned "this identity resets 1 Sep" in the present tense.
//
// The fix is not a client-side formatter change: it is that the zone the timestamps must
// be read in now travels WITH them (`site_timezone`, on all four responses, so the two
// can never be out of step), and the instant an identity ends is computed by the server, in
// the site's zone (`month_resets_at`: the next site-local midnight after the last visit,
// since a profile covers up to one day).
//
// 🔑 THE FIXTURE IS DISCRIMINATING BY CONSTRUCTION. The single event is at
// 2026-08-31T20:00Z, which in Pacific/Auckland is 1 September. A server that resolved the
// month in UTC would answer "2026-08", and one that resolved the day in UTC would end it at
// midnight UTC on 1 September; the site's own calendar says "2026-09", and its day ends at
// midnight on 2 September in Auckland. Every assertion below distinguishes the two.
func TestVisitorWireCarriesTheSitesTimezoneAndResetInstant(t *testing.T) {
	const siteTZ = "Pacific/Auckland"
	f := newVisitorFixture(t, nil)
	if _, err := f.db.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, f.site.ID, siteTZ); err != nil {
		t.Fatalf("set site timezone: %v", err)
	}

	key := strings.Repeat("b", 32)
	session := strings.Repeat("7", 32)
	// 20:00 UTC on 31 August is 08:00 on 1 September in Auckland (UTC+12, NZST).
	at := time.Date(2026, 8, 31, 20, 0, 0, 0, time.UTC)
	f.insert(t, eventSpec{sessionID: session, visitorID: key, at: at})

	// --- the roster ---
	w := f.get(t, "/sites/"+f.site.ID+"/visitors"+rangeQuery())
	var list struct {
		Visitors     []database.VisitorListRow `json:"visitors"`
		SiteTimezone string                    `json:"site_timezone"`
	}
	decodeBody(t, w, &list)
	if list.SiteTimezone != siteTZ {
		t.Errorf("roster site_timezone = %q, want %q — without it the client has no zone to "+
			"render last_seen in and falls back to the reader's", list.SiteTimezone, siteTZ)
	}
	if len(list.Visitors) != 1 {
		t.Fatalf("roster returned %d visitors, want 1: %s", len(list.Visitors), w.Body.String())
	}
	if got := list.Visitors[0].Month; got != "2026-09" {
		t.Errorf("roster month = %q, want %q — 20:00Z on 31 Aug is 1 September in %s; %q is the "+
			"UTC answer and would mean the month is no longer site-scoped", got, "2026-09", siteTZ, got)
	}

	// --- the profile ---
	w = f.get(t, "/sites/"+f.site.ID+"/visitors/"+key+rangeQuery())
	var prof struct {
		Visitor      database.VisitorProfile `json:"visitor"`
		SiteTimezone string                  `json:"site_timezone"`
	}
	decodeBody(t, w, &prof)
	if prof.SiteTimezone != siteTZ {
		t.Errorf("profile site_timezone = %q, want %q", prof.SiteTimezone, siteTZ)
	}
	if prof.Visitor.MonthResetsAt == nil {
		t.Fatalf("month_resets_at is null — the page then says nothing about the reset, which is "+
			"honest but is not what a healthy site should produce: %s", w.Body.String())
	}
	// 2 September 2026 00:00 in Auckland is NZST (UTC+12), i.e. 1 September 12:00 UTC: a
	// DIFFERENT CALENDAR DAY from the local rendering, which is exactly why the client may
	// not derive this itself.
	wantReset := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	if !prof.Visitor.MonthResetsAt.Equal(wantReset) {
		t.Errorf("month_resets_at = %s, want %s (midnight 2 Sep in %s, the end of the last visit's day)",
			prof.Visitor.MonthResetsAt.UTC(), wantReset, siteTZ)
	}
	if utcAnswer := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC); prof.Visitor.MonthResetsAt.Equal(utcAnswer) {
		t.Errorf("month_resets_at is the UTC answer (%s) — the site's zone is being ignored", utcAnswer)
	}

	// --- the visits list and the trail ---
	// They render dates too (a visit's "Today 16:21"), so they carry the zone as well.
	// A response that renders an instant and does not say which calendar to read it in is
	// how this defect got in.
	for _, path := range []string{
		"/sites/" + f.site.ID + "/visitors/" + key + "/visits" + rangeQuery(),
		"/sites/" + f.site.ID + "/visitors/" + key + "/visits/" + session + ":1/events" + rangeQuery(),
	} {
		w := f.get(t, path)
		var body struct {
			SiteTimezone string `json:"site_timezone"`
		}
		decodeBody(t, w, &body)
		if body.SiteTimezone != siteTZ {
			t.Errorf("%s site_timezone = %q, want %q", path, body.SiteTimezone, siteTZ)
		}
	}
}
