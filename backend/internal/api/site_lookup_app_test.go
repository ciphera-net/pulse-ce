package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// The look at an address when a signed-in person adds a site (POST /api/v1/sites/lookup): the team's half is a
// stand-in for the database here (its own readings are tested against Postgres: database.SiteAddressHolder,
// and the create handler's tests), the look runs through the real code with the public route's stand-ins.

const (
	slaTeam      = "11111111-1111-4111-8111-111111111111"
	slaOtherTeam = "22222222-2222-4222-8222-222222222222"
	slaPerson    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	slaOther     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	slaOwnSite   = "33333333-3333-4333-8333-333333333333"
	// slaRole reaches every site of its team; slaScopedRole only the sites granted to it.
	slaRole       = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	slaScopedRole = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
)

// slaHeld is one address somebody holds.
type slaHeld struct {
	team    string
	siteID  string
	pending bool
}

// slaTeamBook stands in for the database: who holds which address, each team's plan and how many sites it has.
type slaTeamBook struct {
	held      map[string]slaHeld
	plan      map[string]string
	offerOf   map[string]string
	offers    slaOffers
	siteCount map[string]int
	asked     []string
	holderErr error
	limitErr  error
	// scoped: the roles that are limited to some sites; grants: the sites each of them was given.
	scoped   map[string]bool
	grants   map[string]map[string]bool
	scopeErr error
}

func (b *slaTeamBook) IsSiteScoped(_ context.Context, roleID string) (bool, error) {
	b.asked = append(b.asked, "scope")
	if b.scopeErr != nil {
		return false, b.scopeErr
	}
	return b.scoped[roleID], nil
}

func (b *slaTeamBook) HasSiteGrant(_ context.Context, roleID, siteID string) (bool, error) {
	b.asked = append(b.asked, "grant")
	if b.scopeErr != nil {
		return false, b.scopeErr
	}
	return b.grants[roleID][siteID], nil
}

func (b *slaTeamBook) SiteAddressHolder(_ context.Context, host, orgID, exceptSiteID string) (database.AddressHolder, string, error) {
	b.asked = append(b.asked, "holder")
	if b.holderErr != nil {
		return database.AddressFree, "", b.holderErr
	}
	h, ok := b.held[host]
	if !ok || h.siteID == exceptSiteID {
		return database.AddressFree, "", nil
	}
	switch {
	case h.team == orgID && !h.pending:
		return database.AddressYours, h.siteID, nil
	case h.team == orgID:
		return database.AddressPendingYours, h.siteID, nil
	}
	return database.AddressTaken, "", nil
}

func (b *slaTeamBook) GetOrganizationBilling(_ context.Context, orgID string) (*database.OrganizationBilling, error) {
	b.asked = append(b.asked, "billing")
	if b.limitErr != nil {
		return nil, b.limitErr
	}
	plan, ok := b.plan[orgID]
	if !ok {
		return nil, nil
	}
	return &database.OrganizationBilling{PlanID: plan, AgreedOfferID: b.offerOf[orgID]}, nil
}

func (b *slaTeamBook) ListSitesByOrganizationID(_ context.Context, orgID string) ([]*database.Site, error) {
	return make([]*database.Site, b.siteCount[orgID]), nil
}

type slaEnv struct {
	r      *gin.Engine
	mr     *miniredis.Miniredis
	rdb    *redis.Client
	looker *slLooker
	flags  *featurestest.Fake
	book   *slaTeamBook
	// who is asking, and with which role; a test may change them between requests.
	person, team, role string
}

func newSLAEnv(t *testing.T) *slaEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	env := &slaEnv{
		r: gin.New(), mr: mr, rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()}), flags: featurestest.New(),
		person: slaPerson, team: slaTeam, role: slaRole,
		looker: &slLooker{sites: map[string]*detect.Site{
			"example.com":     {FinalHost: "example.com", Status: 200, Name: "Example", Framework: "wordpress"},
			"www.onlywww.org": {FinalHost: "www.onlywww.org", Status: 200, Name: "Only WWW"},
			"moved.net":       {FinalHost: "www.elsewhere.io", Status: 200, Name: "Elsewhere"},
		}},
		book: &slaTeamBook{
			held: map[string]slaHeld{
				"mine.com":     {team: slaTeam, siteID: slaOwnSite},
				"binned.com":   {team: slaTeam, siteID: "44444444-4444-4444-8444-444444444444", pending: true},
				"theirs.com":   {team: slaOtherTeam, siteID: "55555555-5555-4555-8555-555555555555"},
				"theirbin.com": {team: slaOtherTeam, siteID: "66666666-6666-4666-8666-666666666666", pending: true},
			},
			plan: map[string]string{}, offerOf: map[string]string{}, offers: slaOffers{},
			siteCount: map[string]int{slaTeam: 1},
			scoped:    map[string]bool{}, grants: map[string]map[string]bool{},
		},
	}
	resolver := ssResolver{
		"example.com":     {"93.184.215.14"},
		"www.onlywww.org": {"93.184.215.15"},
		"moved.net":       {"1.1.1.1"},
		"down.com":        {"1.1.1.1"},
		"www.down.com":    {"1.1.1.1"},
		"evil.com":        {"10.96.0.1"},
	}
	env.r.Use(func(c *gin.Context) {
		if env.person != "" {
			c.Set("userID", env.person)
		}
		if env.team != "" {
			c.Set("organizationID", env.team)
		}
		if env.role != "" {
			c.Set("roleID", env.role)
		}
		c.Next()
	})
	env.r.POST("/api/v1/sites/lookup", SiteLookupAppHandler(env.book, env.flags, env.rdb, env.looker, resolver, nil))
	// The public door on the same Redis and the same looker: the two share the kept answers.
	if !MountSiteLookup(env.r, env.flags, env.rdb, env.looker, resolver, func(c *gin.Context) { c.Next() }, SiteLookupOrigins("https://id.ciphera.net"), nil) {
		t.Fatal("the public route was not mounted")
	}
	return env
}

// ask sends one question and returns the status, the answer and the raw body.
func (e *slaEnv) ask(t *testing.T, body string) (int, SiteLookupAppAnswer, string) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites/lookup", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	e.r.ServeHTTP(w, req)
	var ans SiteLookupAppAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	if w.Code == http.StatusOK {
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
	}
	return w.Code, ans, w.Body.String()
}

func (e *slaEnv) look(t *testing.T, site string) SiteLookupAppAnswer {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"site": site})
	code, ans, raw := e.ask(t, string(body))
	if code != http.StatusOK {
		t.Fatalf("look at %q: code %d (%s), want 200", site, code, raw)
	}
	return ans
}

func TestSiteLookupApp_AnAddressThatCanBeAddedIsLookedAt(t *testing.T) {
	env := newSLAEnv(t)
	// What a person pastes: a scheme, "www.", capitals, a path. The answer names the address as it will be registered.
	ans := env.look(t, "https://WWW.Example.com/pricing?x=1")
	if ans.Add != "ok" || ans.Host != "example.com" || ans.SiteID != "" || ans.Limit != nil {
		t.Fatalf("answer %+v; want add ok for example.com, no site id, no limit", ans)
	}
	if ans.Look == nil || ans.Look.Status != "found" || ans.Look.Name != "Example" || ans.Look.Reason != "" ||
		ans.Look.Platform == nil || ans.Look.Platform.ID != "wordpress" || ans.Look.Platform.Name != "WordPress" {
		t.Errorf("look %+v; want found, Example, WordPress", ans.Look)
	}
	if got := env.looker.asked(); len(got) != 1 || got[0] != "example.com" {
		t.Errorf("the looker was asked %v, want [example.com]", got)
	}

	// A site that answers nothing is said so, and the person can still add it: add stays ok.
	ans = env.look(t, "down.com")
	if ans.Add != "ok" || ans.Look == nil || ans.Look.Status != "unreachable" {
		t.Errorf("down.com: %+v look %+v; want add ok, unreachable", ans, ans.Look)
	}
	// A visit that ended on another address names it.
	ans = env.look(t, "moved.net")
	if ans.Add != "ok" || ans.Look == nil || ans.Look.FinalHost != "elsewhere.io" {
		t.Errorf("moved.net: %+v look %+v; want final_host elsewhere.io", ans, ans.Look)
	}
	// A name that resolves to a private address is never read, and is said to be unreachable.
	ans = env.look(t, "evil.com")
	if ans.Add != "ok" || ans.Look == nil || ans.Look.Status != "unreachable" {
		t.Errorf("evil.com: %+v look %+v; want unreachable", ans, ans.Look)
	}
	for _, asked := range env.looker.asked() {
		if strings.Contains(asked, "evil.com") {
			t.Errorf("the looker was asked %q, a name on a private address", asked)
		}
	}
}

func TestSiteLookupApp_WhatAddingWouldDoComesFromTheTeamAlone(t *testing.T) {
	env := newSLAEnv(t)
	cases := []struct {
		site, add, host, siteID string
	}{
		{"mine.com", "yours", "mine.com", slaOwnSite},
		{"www.mine.com", "yours", "mine.com", slaOwnSite},
		{"binned.com", "pending_deletion", "binned.com", "44444444-4444-4444-8444-444444444444"},
		{"theirs.com", "taken", "theirs.com", ""},
		// Another team's site that waits to be deleted reads as taken: whose it is never shows.
		{"theirbin.com", "taken", "theirbin.com", ""},
	}
	for _, tc := range cases {
		ans := env.look(t, tc.site)
		if ans.Add != tc.add || ans.Host != tc.host || ans.SiteID != tc.siteID || ans.Look != nil || ans.Limit != nil {
			t.Errorf("%s: %+v; want add %s, host %s, site id %q, no look, no limit", tc.site, ans, tc.add, tc.host, tc.siteID)
		}
	}
	// No outside call is spent on an address that cannot be added.
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for addresses that cannot be added", got)
	}

	// The other team asks about the first team's site: taken, and no id.
	env.team, env.person = slaOtherTeam, slaOther
	_, _, raw := env.ask(t, `{"site":"mine.com"}`)
	ans := env.look(t, "mine.com")
	if ans.Add != "taken" || ans.SiteID != "" || strings.Contains(raw, slaOwnSite) || strings.Contains(raw, "site_id") {
		t.Errorf("another team asking about mine.com: %+v, body %s; want taken and no site id", ans, raw)
	}
}

// A role that is limited to some sites sees a site of its team only when that site is granted to it. The look-up
// tells such a person about the team's other sites exactly what POST /sites tells them: the address is held.
func TestSiteLookupApp_ARoleLimitedToSomeSitesLearnsOnlyOfItsOwn(t *testing.T) {
	env := newSLAEnv(t)
	env.role = slaScopedRole
	env.book.scoped[slaScopedRole] = true

	// Granted the team's site at mine.com: told as any member is.
	env.book.grants[slaScopedRole] = map[string]bool{slaOwnSite: true}
	if ans := env.look(t, "mine.com"); ans.Add != "yours" || ans.SiteID != slaOwnSite {
		t.Errorf("a role granted the site: %+v; want yours with its id", ans)
	}

	// Not granted it: held, no word on whose, no id, byte for byte the answer another team gets.
	env.book.grants[slaScopedRole] = map[string]bool{"77777777-7777-4777-8777-777777777777": true}
	for _, typed := range []string{"mine.com", "https://www.mine.com/pricing"} {
		body, _ := json.Marshal(map[string]string{"site": typed})
		code, ans, raw := env.ask(t, string(body))
		if code != http.StatusOK || ans.Add != "taken" || ans.SiteID != "" || ans.Look != nil || ans.Limit != nil ||
			strings.TrimSpace(raw) != `{"host":"mine.com","add":"taken"}` {
			t.Errorf("a role without the site's grant asking about %q: code %d, body %s; want exactly {\"host\":\"mine.com\",\"add\":\"taken\"}", typed, code, raw)
		}
	}
	env.team, env.person, env.role = slaOtherTeam, slaOther, slaRole
	_, _, theirs := env.ask(t, `{"site":"mine.com"}`)
	env.team, env.person, env.role = slaTeam, slaPerson, slaScopedRole
	_, _, scoped := env.ask(t, `{"site":"mine.com"}`)
	if theirs != scoped {
		t.Errorf("the answer to a role without the grant (%s) differs from the answer to another team (%s)", scoped, theirs)
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for an address that cannot be added", got)
	}

	// A request that carries no role is answered the stricter way, and no role is read for it.
	env.role = ""
	env.book.asked = nil
	if ans := env.look(t, "mine.com"); ans.Add != "taken" || ans.SiteID != "" {
		t.Errorf("no role in the request: %+v; want taken and no id", ans)
	}
	if strings.Contains(strings.Join(env.book.asked, ","), "scope") {
		t.Errorf("with no role in the request the database was asked %v", env.book.asked)
	}

	// A role that reaches every site is never asked for a grant.
	env.role = slaRole
	env.book.asked = nil
	if ans := env.look(t, "mine.com"); ans.Add != "yours" || ans.SiteID != slaOwnSite {
		t.Errorf("a role that reaches every site: %+v; want yours with its id", ans)
	}
	if strings.Contains(strings.Join(env.book.asked, ","), "grant") {
		t.Errorf("for a role that reaches every site the database was asked %v", env.book.asked)
	}

	// The role's sites cannot be read: a fault, never an answer, and its cause stays inside.
	env.role = slaScopedRole
	env.book.scopeErr = errors.New("pq: role_site_grants is on fire")
	code, _, raw := env.ask(t, `{"site":"mine.com"}`)
	if code != http.StatusInternalServerError || strings.Contains(raw, "fire") || strings.Contains(raw, slaOwnSite) || strings.Contains(raw, "yours") {
		t.Errorf("the role's sites unreadable: code %d, body %s; want 500 without the cause, the id or an answer", code, raw)
	}
}

func TestSiteLookupApp_NotAnAddressIsAnAnswerAndNothingIsRead(t *testing.T) {
	env := newSLAEnv(t)
	for _, site := range []string{"nodot", "printer.local", "10.0.0.1", "exa mple.com", `x" src="https://evil.example/e.js`} {
		ans := env.look(t, site)
		if ans.Add != "invalid" || ans.Host != "" || ans.Look != nil {
			t.Errorf("%q: %+v; want add invalid, no host, no look", site, ans)
		}
	}
	if len(env.book.asked) != 0 || len(env.looker.asked()) != 0 {
		t.Errorf("for no address at all the database was asked %v and the looker %v", env.book.asked, env.looker.asked())
	}
}

// Never block: every way the look can fail to happen is an answer the screen goes on from, with add still ok.
func TestSiteLookupApp_ALookThatCannotHappenIsUncheckedNeverARefusal(t *testing.T) {
	want := func(t *testing.T, ans SiteLookupAppAnswer, reason string) {
		t.Helper()
		if ans.Add != "ok" || ans.Host != "example.com" || ans.Look == nil || ans.Look.Status != "unchecked" || ans.Look.Reason != reason {
			t.Errorf("answer %+v look %+v; want add ok and an unchecked look, reason %s", ans, ans.Look, reason)
		}
	}
	t.Run("the kill switch, and rules that have not loaded", func(t *testing.T) {
		env := newSLAEnv(t)
		env.flags.Set(features.SiteLookupDisabled, true)
		want(t, env.look(t, "example.com"), "paused")
		env.flags.Set(features.SiteLookupDisabled, false)
		env.flags.SetReady(false)
		want(t, env.look(t, "example.com"), "paused")
		if got := env.looker.asked(); len(got) != 0 {
			t.Errorf("the looker was asked %v while paused", got)
		}
		// The control: released and loaded, the same question is looked at.
		env.flags.SetReady(true)
		if ans := env.look(t, "example.com"); ans.Look == nil || ans.Look.Status != "found" {
			t.Errorf("released: look %+v, want found", ans.Look)
		}
	})
	t.Run("the person's hourly limit, which leaves another person alone", func(t *testing.T) {
		lowerSL(t, &siteLookupPerHour, 2)
		env := newSLAEnv(t)
		env.look(t, "example.com")
		env.look(t, "example.com")
		want(t, env.look(t, "example.com"), "limited")
		env.person = slaOther
		if ans := env.look(t, "example.com"); ans.Look == nil || ans.Look.Status != "found" {
			t.Errorf("another person: look %+v, want found (from the kept answer)", ans.Look)
		}
		env.person = slaPerson
		env.mr.FastForward(time.Hour + time.Second)
		if ans := env.look(t, "example.com"); ans.Look == nil || ans.Look.Status == "unchecked" {
			t.Errorf("an hour later: look %+v, want a look", ans.Look)
		}
	})
	t.Run("everyone's daily budget of fresh looks", func(t *testing.T) {
		lowerSL(t, &siteLookupDailyBudget, 1)
		env := newSLAEnv(t)
		env.look(t, "moved.net")
		want(t, env.look(t, "example.com"), "limited")
		// A kept answer spends none of it.
		if ans := env.look(t, "moved.net"); ans.Look == nil || ans.Look.Status != "found" {
			t.Errorf("the kept answer under a spent budget: look %+v, want found", ans.Look)
		}
	})
	t.Run("this replica at its cap", func(t *testing.T) {
		lowerSL(t, &siteLookupPerReplica, 1)
		env := newSLAEnv(t)
		env.looker.hold = make(chan struct{})
		done := make(chan SiteLookupAppAnswer, 1)
		go func() { done <- env.look(t, "moved.net") }()
		deadline := time.Now().Add(2 * time.Second)
		for len(env.looker.asked()) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(env.looker.asked()) == 0 {
			t.Fatal("the first look never started")
		}
		want(t, env.look(t, "example.com"), "busy")
		close(env.looker.hold)
		if first := <-done; first.Look == nil || first.Look.Status != "found" {
			t.Errorf("the first look: %+v, want found", first.Look)
		}
	})
	t.Run("the limit store does not answer", func(t *testing.T) {
		env := newSLAEnv(t)
		env.mr.Close()
		want(t, env.look(t, "example.com"), "busy")
		if got := env.looker.asked(); len(got) != 0 {
			t.Errorf("the looker was asked %v with the limit store down", got)
		}
	})
	t.Run("the look is not set up at all", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		book := &slaTeamBook{held: map[string]slaHeld{}, plan: map[string]string{}, offerOf: map[string]string{}, offers: slaOffers{}, siteCount: map[string]int{}}
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("userID", slaPerson); c.Set("organizationID", slaTeam); c.Next() })
		r.POST("/api/v1/sites/lookup", SiteLookupAppHandler(book, nil, nil, nil, nil, nil))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/sites/lookup", strings.NewReader(`{"site":"example.com"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		var ans SiteLookupAppAnswer
		_ = json.Unmarshal(w.Body.Bytes(), &ans)
		if w.Code != http.StatusOK {
			t.Fatalf("code %d (%s), want 200", w.Code, w.Body.String())
		}
		want(t, ans, "paused")
	})
}

// The two doors share the kept answers: a look made on the sign-up page answers the app at once, and the reverse.
func TestSiteLookupApp_SharesTheKeptAnswersWithThePublicDoor(t *testing.T) {
	env := newSLAEnv(t)
	body, _ := json.Marshal(map[string]string{"site": "example.com"})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, PathSiteLookup, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:1234"
	env.r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("the public look: code %d (%s)", w.Code, w.Body.String())
	}
	if ans := env.look(t, "www.example.com"); ans.Look == nil || ans.Look.Status != "found" || ans.Look.Name != "Example" {
		t.Errorf("the app after the public door: look %+v, want found Example", ans.Look)
	}
	if got := env.looker.asked(); len(got) != 1 {
		t.Errorf("the looker was asked %v, want once for both doors", got)
	}
	// The app's limits are a person's own and never the public door's visitor counters.
	for _, key := range env.mr.Keys() {
		if strings.Contains(key, "ip-") && strings.Contains(key, slaPerson) {
			t.Errorf("a visitor's counter carries a person: %s", key)
		}
	}
	found := false
	for _, key := range env.mr.Keys() {
		if strings.HasPrefix(key, siteLookupLimitPrefix+"user-hour:"+slaPerson) {
			found = true
		}
	}
	if !found {
		t.Errorf("no hourly counter for the person among %v", env.mr.Keys())
	}
}

func TestSiteLookupApp_RefusesWhoIsNotSignedInOrHasNoTeamAndABadBody(t *testing.T) {
	env := newSLAEnv(t)
	for _, body := range []string{``, `{`, `{"site":""}`, `{"site":5}`, `{"site":"` + strings.Repeat("a", 301) + `"}`, `{"site":"` + strings.Repeat("a", 2000) + `"}`} {
		if code, _, raw := env.ask(t, body); code != http.StatusBadRequest {
			t.Errorf("body %.30q: code %d (%s), want 400", body, code, raw)
		}
	}
	env.person = ""
	if code, _, _ := env.ask(t, `{"site":"example.com"}`); code != http.StatusUnauthorized {
		t.Errorf("nobody signed in: code %d, want 401", code)
	}
	env.person, env.team = slaPerson, ""
	if code, _, _ := env.ask(t, `{"site":"example.com"}`); code == http.StatusOK {
		t.Errorf("no team: code %d, want a refusal", code)
	}
	if len(env.book.asked) != 0 || len(env.looker.asked()) != 0 {
		t.Errorf("the database was asked %v and the looker %v by requests that were refused", env.book.asked, env.looker.asked())
	}
}

func TestSiteLookupApp_ADatabaseFaultIsAFaultNotAnAnswer(t *testing.T) {
	env := newSLAEnv(t)
	env.book.holderErr = errors.New("the database is away")
	if code, _, raw := env.ask(t, `{"site":"example.com"}`); code != http.StatusInternalServerError || strings.Contains(raw, "away") {
		t.Errorf("a failed holder read: code %d (%s), want 500 without the cause", code, raw)
	}
	env.book.holderErr, env.book.limitErr = nil, errors.New("the database is away")
	if code, _, raw := env.ask(t, `{"site":"example.com"}`); code != http.StatusInternalServerError || strings.Contains(raw, "away") {
		t.Errorf("a failed limit read: code %d (%s), want 500 without the cause", code, raw)
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v although the team's half failed", got)
	}
}

// The typed address is in no log line, whatever happens to the request (the public route's rule and its test's twin).
func TestSiteLookupApp_LogsNoAddress(t *testing.T) {
	var logged bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	env := newSLAEnv(t)
	env.look(t, "example.com")
	env.look(t, "example.com") // kept
	env.look(t, "down.com")
	env.look(t, "evil.com")
	env.look(t, "printer.local")
	env.look(t, "mine.com")
	env.look(t, "theirs.com")
	env.book.holderErr = errors.New("the database is away")
	env.ask(t, `{"site":"holderfault.com"}`) // this one does log
	env.book.holderErr = nil
	env.mr.Close()
	env.look(t, "moved.net") // the limit store is down: this one logs too

	out := logged.String()
	if !strings.Contains(out, "rate limit store unavailable") || !strings.Contains(out, "reading who holds the address failed") {
		t.Fatalf("the log was not captured (%q): the check below proves nothing", out)
	}
	for _, host := range []string{"example.com", "down.com", "evil.com", "printer.local", "mine.com", "theirs.com", "holderfault.com", "moved.net"} {
		if strings.Contains(out, host) {
			t.Errorf("the log names %s:\n%s", host, out)
		}
	}
}

// TestSiteLookupApp_ATeamsOwnBinnedSiteCarriesItsID (10-12-2026): the team's own site in the bin is answered with its
// id, so the screen can offer to restore it; the answer is otherwise today's, byte for byte. A role limited to other
// sites gets "pending_deletion" with no id, and another team's binned site stays "taken" with no id.
//
// MUTATION CHECK: drop the role check from the pending branch and the scoped role gets the id; hand the id over for
// another team's site (the database half, TestSiteAddressHolder) and the theirbin case gets it.
func TestSiteLookupApp_ATeamsOwnBinnedSiteCarriesItsID(t *testing.T) {
	const binned = "44444444-4444-4444-8444-444444444444"
	env := newSLAEnv(t)
	if code, _, raw := env.ask(t, `{"site":"binned.com"}`); code != http.StatusOK ||
		strings.TrimSpace(raw) != `{"host":"binned.com","add":"pending_deletion","site_id":"`+binned+`"}` {
		t.Errorf("the team's own binned site: %d %s; want pending_deletion with its id and nothing else", code, raw)
	}
	if _, _, raw := env.ask(t, `{"site":"theirbin.com"}`); strings.TrimSpace(raw) != `{"host":"theirbin.com","add":"taken"}` {
		t.Errorf("another team's binned site: %s; want taken, no id", raw)
	}

	env.role = slaScopedRole
	env.book.scoped[slaScopedRole] = true
	env.book.grants[slaScopedRole] = map[string]bool{"77777777-7777-4777-8777-777777777777": true}
	if _, _, raw := env.ask(t, `{"site":"binned.com"}`); strings.TrimSpace(raw) != `{"host":"binned.com","add":"pending_deletion"}` {
		t.Errorf("a role limited to other sites: %s; want pending_deletion with no id, as before", raw)
	}
	env.book.grants[slaScopedRole] = map[string]bool{binned: true}
	if ans := env.look(t, "binned.com"); ans.Add != "pending_deletion" || ans.SiteID != binned {
		t.Errorf("a role granted the binned site: %+v; want pending_deletion with its id", ans)
	}
}
