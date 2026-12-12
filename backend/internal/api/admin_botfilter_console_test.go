//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/botfiltersettle"
	"github.com/ciphera/pulse-backend/internal/config"
)

// The bot filter's operator page. No database: the halves are faked, and every fake records the calls
// it gets, so the tests can assert what was NOT done as well as what was.

var bfNow = time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC)

type fakeBotfilterDB struct {
	calls    *[]string
	sites    []botfiltersettle.ConsoleSite
	ingest   map[string]map[botfilter.Rule]int64
	released map[string]bool
	err      error
	from, to time.Time
}

func (f *fakeBotfilterDB) Sites(context.Context) ([]botfiltersettle.ConsoleSite, error) {
	*f.calls = append(*f.calls, "db.sites")
	return f.sites, f.err
}

func (f *fakeBotfilterDB) Site(_ context.Context, id string) (*botfiltersettle.ConsoleSite, error) {
	*f.calls = append(*f.calls, "db.site")
	for _, s := range f.sites {
		if s.ID == id {
			s := s
			return &s, nil
		}
	}
	return nil, f.err
}

func (f *fakeBotfilterDB) IngestFiltered(_ context.Context, from, to time.Time) (map[string]map[botfilter.Rule]int64, error) {
	*f.calls = append(*f.calls, "db.ingest")
	f.from, f.to = from, to
	return f.ingest, f.err
}

func (f *fakeBotfilterDB) RecordRelease(_ context.Context, site, session, operator, reason string) (bool, error) {
	*f.calls = append(*f.calls, "db.record:"+session+":"+operator+":"+reason)
	if f.err != nil {
		return false, f.err
	}
	k := site + "|" + session
	if f.released[k] {
		return false, nil
	}
	f.released[k] = true
	return true, nil
}

type fakeBotfilterCH struct {
	calls          *[]string
	held           []botfiltersettle.RuleCount
	counted        map[string]int64
	samples        []botfiltersettle.Sample
	holds          map[string]botfiltersettle.SessionHold
	tombstoneErr   error
	sampleVerdict  string
	samplePrevious bool
	sampleLimit    int
}

func (f *fakeBotfilterCH) HeldByRule(context.Context, time.Time, time.Time) ([]botfiltersettle.RuleCount, error) {
	*f.calls = append(*f.calls, "ch.held")
	return f.held, nil
}

func (f *fakeBotfilterCH) Counted(_ context.Context, sites []string, _, _ time.Time) (map[string]int64, error) {
	*f.calls = append(*f.calls, "ch.counted:"+strings.Join(sites, ","))
	return f.counted, nil
}

func (f *fakeBotfilterCH) Samples(_ context.Context, _ string, of botfiltersettle.HoldsOf, _, _ time.Time, limit int) ([]botfiltersettle.Sample, error) {
	*f.calls = append(*f.calls, "ch.samples")
	f.sampleVerdict, f.samplePrevious, f.sampleLimit = of.Verdict, of.Previous, limit
	return f.samples, nil
}

func (f *fakeBotfilterCH) HoldOf(_ context.Context, site, session string) (botfiltersettle.SessionHold, bool, error) {
	*f.calls = append(*f.calls, "ch.holdof")
	h, ok := f.holds[site+"|"+session]
	return h, ok, nil
}

func (f *fakeBotfilterCH) Tombstone(_ context.Context, h botfiltersettle.SessionHold) error {
	*f.calls = append(*f.calls, "ch.tombstone:"+h.SessionID)
	return f.tombstoneErr
}

type fakeAudit struct {
	calls  *[]string
	org    string
	action string
	actor  string
	body   map[string]any
}

func (f *fakeAudit) InsertAuditLog(_ context.Context, orgID string, actorID *string, _ *string, action, _ string, payload interface{}) error {
	*f.calls = append(*f.calls, "audit")
	f.org, f.action, f.actor = orgID, action, *actorID
	f.body, _ = payload.(map[string]any)
	return nil
}

type fakeStatus struct {
	st  botfiltersettle.Status
	err error
}

func (f fakeStatus) Save(context.Context, botfiltersettle.PassReport) error { return nil }
func (f fakeStatus) Read(context.Context) (botfiltersettle.Status, error)   { return f.st, f.err }

type fakeLists struct{ info botfilter.NetworkInfo }

func (f fakeLists) Network() botfilter.NetworkInfo { return f.info }

type bfFixture struct {
	calls []string
	db    *fakeBotfilterDB
	ch    *fakeBotfilterCH
	audit *fakeAudit
	bc    *BotfilterConsole
	r     *gin.Engine
}

const (
	bfSiteA = "11111111-1111-4111-8111-111111111111"
	bfSiteB = "22222222-2222-4222-8222-222222222222"
	bfOrgA  = "33333333-3333-4333-8333-333333333333"
	// bfSiteDemo is the demo site: listed, never counted (its synthetic traffic is most of a day's rows).
	bfSiteDemo = "55555555-5555-4555-8555-555555555555"
)

func newBotfilterFixture(t *testing.T) *bfFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &bfFixture{}
	f.db = &fakeBotfilterDB{calls: &f.calls, released: map[string]bool{},
		sites: []botfiltersettle.ConsoleSite{{ID: bfSiteA, Domain: "a.example", OrgID: bfOrgA, FilterBots: true}, {ID: bfSiteB, Domain: "b.example", FilterBots: false},
			{ID: bfSiteDemo, Domain: "demo.example", Demo: true}}}
	f.ch = &fakeBotfilterCH{calls: &f.calls, holds: map[string]botfiltersettle.SessionHold{}}
	f.audit = &fakeAudit{calls: &f.calls}
	f.bc = &BotfilterConsole{DB: f.db, CH: f.ch, Audit: f.audit, Now: func() time.Time { return bfNow }}
	f.r = botfilterRouter(f.bc, &config.Config{InternalSecretWarden: testInternalSecret})
	return f
}

func botfilterRouter(bc *BotfilterConsole, cfg *config.Config) *gin.Engine {
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	ga.GET("/botfilter/overview", AdminBotfilterOverviewHandler(bc))
	ga.GET("/botfilter/sites/:id/samples", AdminBotfilterSamplesHandler(bc))
	ga.POST("/botfilter/sites/:id/sessions/:session/release", AdminBotfilterReleaseHandler(bc))
	return r
}

func (f *bfFixture) do(t *testing.T, method, path, body string, operator bool) (int, map[string]any) {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	if operator {
		req.Header.Set(OperatorIDHeader, "44444444-4444-4444-8444-444444444444")
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// 🔴 THE OPERATOR-ONLY BOUNDARY, ENFORCED AS DATA: each route is mounted exactly once in main.go, inside
// the internalAdmin group, with its verb. Comments are stripped first, so a comment naming a handler does
// not count.
func TestAdminBotfilterConsole_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	want := map[string]string{
		"AdminBotfilterOverviewHandler": `^internalAdmin\.GET\("/botfilter/overview",`,
		"AdminBotfilterSamplesHandler":  `^internalAdmin\.GET\("/botfilter/sites/:id/samples",`,
		"AdminBotfilterReleaseHandler":  `^internalAdmin\.POST\("/botfilter/sites/:id/sessions/:session/release",`,
	}
	for handler, pattern := range want {
		var mounts []string
		for _, line := range strings.Split(code, "\n") {
			if strings.Contains(line, handler) {
				mounts = append(mounts, strings.TrimSpace(line))
			}
		}
		if len(mounts) != 1 {
			t.Fatalf("%s must be mounted exactly once, found %d: %v", handler, len(mounts), mounts)
		}
		if !regexp.MustCompile(pattern).MatchString(mounts[0]) {
			t.Errorf("%s is mounted outside internalAdmin or with the wrong verb or path:\n  %s", handler, mounts[0])
		}
	}
}

func TestAdminBotfilterConsole_RequiresInternalSecret(t *testing.T) {
	f := newBotfilterFixture(t)
	for _, rq := range []struct{ method, path string }{
		{http.MethodGet, "/internal/admin/botfilter/overview"},
		{http.MethodGet, "/internal/admin/botfilter/sites/" + bfSiteA + "/samples?rule=no_sign_of_life"},
		{http.MethodPost, "/internal/admin/botfilter/sites/" + bfSiteA + "/sessions/s1/release"},
	} {
		w := httptest.NewRecorder()
		f.r.ServeHTTP(w, httptest.NewRequest(rq.method, rq.path, strings.NewReader(`{"reason":"x"}`)))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s must be refused without the internal secret, got %d", rq.method, rq.path, w.Code)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("nothing may be read without the secret: %v", f.calls)
	}
}

func TestAdminBotfilterOverview_JoinsTheStagesPerSite(t *testing.T) {
	f := newBotfilterFixture(t)
	f.db.ingest = map[string]map[botfilter.Rule]int64{
		bfSiteA:                                {botfilter.Datacenter: 40, botfilter.KnownBot: 7},
		"99999999-9999-4999-8999-999999999999": {botfilter.KnownBot: 3}, // a deleted site: left out
	}
	f.ch.held = []botfiltersettle.RuleCount{
		{SiteID: bfSiteA, Rule: botfilter.NoSignOfLife, Visits: 12},
		{SiteID: bfSiteA, Rule: botfilter.Datacenter, Visits: 2},
		{SiteID: bfSiteA, Rule: botfilter.None, Visits: 5},
	}
	f.ch.counted = map[string]int64{bfSiteA: 263}
	lastOK := botfiltersettle.PassReport{At: bfNow.Add(-4 * time.Minute), OK: true, Visits: 4178}
	f.bc.Status = fakeStatus{st: botfiltersettle.Status{Last: &lastOK, LastSuccess: &lastOK}}
	f.bc.Lists = fakeLists{info: botfilter.NetworkInfo{Source: "artefact", BuiltAt: bfNow.Add(-48 * time.Hour), Spans: 47139}}

	code, body := f.do(t, http.MethodGet, "/internal/admin/botfilter/overview?days=30", "", false)
	if code != http.StatusOK {
		t.Fatalf("want 200, got %d: %v", code, body)
	}
	if !f.db.to.Equal(bfNow) || !f.db.from.Equal(bfNow.Add(-30*24*time.Hour).Truncate(time.Hour)) {
		t.Fatalf("window %v .. %v", f.db.from, f.db.to)
	}
	sites := body["sites"].([]any)
	if len(sites) != 3 {
		t.Fatalf("one row per site, got %d", len(sites))
	}
	counted := ""
	for _, c := range f.calls {
		if strings.HasPrefix(c, "ch.counted:") {
			counted = c
		}
	}
	if counted != "ch.counted:"+bfSiteA+","+bfSiteB {
		t.Fatalf("the demo site must not be counted: %q", counted)
	}
	a := sites[0].(map[string]any)
	if a["domain"] != "a.example" || a["counted_visits"].(float64) != 263 || a["held_by_previous"].(float64) != 5 {
		t.Fatalf("site a: %v", a)
	}
	ing, held := a["ingest_requests"].(map[string]any), a["held_visits"].(map[string]any)
	if ing["datacenter"].(float64) != 40 || ing["known_bot"].(float64) != 7 || held["no_sign_of_life"].(float64) != 12 || held["datacenter"].(float64) != 2 {
		t.Fatalf("stages must stay apart: ingest %v held %v", ing, held)
	}
	b := sites[1].(map[string]any)
	if len(b["ingest_requests"].(map[string]any)) != 0 || len(b["held_visits"].(map[string]any)) != 0 || b["counted_visits"].(float64) != 0 {
		t.Fatalf("a site with nothing reads empty maps and 0, never null: %v", b)
	}
	if loop := body["loop"].(map[string]any); loop["since_success_seconds"].(float64) != 240 || loop["interval_seconds"].(float64) != 300 {
		t.Fatalf("loop %v", loop)
	}
	if nw := body["network"].(map[string]any); nw["ranges"].(float64) != 47139 || nw["age_seconds"].(float64) != 172800 {
		t.Fatalf("network %v", nw)
	}
	if un := body["unavailable"].([]any); len(un) != 0 {
		t.Fatalf("everything was read: %v", un)
	}
	rules := map[string]map[string]any{}
	for _, r := range body["rules"].([]any) {
		m := r.(map[string]any)
		rules[m["rule"].(string)] = m
	}
	if rules["known_bot"]["at_visit_end"] != false || rules["datacenter"]["at_ingest"] != true || rules["datacenter"]["at_visit_end"] != true ||
		rules["no_sign_of_life"]["at_ingest"] != false {
		t.Fatalf("rule stages %v", rules)
	}
}

func TestAdminBotfilterOverview_SaysWhatItCouldNotRead(t *testing.T) {
	f := newBotfilterFixture(t)
	f.bc.CH = nil
	f.bc.Status = fakeStatus{err: errors.New("redis down")}
	code, body := f.do(t, http.MethodGet, "/internal/admin/botfilter/overview", "", false)
	if code != http.StatusOK {
		t.Fatalf("a missing part must not take the page down: %d %v", code, body)
	}
	un := body["unavailable"].([]any)
	if len(un) != 3 || un[0] != "visits" || un[1] != "loop" || un[2] != "network" {
		t.Fatalf("unavailable %v", un)
	}
}

func TestAdminBotfilterSamples_OnlyForRulesThatHoldAVisit(t *testing.T) {
	f := newBotfilterFixture(t)
	for _, rule := range []string{"known_bot", "automation", "", "made_up"} {
		if code, _ := f.do(t, http.MethodGet, "/internal/admin/botfilter/sites/"+bfSiteA+"/samples?rule="+rule, "", false); code != http.StatusBadRequest {
			t.Fatalf("rule %q: want 400, got %d", rule, code)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused request reads nothing: %v", f.calls)
	}
	code, body := f.do(t, http.MethodGet, "/internal/admin/botfilter/sites/"+bfSiteA+"/samples?rule=clock_mismatch&limit=5", "", false)
	if code != http.StatusOK || f.ch.sampleVerdict != botfilter.ClockMismatch.VerdictID() || f.ch.sampleLimit != 5 {
		t.Fatalf("got %d %v (verdict %q limit %d)", code, body, f.ch.sampleVerdict, f.ch.sampleLimit)
	}
	// * The manual holds, which no rule computes, are listed the same way, so the page can give one back.
	if code, _ := f.do(t, http.MethodGet, "/internal/admin/botfilter/sites/"+bfSiteA+"/samples?rule=manual", "", false); code != http.StatusOK ||
		f.ch.sampleVerdict != botfilter.ManualVerdictID() || f.ch.samplePrevious {
		t.Fatalf("manual: got %d (verdict %q)", code, f.ch.sampleVerdict)
	}
	// * And the previous filter's holds, by whose they are not: their verdicts are many and not the bot filter's.
	if code, _ := f.do(t, http.MethodGet, "/internal/admin/botfilter/sites/"+bfSiteA+"/samples?rule=earlier", "", false); code != http.StatusOK ||
		!f.ch.samplePrevious || f.ch.sampleVerdict != "" {
		t.Fatalf("earlier: got %d (previous %v, verdict %q)", code, f.ch.samplePrevious, f.ch.sampleVerdict)
	}
	if v, ok := body["visits"].([]any); !ok || len(v) != 0 {
		t.Fatalf("no samples reads as [], never null: %v", body["visits"])
	}
}

func botfilterHold(site, session string, rule botfilter.Rule) botfiltersettle.SessionHold {
	return botfiltersettle.SessionHold{SiteID: site, SessionID: session, Rule: rule, VerdictID: rule.VerdictID(),
		First: bfNow.Add(-3 * time.Hour), Last: bfNow.Add(-3 * time.Hour)}
}

func TestAdminBotfilterRelease_ActorFirstThenRecordThenTombstone(t *testing.T) {
	f := newBotfilterFixture(t)
	f.ch.holds[bfSiteA+"|s1"] = botfilterHold(bfSiteA, "s1", botfilter.NoSignOfLife)
	path := "/internal/admin/botfilter/sites/" + bfSiteA + "/sessions/s1/release"

	if code, _ := f.do(t, http.MethodPost, path, `{"reason":"a reader on a slow line"}`, false); code != http.StatusBadRequest {
		t.Fatalf("no operator: want 400, got %d", code)
	}
	if code, _ := f.do(t, http.MethodPost, path, `{"reason":"  "}`, true); code != http.StatusBadRequest {
		t.Fatalf("no reason: want 400, got %d", code)
	}
	if len(f.calls) != 0 {
		t.Fatalf("an unattributed or unexplained release reads and writes nothing: %v", f.calls)
	}

	code, body := f.do(t, http.MethodPost, path, `{"reason":"a reader on a slow line"}`, true)
	if code != http.StatusOK || body["rule"] != "no_sign_of_life" {
		t.Fatalf("got %d %v", code, body)
	}
	want := []string{"db.site", "ch.holdof", "db.record:s1:44444444-4444-4444-8444-444444444444:a reader on a slow line", "ch.tombstone:s1", "audit"}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("order:\n got  %v\n want %v", f.calls, want)
	}
	// * The team's audit log keeps the vocabulary it had ("Reversed traffic verdict (by Ciphera)"), and the
	// * payload carries nothing a site owner cannot read: no session id.
	if f.audit.org != bfOrgA || f.audit.action != "admin_verdict_revoked" || f.audit.actor != "44444444-4444-4444-8444-444444444444" ||
		f.audit.body["rule"] != "no_sign_of_life" || f.audit.body["reason"] != "a reader on a slow line" {
		t.Fatalf("audit %+v", f.audit)
	}
	if _, ok := f.audit.body["session_id"]; ok {
		t.Fatalf("the team's audit row must not carry the session id: %+v", f.audit.body)
	}

	// * A second release of the same visit (its hold back after a raced pass) writes the tombstone again.
	f.calls = nil
	if code, _ := f.do(t, http.MethodPost, path, `{"reason":"again"}`, true); code != http.StatusOK {
		t.Fatalf("second release: %d", code)
	}
	if strings.Join(f.calls, ",") != "db.site,ch.holdof,db.record:s1:44444444-4444-4444-8444-444444444444:again,ch.tombstone:s1,audit" {
		t.Fatalf("a repeated release still takes the hold off: %v", f.calls)
	}
}

// Since the holds mirror is gone, the previous filter's holds are given back here like any other, under "earlier":
// nothing writes them back from Postgres any more, and the old console's revoke is gone.
func TestAdminBotfilterRelease_GivesBackThePreviousFiltersHold(t *testing.T) {
	f := newBotfilterFixture(t)
	f.ch.holds[bfSiteA+"|old"] = botfiltersettle.SessionHold{SiteID: bfSiteA, SessionID: "old", Rule: botfilter.None,
		VerdictID: "6f0a7c1e-1111-4222-8333-944455556666", First: bfNow.Add(-40 * 24 * time.Hour)}
	code, body := f.do(t, http.MethodPost, "/internal/admin/botfilter/sites/"+bfSiteA+"/sessions/old/release", `{"reason":"a real visitor"}`, true)
	if code != http.StatusOK || body["rule"] != "earlier" {
		t.Fatalf("release of the previous filter's hold: %d %v", code, body)
	}
	if !strings.Contains(strings.Join(f.calls, ","), "ch.tombstone:old") || f.audit.body["rule"] != "earlier" || !f.db.released[bfSiteA+"|old"] {
		t.Fatalf("calls %v, audit %+v", f.calls, f.audit.body)
	}
}

func TestAdminBotfilterRelease_RefusesWhatIsNotHeld(t *testing.T) {
	f := newBotfilterFixture(t)
	f.ch.holds[bfSiteA+"|old"] = botfiltersettle.SessionHold{SiteID: bfSiteA, SessionID: "old", Rule: botfilter.None,
		VerdictID: "6f0a7c1e-1111-4222-8333-944455556666"}
	cases := []struct {
		path string
		want int
	}{
		{"/internal/admin/botfilter/sites/" + bfSiteA + "/sessions/none/release", http.StatusNotFound},         // not held
		{"/internal/admin/botfilter/sites/" + uuid.NewString() + "/sessions/old/release", http.StatusNotFound}, // no such site
	}
	for _, tc := range cases {
		if code, body := f.do(t, http.MethodPost, tc.path, `{"reason":"x"}`, true); code != tc.want {
			t.Fatalf("%s: want %d, got %d %v", tc.path, tc.want, code, body)
		}
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "db.record") || strings.HasPrefix(c, "ch.tombstone") || c == "audit" {
			t.Fatalf("a refused release must change nothing: %v", f.calls)
		}
	}
}

func TestAdminBotfilterRelease_ARecordedReleaseSaysSoWhenTheTombstoneFails(t *testing.T) {
	f := newBotfilterFixture(t)
	f.ch.holds[bfSiteA+"|s1"] = botfilterHold(bfSiteA, "s1", botfilter.ClockMismatch)
	f.ch.tombstoneErr = errors.New("clickhouse down")
	code, body := f.do(t, http.MethodPost, "/internal/admin/botfilter/sites/"+bfSiteA+"/sessions/s1/release", `{"reason":"x"}`, true)
	if code != http.StatusInternalServerError || !strings.Contains(body["error"].(string), "recorded") {
		t.Fatalf("got %d %v", code, body)
	}
	if !f.db.released[bfSiteA+"|s1"] {
		t.Fatal("the release must be recorded before the tombstone is tried")
	}
}

// An operator's manual holds (cmd/botfilter-settle -hold) count under "manual", apart from the rules and from the
// previous filter, and the page can give one back like a rule's hold.
func TestAdminBotfilterConsole_ManualHolds(t *testing.T) {
	f := newBotfilterFixture(t)
	f.ch.held = []botfiltersettle.RuleCount{
		{SiteID: bfSiteA, Rule: botfilter.NoSignOfLife, Visits: 12},
		{SiteID: bfSiteA, Rule: botfilter.None, Manual: true, Visits: 3},
		{SiteID: bfSiteA, Rule: botfilter.None, Visits: 5},
	}
	code, body := f.do(t, http.MethodGet, "/internal/admin/botfilter/overview?days=7", "", false)
	if code != http.StatusOK {
		t.Fatalf("overview: %d %v", code, body)
	}
	a := body["sites"].([]any)[0].(map[string]any)
	held := a["held_visits"].(map[string]any)
	if held["manual"].(float64) != 3 || held["no_sign_of_life"].(float64) != 12 || a["held_by_previous"].(float64) != 5 {
		t.Fatalf("manual holds must count apart: held %v, previous %v", held, a["held_by_previous"])
	}
	last := body["rules"].([]any)
	if m := last[len(last)-1].(map[string]any); m["rule"] != "manual" || m["at_ingest"] != false || m["at_visit_end"] != true {
		t.Fatalf("the last entry must be the manual holds: %v", m)
	}

	f.ch.holds[bfSiteA+"|m1"] = botfiltersettle.SessionHold{SiteID: bfSiteA, SessionID: "m1", Rule: botfilter.None, Manual: true,
		VerdictID: botfilter.ManualVerdictID(), First: bfNow.Add(-3 * time.Hour), Last: bfNow.Add(-3 * time.Hour)}
	f.calls = nil
	code, body = f.do(t, http.MethodPost, "/internal/admin/botfilter/sites/"+bfSiteA+"/sessions/m1/release", `{"reason":"held by mistake"}`, true)
	if code != http.StatusOK || body["rule"] != "manual" {
		t.Fatalf("release of a manual hold: %d %v", code, body)
	}
	if !strings.Contains(strings.Join(f.calls, ","), "ch.tombstone:m1") || f.audit.body["rule"] != "manual" {
		t.Fatalf("calls %v, audit %+v", f.calls, f.audit.body)
	}
}
