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
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// slLooker stands in for detect.LookupSite: it answers the hosts it was given, and records what it was asked.
type slLooker struct {
	mu    sync.Mutex
	calls []string
	sites map[string]*detect.Site
	hold  chan struct{} // when set, a look waits on it (or on its context)
}

func (l *slLooker) Lookup(ctx context.Context, host string) (*detect.Site, error) {
	l.mu.Lock()
	l.calls = append(l.calls, host)
	hold := l.hold
	l.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s, ok := l.sites[host]; ok {
		return s, nil
	}
	return nil, errors.New("no answer")
}

func (l *slLooker) asked() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

type slEnv struct {
	r      *gin.Engine
	mr     *miniredis.Miniredis
	looker *slLooker
	flags  *featurestest.Fake
}

func newSLEnv(t *testing.T) *slEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	env := &slEnv{r: gin.New(), mr: mr, flags: featurestest.New(), looker: &slLooker{sites: map[string]*detect.Site{
		"example.com":     {FinalHost: "example.com", Status: 200, Name: "Example", Framework: "wordpress"},
		"www.onlywww.org": {FinalHost: "www.onlywww.org", Status: 200, Name: "Only WWW"},
		"moved.net":       {FinalHost: "www.elsewhere.io", Status: 200, Name: "Elsewhere"},
		"wall.com":        {FinalHost: "wall.com", Status: 403},
		"evil.com":        {FinalHost: "evil.com", Status: 200, Name: "internal admin"},
		"www.evil.com":    {FinalHost: "www.evil.com", Status: 200, Name: "internal admin"},
		"half.com":        {FinalHost: "half.com", Status: 200, Name: "metadata"},
	}}}
	resolver := ssResolver{
		"example.com":     {"93.184.215.14"},
		"www.example.com": {"93.184.215.14"},
		"www.onlywww.org": {"93.184.215.15"},
		"moved.net":       {"1.1.1.1"},
		"wall.com":        {"1.1.1.1"},
		"down.com":        {"1.1.1.1"},
		"www.down.com":    {"1.1.1.1"},
		"evil.com":        {"10.96.0.1"},
		"www.evil.com":    {"192.168.1.10"},
		"half.com":        {"1.1.1.1", "169.254.169.254"},
	}
	if !MountSiteLookup(env.r, env.flags, rdb, env.looker, resolver, func(c *gin.Context) { c.Next() },
		SiteLookupOrigins("https://id.ciphera.net, http://localhost:3001"), nil) {
		t.Fatal("route not mounted")
	}
	return env
}

// request sends one look with the headers a test names; "" leaves a header out.
func (e *slEnv) request(site, origin, contentType string) (int, map[string]string) {
	body, _ := json.Marshal(map[string]string{"site": site})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, PathSiteLookup, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	req.RemoteAddr = "203.0.113.7:1234"
	e.r.ServeHTTP(w, req)
	var out map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (e *slEnv) postFrom(t *testing.T, site, remote string) (int, SiteLookupAnswer, map[string]string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"site": site})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, PathSiteLookup, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	e.r.ServeHTTP(w, req)
	var ans SiteLookupAnswer
	var errBody map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	_ = json.Unmarshal(w.Body.Bytes(), &errBody)
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	return w.Code, ans, errBody
}

func (e *slEnv) post(t *testing.T, site string) (int, SiteLookupAnswer, map[string]string) {
	t.Helper()
	return e.postFrom(t, site, "203.0.113.7:1234")
}

// lowerSL lowers one limit for a test and puts it back.
func lowerSL(t *testing.T, limit *int64, to int64) {
	t.Helper()
	was := *limit
	*limit = to
	t.Cleanup(func() { *limit = was })
}

func TestSiteLookup_FoundNamesTheSiteAndItsPlatform(t *testing.T) {
	env := newSLEnv(t)
	// * What a visitor pastes: a scheme, "www.", capitals, a path. Only the bare host is asked and answered.
	code, ans, _ := env.post(t, "https://WWW.Example.com/pricing?x=1")
	if code != http.StatusOK {
		t.Fatalf("code = %d, want 200", code)
	}
	want := SiteLookupAnswer{Status: "found", Host: "example.com", Name: "Example", Platform: &SiteLookupPlatform{ID: "wordpress", Name: "WordPress"}}
	if ans.Status != want.Status || ans.Host != want.Host || ans.Name != want.Name || ans.FinalHost != "" ||
		ans.Platform == nil || *ans.Platform != *want.Platform {
		t.Errorf("answer = %+v (platform %+v), want %+v (platform %+v)", ans, ans.Platform, want, want.Platform)
	}
	if got := env.looker.asked(); len(got) != 1 || got[0] != "example.com" {
		t.Errorf("asked %v, want [example.com]", got)
	}
}

func TestSiteLookup_TriesWWWWhenTheBareHostGivesNoAnswer(t *testing.T) {
	env := newSLEnv(t)
	code, ans, _ := env.post(t, "onlywww.org")
	if code != http.StatusOK || ans.Status != "found" || ans.Host != "onlywww.org" || ans.Name != "Only WWW" || ans.FinalHost != "" {
		t.Errorf("code %d, answer %+v; want found for onlywww.org, named Only WWW, no final host", code, ans)
	}
	// * onlywww.org does not resolve, so only the www name is asked.
	if got := env.looker.asked(); len(got) != 1 || got[0] != "www.onlywww.org" {
		t.Errorf("asked %v, want [www.onlywww.org]", got)
	}
}

func TestSiteLookup_SaysWhereTheVisitEndedWhenThatIsAnotherSite(t *testing.T) {
	env := newSLEnv(t)
	_, ans, _ := env.post(t, "moved.net")
	if ans.Status != "found" || ans.Host != "moved.net" || ans.FinalHost != "elsewhere.io" {
		t.Errorf("answer = %+v, want found, host moved.net, final host elsewhere.io", ans)
	}
}

// An error page or a bot wall is an answer: the address is alive, with nothing to show for it.
func TestSiteLookup_AnAnswerWithoutANameIsStillFound(t *testing.T) {
	env := newSLEnv(t)
	_, ans, _ := env.post(t, "wall.com")
	if ans.Status != "found" || ans.Host != "wall.com" || ans.Name != "" || ans.Platform != nil {
		t.Errorf("answer = %+v, want found with no name and no platform", ans)
	}
}

func TestSiteLookup_UnreachableWhenNeitherAddressAnswers(t *testing.T) {
	env := newSLEnv(t)
	code, ans, _ := env.post(t, "down.com")
	if code != http.StatusOK || ans.Status != "unreachable" || ans.Host != "down.com" || ans.Name != "" {
		t.Errorf("code %d, answer %+v; want 200 unreachable for down.com", code, ans)
	}
	if got := strings.Join(env.looker.asked(), ","); got != "down.com,www.down.com" {
		t.Errorf("asked %q, want down.com,www.down.com", got)
	}
	// * A name that does not exist is not asked at all.
	env2 := newSLEnv(t)
	_, ans, _ = env2.post(t, "no-such-name.org")
	if ans.Status != "unreachable" || len(env2.looker.asked()) != 0 {
		t.Errorf("answer %+v, asked %v; want unreachable and nothing asked", ans, env2.looker.asked())
	}
}

// A name that resolves to an address that is not public is never read, whatever would answer there.
// The looker here WOULD answer for these hosts, so "unreachable" proves the route did not ask.
func TestSiteLookup_NeverReadsAHostThatResolvesToAPrivateAddress(t *testing.T) {
	for _, site := range []string{"evil.com", "half.com"} {
		env := newSLEnv(t)
		code, ans, _ := env.post(t, site)
		if code != http.StatusOK || ans.Status != "unreachable" || ans.Name != "" {
			t.Errorf("%s: code %d, answer %+v; want 200 unreachable with no name", site, code, ans)
		}
		if got := env.looker.asked(); len(got) != 0 {
			t.Errorf("%s: the looker was asked %v; a private address must never be read", site, got)
		}
	}
}

func TestSiteLookup_RefusesWhatIsNotASite(t *testing.T) {
	env := newSLEnv(t)
	for _, site := range []string{"10.0.0.1", "[::1]", "localhost", "intranet", "printer.local", "db.internal",
		"kubernetes.default.svc", "127.1", "ftp://example.com", "exa mple.com", "a_b.example.com"} {
		code, _, errBody := env.post(t, site)
		if code != http.StatusUnprocessableEntity || errBody["error"] != "invalid" {
			t.Errorf("%q: code %d, body %v; want 422 invalid", site, code, errBody)
		}
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for input that is not a site", got)
	}
}

func TestSiteLookup_RefusesABadBody(t *testing.T) {
	env := newSLEnv(t)
	for name, body := range map[string]string{
		"not JSON":   `site=example.com`, // sent as JSON, and is not
		"no site":    `{}`,
		"empty site": `{"site":""}`,
		"too long":   `{"site":"` + strings.Repeat("a", 301) + `.com"}`,
		"too large":  `{"site":"example.com","pad":"` + strings.Repeat("x", 2000) + `"}`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, PathSiteLookup, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		env.r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", name, w.Code)
		}
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for a bad body", got)
	}
}

func TestSiteLookup_AnswersASecondLookFromTheCache(t *testing.T) {
	env := newSLEnv(t)
	_, first, _ := env.post(t, "example.com")
	_, second, _ := env.post(t, "www.example.com") // the same site, typed another way
	if first.Status != "found" || second.Status != "found" || second.Name != "Example" || second.Platform == nil {
		t.Fatalf("first %+v, second %+v; want found twice", first, second)
	}
	if got := env.looker.asked(); len(got) != 1 {
		t.Errorf("asked %v, want one look for two requests", got)
	}
	// * Ten minutes later the site is read again.
	env.mr.FastForward(siteLookupFoundTTL + time.Second)
	env.post(t, "example.com")
	if got := env.looker.asked(); len(got) != 2 {
		t.Errorf("asked %v after the cache ended, want a second look", got)
	}
}

func TestSiteLookup_AsksAgainAfterAMinuteWhenASiteDidNotAnswer(t *testing.T) {
	env := newSLEnv(t)
	env.post(t, "down.com")
	env.post(t, "down.com")
	if got := env.looker.asked(); len(got) != 2 {
		t.Fatalf("asked %v, want the two addresses of one look for two requests", got)
	}
	env.mr.FastForward(siteLookupMissTTL + time.Second)
	env.post(t, "down.com")
	if got := env.looker.asked(); len(got) != 4 {
		t.Errorf("asked %v after a minute, want a second look", got)
	}
}

func TestSiteLookup_LimitsAVisitorByTheHourAndLeavesOthersAlone(t *testing.T) {
	lowerSL(t, &siteLookupPerHour, 3)
	env := newSLEnv(t)
	for i := 0; i < 3; i++ {
		if code, _, _ := env.post(t, "example.com"); code != http.StatusOK {
			t.Fatalf("look %d: code %d, want 200", i+1, code)
		}
	}
	code, _, errBody := env.post(t, "example.com")
	if code != http.StatusTooManyRequests || errBody["error"] != "limited" {
		t.Errorf("fourth look: code %d, body %v; want 429 limited", code, errBody)
	}
	// * The limit is a visitor's own: another address is served (from the cache here).
	if code, ans, _ := env.postFrom(t, "example.com", "198.51.100.9:5555"); code != http.StatusOK || ans.Status != "found" {
		t.Errorf("another visitor: code %d, answer %+v; want 200 found", code, ans)
	}
	// * An hour later the first visitor may ask again.
	env.mr.FastForward(time.Hour + time.Second)
	if code, _, _ := env.post(t, "example.com"); code != http.StatusOK {
		t.Errorf("after an hour: code %d, want 200", code)
	}
}

func TestSiteLookup_LimitsAVisitorByTheDay(t *testing.T) {
	lowerSL(t, &siteLookupPerDay, 2)
	env := newSLEnv(t)
	env.post(t, "example.com")
	env.post(t, "example.com")
	if code, _, errBody := env.post(t, "example.com"); code != http.StatusTooManyRequests || errBody["error"] != "limited" {
		t.Errorf("third look of the day: code %d, body %v; want 429 limited", code, errBody)
	}
}

// The daily budget counts fresh looks only: an answer from the cache costs nothing, for anybody.
func TestSiteLookup_TheDailyBudgetStopsFreshLooksAndNotCachedOnes(t *testing.T) {
	lowerSL(t, &siteLookupDailyBudget, 2)
	env := newSLEnv(t)
	env.post(t, "example.com") // fresh, 1
	env.post(t, "moved.net")   // fresh, 2
	if code, _, errBody := env.post(t, "wall.com"); code != http.StatusTooManyRequests || errBody["error"] != "limited" {
		t.Errorf("third fresh look: code %d, body %v; want 429 limited", code, errBody)
	}
	if code, ans, _ := env.post(t, "example.com"); code != http.StatusOK || ans.Status != "found" {
		t.Errorf("a cached look with the budget spent: code %d, answer %+v; want 200 found", code, ans)
	}
}

func TestSiteLookup_ThisReplicaAnswersBusyAtItsCap(t *testing.T) {
	lowerSL(t, &siteLookupPerReplica, 1)
	env := newSLEnv(t)
	env.looker.hold = make(chan struct{})
	done := make(chan int, 1)
	go func() {
		code, _, _ := env.post(t, "example.com")
		done <- code
	}()
	// * Wait until the first look is inside the looker.
	deadline := time.Now().Add(2 * time.Second)
	for len(env.looker.asked()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(env.looker.asked()) == 0 {
		t.Fatal("the first look never started")
	}
	code, _, errBody := env.postFrom(t, "moved.net", "198.51.100.9:5555")
	if code != http.StatusServiceUnavailable || errBody["error"] != "busy" {
		t.Errorf("a second look while one runs: code %d, body %v; want 503 busy", code, errBody)
	}
	close(env.looker.hold)
	if code := <-done; code != http.StatusOK {
		t.Errorf("the first look: code %d, want 200", code)
	}
	// * The slot is free again.
	env.looker.mu.Lock()
	env.looker.hold = nil
	env.looker.mu.Unlock()
	if code, _, _ := env.postFrom(t, "moved.net", "198.51.100.9:5555"); code != http.StatusOK {
		t.Errorf("after the first look ended: code %d, want 200", code)
	}
}

func TestSiteLookup_TheKillSwitchPausesItAndItFailsClosed(t *testing.T) {
	env := newSLEnv(t)
	env.flags.Set(features.SiteLookupDisabled, true)
	code, _, errBody := env.post(t, "example.com")
	if code != http.StatusServiceUnavailable || errBody["error"] != "paused" {
		t.Errorf("switch engaged: code %d, body %v; want 503 paused", code, errBody)
	}
	// * Not engaged, but the rules have not loaded: still paused.
	env.flags.Set(features.SiteLookupDisabled, false)
	env.flags.SetReady(false)
	code, _, errBody = env.post(t, "example.com")
	if code != http.StatusServiceUnavailable || errBody["error"] != "paused" {
		t.Errorf("rules not loaded: code %d, body %v; want 503 paused", code, errBody)
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v while paused", got)
	}
	// * The control: released and loaded, the same request is served.
	env.flags.SetReady(true)
	if code, ans, _ := env.post(t, "example.com"); code != http.StatusOK || ans.Status != "found" {
		t.Errorf("released: code %d, answer %+v; want 200 found", code, ans)
	}
}

// Without its limit store the route reads nothing: an unlimited reader of strangers' pages is the wrong failure.
func TestSiteLookup_AnswersBusyWhenTheLimitStoreIsDown(t *testing.T) {
	env := newSLEnv(t)
	env.mr.Close()
	code, _, errBody := env.post(t, "example.com")
	if code != http.StatusServiceUnavailable || errBody["error"] != "busy" {
		t.Errorf("code %d, body %v; want 503 busy", code, errBody)
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v with the limit store down", got)
	}
}

func TestSiteLookup_IsNotMountedWithoutItsParts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	pass := func(c *gin.Context) { c.Next() }
	if MountSiteLookup(gin.New(), featurestest.New(), rdb, nil, nil, pass, nil, nil) {
		t.Error("mounted without a looker")
	}
	if MountSiteLookup(gin.New(), featurestest.New(), nil, &slLooker{}, nil, pass, nil, nil) {
		t.Error("mounted without Redis")
	}
	if MountSiteLookup(gin.New(), nil, rdb, &slLooker{}, nil, pass, nil, nil) {
		t.Error("mounted without flags")
	}
}

// Another website cannot spend our looks through its visitors' browsers: a request that names an origin
// that is not ours is refused on the server, before anything is counted or read.
func TestSiteLookup_RefusesABrowserOnSomebodyElsesPage(t *testing.T) {
	lowerSL(t, &siteLookupPerHour, 1)
	env := newSLEnv(t)
	for _, origin := range []string{"https://evil.example", "https://pulse.ciphera.net", "https://id.ciphera.net.evil.example", "null"} {
		code, body := env.request("example.com", origin, "application/json")
		if code != http.StatusForbidden || body["error"] != "forbidden" {
			t.Errorf("origin %q: code %d, body %v; want 403 forbidden", origin, code, body)
		}
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for a foreign origin", got)
	}
	// * The control, and the proof that the refusals above spent none of the visitor's one look an hour:
	// * the sign-up page's origin is served.
	if code, body := env.request("example.com", "https://id.ciphera.net", "application/json"); code != http.StatusOK || body["status"] != "found" {
		t.Errorf("our own origin: code %d, body %v; want 200 found", code, body)
	}
}

// A body that is not sent as JSON is refused: that is what a cross-site form, or a script that skips the
// preflight, would send.
func TestSiteLookup_RefusesABodyThatIsNotSentAsJSON(t *testing.T) {
	lowerSL(t, &siteLookupPerHour, 1)
	env := newSLEnv(t)
	for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		code, body := env.request("example.com", "", contentType)
		if code != http.StatusUnsupportedMediaType || body["error"] != "bad_request" {
			t.Errorf("content type %q: code %d, body %v; want 415", contentType, code, body)
		}
	}
	if got := env.looker.asked(); len(got) != 0 {
		t.Errorf("the looker was asked %v for a body that is not JSON", got)
	}
	// * A caller with no Origin (not a browser on somebody's page) that speaks JSON is served.
	if code, body := env.request("example.com", "", "application/json; charset=utf-8"); code != http.StatusOK || body["status"] != "found" {
		t.Errorf("JSON with no origin: code %d, body %v; want 200 found", code, body)
	}
}

// The address a visitor typed is the choice of somebody who is about to sign up: it reaches no log line.
func TestSiteLookup_LogsNoHost(t *testing.T) {
	var logged bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(was) })

	env := newSLEnv(t)
	env.post(t, "example.com")
	env.post(t, "example.com") // cached
	env.post(t, "down.com")
	env.post(t, "evil.com")
	env.post(t, "printer.local")
	lowerSL(t, &siteLookupPerHour, 0)
	env.post(t, "moved.net") // limited
	env.mr.Close()
	env.post(t, "wall.com") // the limit store is down: this one does log

	out := logged.String()
	if !strings.Contains(out, "rate limit store unavailable") {
		t.Fatalf("the log was not captured (%q): the check below proves nothing", out)
	}
	for _, host := range []string{"example.com", "down.com", "evil.com", "printer.local", "moved.net", "wall.com"} {
		if strings.Contains(out, host) {
			t.Errorf("the log names %s:\n%s", host, out)
		}
	}
}

// --- CORS: the route answers the sign-up page's origin, and only it ---

func slCORSRouter(origins string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{FrontendURL: "https://pulse.ciphera.net", CORSOrigin: "https://pulse.ciphera.net", SiteLookupOrigins: origins}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, features.Off()))
	r.POST(PathSiteLookup, func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "found"}) })
	return r
}

func TestCORSMiddleware_SiteLookupAnswersItsOwnOrigins(t *testing.T) {
	r := slCORSRouter("https://id.ciphera.net, http://localhost:3001")
	for _, origin := range []string{"https://id.ciphera.net", "http://localhost:3001"} {
		for _, method := range []string{http.MethodOptions, http.MethodPost} {
			req := httptest.NewRequest(method, PathSiteLookup, strings.NewReader(`{"site":"example.com"}`))
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			h := w.Header()
			if got := h.Get("Access-Control-Allow-Origin"); got != origin {
				t.Errorf("%s from %s: Allow-Origin = %q, want the origin", method, origin, got)
			}
			if got := h.Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s from %s: Allow-Credentials = %q, want none", method, origin, got)
			}
			if got := h.Get("Access-Control-Allow-Methods"); got != "POST, OPTIONS" {
				t.Errorf("%s from %s: Allow-Methods = %q", method, origin, got)
			}
			if got := h.Get("Access-Control-Allow-Headers"); got != "Content-Type" {
				t.Errorf("%s from %s: Allow-Headers = %q, want Content-Type only", method, origin, got)
			}
			if got := h.Get("Vary"); !strings.Contains(got, "Origin") {
				t.Errorf("%s from %s: Vary = %q, want Origin", method, origin, got)
			}
			if method == http.MethodOptions && w.Code != http.StatusNoContent {
				t.Errorf("preflight from %s: code %d, want 204", origin, w.Code)
			}
		}
	}
}

// Any other origin gets no Allow-Origin, so its browser refuses the answer. That includes the dashboard's
// own origin and a request with no Origin at all: the general branch's allow-list and its proxy fallback
// (which would name the dashboard) do not reach this route.
func TestCORSMiddleware_SiteLookupAnswersNoOtherOrigin(t *testing.T) {
	r := slCORSRouter("https://id.ciphera.net")
	for _, origin := range []string{"https://evil.example", "https://pulse.ciphera.net", "https://id.ciphera.net.evil.example", "null", ""} {
		for _, method := range []string{http.MethodOptions, http.MethodPost} {
			req := httptest.NewRequest(method, PathSiteLookup, strings.NewReader(`{"site":"example.com"}`))
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s from %q: Allow-Origin = %q, want none", method, origin, got)
			}
			if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Errorf("%s from %q: Allow-Credentials = %q, want none", method, origin, got)
			}
		}
	}
}

// The control for the two tests above: the same middleware still answers the dashboard's origin, with
// credentials, on any other route, and the look-up's origin gets nothing there.
func TestCORSMiddleware_SiteLookupOriginsReachNoOtherRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{FrontendURL: "https://pulse.ciphera.net", CORSOrigin: "https://pulse.ciphera.net", SiteLookupOrigins: "https://id.ciphera.net"}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, features.Off()))
	r.POST("/api/v1/sites", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites", nil)
	req.Header.Set("Origin", "https://pulse.ciphera.net")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://pulse.ciphera.net" {
		t.Errorf("the dashboard on its own route: Allow-Origin = %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("the dashboard on its own route: Allow-Credentials = %q, want true", got)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/sites", nil)
	req.Header.Set("Origin", "https://id.ciphera.net")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("the look-up's origin on a dashboard route: Allow-Origin = %q, want none", got)
	}
}

// --- CORS: the public invite look-up answers the sign-up page's origin (invite mode) ---

const invitePath = "/api/v1/invite-links/aB3dE6gH9jK2"

func inviteCORSRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{FrontendURL: "https://pulse.ciphera.net", CORSOrigin: "https://pulse.ciphera.net", SiteLookupOrigins: "https://id.ciphera.net"}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, features.Off()))
	r.GET("/api/v1/invite-links/:code", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"team": "Acme", "role": "member"}) })
	r.POST("/api/v1/invite-links/:code/accept", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func TestCORSMiddleware_InviteLookupAnswersTheIDOrigin(t *testing.T) {
	r := inviteCORSRouter()
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		req := httptest.NewRequest(method, invitePath, nil)
		req.Header.Set("Origin", "https://id.ciphera.net")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		h := w.Header()
		if got := h.Get("Access-Control-Allow-Origin"); got != "https://id.ciphera.net" {
			t.Errorf("%s: Allow-Origin = %q, want the ID origin", method, got)
		}
		if got := h.Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("%s: Allow-Credentials = %q, want none", method, got)
		}
		if got := h.Get("Access-Control-Allow-Methods"); got != "GET, OPTIONS" {
			t.Errorf("%s: Allow-Methods = %q", method, got)
		}
		if method == http.MethodGet {
			if w.Code != http.StatusOK || w.Body.String() != `{"role":"member","team":"Acme"}` {
				t.Errorf("the answer changed: %d %s", w.Code, w.Body.String())
			}
		}
	}
}

func TestCORSMiddleware_InviteLookupAnswersNoOtherNewOrigin(t *testing.T) {
	r := inviteCORSRouter()
	for _, origin := range []string{"https://evil.example", "https://id.ciphera.net.evil.example", "null"} {
		req := httptest.NewRequest(http.MethodGet, invitePath, nil)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("from %q: Allow-Origin = %q, want none", origin, got)
		}
	}
	// The dashboard keeps what it had: its own origin, with credentials.
	req := httptest.NewRequest(http.MethodGet, invitePath, nil)
	req.Header.Set("Origin", "https://pulse.ciphera.net")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Header().Get("Access-Control-Allow-Origin") != "https://pulse.ciphera.net" || w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Errorf("the dashboard's answer changed: %v", w.Header())
	}
}

// The ID origin gets nothing on the accept route, which carries a session.
func TestCORSMiddleware_InviteLookupOriginDoesNotReachAccept(t *testing.T) {
	r := inviteCORSRouter()
	req := httptest.NewRequest(http.MethodPost, invitePath+"/accept", nil)
	req.Header.Set("Origin", "https://id.ciphera.net")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("accept: Allow-Origin = %q, want none", got)
	}
}
