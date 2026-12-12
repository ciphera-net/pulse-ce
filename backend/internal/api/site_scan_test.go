//go:build !community

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

type ssScanner struct {
	mu    sync.Mutex
	calls []string
	err   error
	delay time.Duration
}

func (s *ssScanner) Scan(ctx context.Context, target string) (*sitescan.Evidence, error) {
	s.mu.Lock()
	s.calls = append(s.calls, target)
	s.mu.Unlock()
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if s.err != nil {
		return nil, s.err
	}
	return sitescan.Decode([]byte(`{"page":{"status":200,"finalUrl":"https://example.com/"},
	  "requests":[{"host":"js.ciphera.net","path":"/script.js","type":"Script","scheme":"https"}],
	  "cookies":[{"name":"_x","domain":".tracker.net","path":"/","expires":-1}]}`))
}

func (s *ssScanner) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.calls) }

type ssCaptcha struct {
	calls atomic.Int32
	score int
	err   error
}

func (c *ssCaptcha) Validate(token, action, _, _ string) (*client.ValidationResult, error) {
	c.calls.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	if token != "good" || action != "site-scan" {
		// Exactly what the real client returns when the service refuses a token (its 401):
		// a result with Valid false and NO error. A fake that returned an error here hid a route
		// that never read Valid (any token started a scan on production, 18-11-2026).
		return &client.ValidationResult{Valid: false}, nil
	}
	return &client.ValidationResult{Valid: true, RiskScore: c.score}, nil
}

type ssEnv struct {
	r       *gin.Engine
	mr      *miniredis.Miniredis
	scanner *ssScanner
	captcha *ssCaptcha
	flags   *featurestest.Fake
}

// ssClock is the instant every site scan test runs at, unless it moves the clock itself (setSSClock): the middle of a
// minute, so no test's requests fall into two of the windows the limits are counted in.
var ssClock = time.Date(2026, 12, 12, 12, 0, 30, 0, time.UTC)

// setSSClock pins the clock the limits are counted by (siteScanNow) at at, for the rest of the test.
func setSSClock(t *testing.T, at time.Time) {
	t.Helper()
	prev := siteScanNow
	siteScanNow = func() time.Time { return at }
	t.Cleanup(func() { siteScanNow = prev })
}

func newSSEnv(t *testing.T) *ssEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setSSClock(t, ssClock)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	env := &ssEnv{r: gin.New(), mr: mr, scanner: &ssScanner{}, captcha: &ssCaptcha{score: 80}, flags: featurestest.New()}
	resolver := ssResolver{
		"example.com":     {"93.184.215.14"},
		"www.example.com": {"93.184.215.14"},
		"other.com":       {"1.1.1.1"},
		"evil.com":        {"10.96.0.1"},
		"half.com":        {"1.1.1.1", "169.254.169.254"},
	}
	if !MountSiteScan(env.r, env.flags, rdb, env.scanner, env.captcha, resolver, func(c *gin.Context) { c.Next() }) {
		t.Fatal("routes not mounted")
	}
	return env
}

func (e *ssEnv) post(t *testing.T, site, token string) (int, SiteScanState, map[string]string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"site": site, "captcha_token": token})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tools/site-scan", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:1234"
	e.r.ServeHTTP(w, req)
	var st SiteScanState
	var errBody map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	_ = json.Unmarshal(w.Body.Bytes(), &errBody)
	return w.Code, st, errBody
}

func (e *ssEnv) waitDone(t *testing.T, id string) SiteScanState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w := httptest.NewRecorder()
		e.r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tools/site-scan/"+id, nil))
		var st SiteScanState
		_ = json.Unmarshal(w.Body.Bytes(), &st)
		if w.Code == http.StatusOK && st.Status != "running" {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("scan %s never finished", id)
	return SiteScanState{}
}

func TestSiteScanRunsCachesAndAnswersFromTheCache(t *testing.T) {
	e := newSSEnv(t)
	code, st, _ := e.post(t, "https://Example.com/pricing?token=secret", "good")
	if code != http.StatusAccepted || st.Status != "running" || len(st.ID) != 32 || st.Host != "example.com" {
		t.Fatalf("start = %d %+v", code, st)
	}
	done := e.waitDone(t, st.ID)
	if done.Status != "done" || done.Result == nil || done.Result.Host != "example.com" {
		t.Fatalf("done = %+v", done)
	}
	if got := e.scanner.calls; len(got) != 1 || got[0] != "https://example.com/" {
		t.Fatalf("runner was asked for %v: only the homepage, never the pasted path or query", got)
	}
	if len(done.Result.Detections) != 1 || done.Result.Detections[0].ID != "pulse" || !done.Result.Cookies[0].ThirdParty {
		t.Errorf("result = %+v", done.Result)
	}
	// A second visitor within ten minutes gets the answer at once, and no new scan runs.
	code, cached, _ := e.post(t, "example.com", "good")
	if code != http.StatusOK || !cached.Cached || cached.Result == nil || e.scanner.count() != 1 {
		t.Fatalf("cached = %d %+v, scans %d", code, cached, e.scanner.count())
	}
	// The lock is released after the job.
	if e.mr.Exists(siteScanLockPrefix + siteScanHostKey("example.com")) {
		t.Error("lock left behind")
	}
}

func TestSiteScanJoinsARunningScanOfTheSameHost(t *testing.T) {
	e := newSSEnv(t)
	e.scanner.delay = 300 * time.Millisecond
	_, first, _ := e.post(t, "example.com", "good")
	code, second, _ := e.post(t, "https://example.com/", "good")
	if code != http.StatusAccepted || second.ID != first.ID {
		t.Fatalf("second = %d %+v, want the first scan's id %s", code, second, first.ID)
	}
	e.waitDone(t, first.ID)
	if e.scanner.count() != 1 {
		t.Fatalf("scans = %d, want 1", e.scanner.count())
	}
}

func TestSiteScanRefusals(t *testing.T) {
	e := newSSEnv(t)
	cases := []struct {
		site, token string
		code        int
		err         string
	}{
		{"evil.com", "good", http.StatusUnprocessableEntity, "not_public"},
		{"half.com", "good", http.StatusUnprocessableEntity, "not_public"},
		{"10.0.0.1", "good", http.StatusUnprocessableEntity, "not_public"},
		{"printer.local", "good", http.StatusUnprocessableEntity, "not_public"},
		{"nowhere.com", "good", http.StatusUnprocessableEntity, "no_such_site"},
		{"example.com", "bad", http.StatusForbidden, "captcha"},
		{"example.com", "", http.StatusForbidden, "captcha"},
	}
	for _, tc := range cases {
		code, _, body := e.post(t, tc.site, tc.token)
		if code != tc.code || body["error"] != tc.err {
			t.Errorf("%s/%s = %d %v, want %d %s", tc.site, tc.token, code, body, tc.code, tc.err)
		}
	}
	if e.scanner.count() != 0 {
		t.Errorf("a refused request reached the runner %d times", e.scanner.count())
	}
}

// A token the captcha service refuses comes back as Valid: false with no error, and is refused here
// before anything reaches the runner; a service error is refused the same way.
func TestSiteScanRefusedTokenIsRefused(t *testing.T) {
	e := newSSEnv(t)
	for _, token := range []string{"not-a-real-token", "x", "good-but-for-another-action"} {
		if code, _, body := e.post(t, "example.com", token); code != http.StatusForbidden || body["error"] != "captcha" {
			t.Errorf("token %q = %d %v, want 403 captcha", token, code, body)
		}
	}
	e.captcha.err = errors.New("captcha service unreachable")
	if code, _, body := e.post(t, "example.com", "good"); code != http.StatusForbidden || body["error"] != "captcha" {
		t.Errorf("service error = %d %v, want 403 captcha", code, body)
	}
	if e.scanner.count() != 0 {
		t.Errorf("a refused token reached the runner %d times", e.scanner.count())
	}
}

func TestSiteScanLowRiskScoreIsRefused(t *testing.T) {
	e := newSSEnv(t)
	e.captcha.score = 12
	if code, _, body := e.post(t, "example.com", "good"); code != http.StatusForbidden || body["error"] != "captcha" {
		t.Fatalf("low score = %d %v", code, body)
	}
}

// Review C6: the visitor limits run before the captcha is called, so a flood spends nothing of the
// validate budget the contact form shares.
func TestSiteScanVisitorLimitComesBeforeTheCaptcha(t *testing.T) {
	e := newSSEnv(t)
	defer func(v int64) { siteScanPerHour = v }(siteScanPerHour)
	siteScanPerHour = 3
	for i := 0; i < 3; i++ {
		e.post(t, "nowhere.com", "good")
	}
	before := e.captcha.calls.Load()
	for i := 0; i < 10; i++ {
		if code, _, body := e.post(t, "example.com", "good"); code != http.StatusTooManyRequests || body["error"] != "limited" {
			t.Fatalf("over the limit = %d %v", code, body)
		}
	}
	if after := e.captcha.calls.Load(); after != before {
		t.Fatalf("captcha called %d times over the limit, want 0", after-before)
	}
}

func TestSiteScanCaptchaBudgetIsCapped(t *testing.T) {
	e := newSSEnv(t)
	defer func(v, h int64) { siteScanCaptchaPerMin, siteScanPerHour = v, h }(siteScanCaptchaPerMin, siteScanPerHour)
	siteScanCaptchaPerMin, siteScanPerHour = 2, 100
	e.post(t, "example.com", "bad")
	e.post(t, "example.com", "bad")
	code, _, body := e.post(t, "example.com", "good")
	if code != http.StatusServiceUnavailable || body["error"] != "busy" || e.captcha.calls.Load() != 2 {
		t.Fatalf("third = %d %v, captcha calls %d", code, body, e.captcha.calls.Load())
	}
}

// * The captcha budget is a budget per minute of the limits' clock (siteScanNow), which every test here pins: the
// * two posts that spend it and the third it refuses are counted in one window however long the run takes, and a post
// * in the next minute has a budget again. On the wall clock, TestSiteScanCaptchaBudgetIsCapped failed whenever the
// * minute turned between its posts (R92, 12-12-2026).
// *
// * MUTATION CHECK: key the budget by time.Now() again and the post in the next minute is refused (the three run in
// * one wall-clock minute).
func TestSiteScanCaptchaBudgetFollowsTheClock(t *testing.T) {
	e := newSSEnv(t)
	defer func(v, h int64) { siteScanCaptchaPerMin, siteScanPerHour = v, h }(siteScanCaptchaPerMin, siteScanPerHour)
	siteScanCaptchaPerMin, siteScanPerHour = 2, 100
	last := time.Date(2026, 12, 12, 12, 0, 59, 900_000_000, time.UTC)
	setSSClock(t, last)
	e.post(t, "example.com", "bad")
	e.post(t, "example.com", "bad")
	if code, _, body := e.post(t, "example.com", "good"); code != http.StatusServiceUnavailable || body["error"] != "busy" {
		t.Fatalf("third in the minute = %d %v, want busy", code, body)
	}
	// * The next minute has a budget again: the captcha is asked. (What the post meets after the captcha is not this
	// * test's: a busy replica answers 503 too, so the captcha's calls are what is read.)
	setSSClock(t, last.Add(200*time.Millisecond))
	code, st, body := e.post(t, "example.com", "good")
	if e.captcha.calls.Load() != 3 {
		t.Fatalf("first in the next minute = %d %v, captcha calls %d; want the captcha asked again", code, body, e.captcha.calls.Load())
	}
	if code == http.StatusAccepted {
		// * The scan it started ends before the test does, so no job of this test is left running into the next.
		e.waitDone(t, st.ID)
	}
}

func TestSiteScanDailyBudget(t *testing.T) {
	e := newSSEnv(t)
	defer func(v int64) { siteScanDailyBudget = v }(siteScanDailyBudget)
	siteScanDailyBudget = 1
	_, first, _ := e.post(t, "example.com", "good")
	e.waitDone(t, first.ID)
	// A cached answer costs nothing of the budget; a fresh scan of another site does.
	if code, st, _ := e.post(t, "example.com", "good"); code != http.StatusOK || !st.Cached {
		t.Fatalf("cached = %d %+v", code, st)
	}
	if code, _, body := e.post(t, "other.com", "good"); code != http.StatusTooManyRequests || body["error"] != "daily_limit" {
		t.Fatalf("over budget = %d %v", code, body)
	}
}

// Review C11: the switch fails closed, and an engaged switch stops new scans.
func TestSiteScanKillSwitch(t *testing.T) {
	e := newSSEnv(t)
	e.flags.SetReady(false)
	if code, _, body := e.post(t, "example.com", "good"); code != http.StatusServiceUnavailable || body["error"] != "paused" {
		t.Fatalf("rules not loaded = %d %v, want paused (fails closed)", code, body)
	}
	e.flags.SetReady(true)
	e.flags.Set(features.SiteScanDisabled, true)
	if code, _, body := e.post(t, "example.com", "good"); code != http.StatusServiceUnavailable || body["error"] != "paused" {
		t.Fatalf("engaged = %d %v", code, body)
	}
	e.flags.Set(features.SiteScanDisabled, false)
	if code, _, _ := e.post(t, "example.com", "good"); code != http.StatusAccepted {
		t.Fatalf("released = %d", code)
	}
	if e.captcha.calls.Load() != 1 {
		t.Errorf("captcha called while paused")
	}
}

func TestSiteScanRedisDownIsARefusal(t *testing.T) {
	e := newSSEnv(t)
	e.mr.Close()
	if code, _, body := e.post(t, "example.com", "good"); code != http.StatusServiceUnavailable || body["error"] != "busy" {
		t.Fatalf("redis down = %d %v, want a refusal, never an unlimited scan", code, body)
	}
}

func TestSiteScanFailuresAreStatesAndNotCached(t *testing.T) {
	for err, want := range map[error]string{
		sitescan.ErrBusy:          "busy",
		sitescan.ErrRefused:       "not_public",
		errors.New("chrome died"): "failed",
		context.DeadlineExceeded:  "timeout",
	} {
		e := newSSEnv(t)
		e.scanner.err = err
		_, st, _ := e.post(t, "example.com", "good")
		done := e.waitDone(t, st.ID)
		if done.Status != "error" || done.Error != want {
			t.Errorf("%v = %+v, want error %s", err, done, want)
		}
		if e.mr.Exists(siteScanCachePrefix + siteScanHostKey("example.com")) {
			t.Errorf("%v was cached", err)
		}
	}
}

func TestSiteScanGetUnknownAndMalformedIDs(t *testing.T) {
	e := newSSEnv(t)
	for _, id := range []string{"0123456789abcdef0123456789abcdef", "nope", "../../etc"} {
		w := httptest.NewRecorder()
		e.r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/tools/site-scan/"+id, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", id, w.Code)
		}
	}
}

func TestMountSiteScanNeedsItsParts(t *testing.T) {
	r := gin.New()
	if MountSiteScan(r, featurestest.New(), nil, &ssScanner{}, &ssCaptcha{}, nil, func(c *gin.Context) {}) {
		t.Error("mounted without Redis")
	}
	if MountSiteScan(r, featurestest.New(), redis.NewClient(&redis.Options{}), nil, &ssCaptcha{}, nil, func(c *gin.Context) {}) {
		t.Error("mounted without a scanner")
	}
}
