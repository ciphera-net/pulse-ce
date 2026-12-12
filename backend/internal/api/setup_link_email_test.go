package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The setup link email (POST /api/v1/sites/:id/setup-link). The route's permission (sites.edit) and the demo site's
// fence are the mount's, held by cmd/server (setup_link_mount_test.go, demo_site_readonly_test.go); these tests mount
// the handler alone, with a session the test sets, a stand-in for the database and a real Redis protocol (miniredis).

const (
	slkTeam      = "11111111-1111-4111-8111-111111111111"
	slkOtherTeam = "22222222-2222-4222-8222-222222222222"
	slkPerson    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	slkOther     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	slkSite      = "0b000000-0000-4000-8000-000000000001"
	slkSecond    = "0b000000-0000-4000-8000-000000000002"
	slkBinned    = "0b000000-0000-4000-8000-000000000003"
	slkTheirs    = "0b000000-0000-4000-8000-000000000004"
	slkVue       = "0b000000-0000-4000-8000-000000000005"
	slkNone      = "0b000000-0000-4000-8000-000000000006"
	slkOdd       = "0b000000-0000-4000-8000-000000000007"
	// slkApp is the dashboard's origin as the config holds it, with the trailing slash an operator may leave.
	slkApp = "https://pulse.example/"
)

// slkProduced is one produce the route asked for.
type slkProduced struct {
	ctxErr  error
	org     string
	typ     notifications.NotificationType
	payload string
	link    string
	opts    messaging.ProduceOpts
}

type slkStore struct {
	mu       sync.Mutex
	sites    map[string]*database.Site
	produced []slkProduced
	failWith error
}

func (s *slkStore) GetSiteByID(_ context.Context, id string) (*database.Site, error) {
	if site, ok := s.sites[id]; ok {
		cp := *site
		return &cp, nil
	}
	return nil, nil
}

func (s *slkStore) ProduceRequestedEvent(ctx context.Context, organizationID string, typ notifications.NotificationType,
	payload json.RawMessage, linkURL string, opts messaging.ProduceOpts) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.produced = append(s.produced, slkProduced{ctxErr: ctx.Err(), org: organizationID, typ: typ, payload: string(payload),
		link: linkURL, opts: opts})
	if s.failWith != nil {
		return "", s.failWith
	}
	return "ev-" + strconv.Itoa(len(s.produced)), nil
}

func (s *slkStore) all() []slkProduced {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]slkProduced(nil), s.produced...)
}

type slkEnv struct {
	r      *gin.Engine
	mr     *miniredis.Miniredis
	rdb    *redis.Client
	store  *slkStore
	person string
	team   string
	// ctx is the request's context; a test may cancel it.
	ctx context.Context
}

func newSLKEnv(t *testing.T) *slkEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	mine, theirs := slkTeam, slkOtherTeam
	wp, next, vue, odd := "wordpress", "nextjs", "vue", "evil.example"
	binned := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	env := &slkEnv{
		r: gin.New(), mr: mr, person: slkPerson, team: slkTeam, ctx: context.Background(),
		store: &slkStore{sites: map[string]*database.Site{
			slkSite:   {ID: slkSite, OrganizationID: &mine, Domain: "example.com", Name: "A name nobody outside sees", DetectedFramework: &wp},
			slkSecond: {ID: slkSecond, OrganizationID: &mine, Domain: "second.example", DetectedFramework: &next},
			slkBinned: {ID: slkBinned, OrganizationID: &mine, Domain: "binned.example", DeletedAt: &binned},
			slkTheirs: {ID: slkTheirs, OrganizationID: &theirs, Domain: "theirs.example"},
			// A platform a person picked that detect cannot name, none at all, and a stored id that is not a platform.
			slkVue:  {ID: slkVue, OrganizationID: &mine, Domain: "vue.example", DetectedFramework: &vue},
			slkNone: {ID: slkNone, OrganizationID: &mine, Domain: "none.example"},
			slkOdd:  {ID: slkOdd, OrganizationID: &mine, Domain: "odd.example", DetectedFramework: &odd},
		}},
	}
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	env.rdb = rdb
	group := env.r.Group("/api/v1", func(c *gin.Context) {
		if env.person != "" {
			c.Set("userID", env.person)
		}
		if env.team != "" {
			c.Set("organizationID", env.team)
		}
		c.Next()
	})
	group.POST("/sites/:id/setup-link", SetupLinkEmailHandler(env.store, rdb, slkApp))
	return env
}

// ask posts to the route for siteID with body (nil sends none) and returns the status, the decoded answer and the
// recorder.
func (e *slkEnv) ask(t *testing.T, siteID string, body []byte) (int, map[string]any, *httptest.ResponseRecorder) {
	t.Helper()
	w := httptest.NewRecorder()
	var rd *bytes.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites/"+siteID+"/setup-link", rd).WithContext(e.ctx)
	req.Header.Set("Content-Type", "application/json")
	e.r.ServeHTTP(w, req)
	var ans map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	return w.Code, ans, w
}

// TestSetupLink_SendsTheLinkToThePersonWhoAsked: 202 {"sent": true}, and one event to Iris: the setup link, addressed
// to the signed-in person by id and nobody else, filed under the site's team and the site, with the site's domain and
// its platform's name, and the dashboard's own page for the site as the link (FRONTEND_URL, never the API host).
func TestSetupLink_SendsTheLinkToThePersonWhoAsked(t *testing.T) {
	env := newSLKEnv(t)
	sent := testutil.ToFloat64(metrics.SetupLinkEmailsTotal.WithLabelValues("sent"))
	code, ans, w := env.ask(t, slkSite, nil)
	if code != http.StatusAccepted || ans["sent"] != true || len(ans) != 1 {
		t.Fatalf("answer %d %s; want 202 {\"sent\":true}", code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", got)
	}
	calls := env.store.all()
	if len(calls) != 1 {
		t.Fatalf("%d produce(s), want 1", len(calls))
	}
	p := calls[0]
	if p.typ != notifications.IdentitySetupLink || p.org != slkTeam {
		t.Errorf("type %q team %q", p.typ, p.org)
	}
	want := messaging.Subject{SubjectType: "ciphera_user", SubjectRef: slkPerson}
	if len(p.opts.Recipients) != 1 || p.opts.Recipients[0] != want {
		t.Errorf("recipients %v, want exactly %v", p.opts.Recipients, want)
	}
	if p.opts.SiteID == nil || *p.opts.SiteID != slkSite {
		t.Errorf("site %v, want %s", p.opts.SiteID, slkSite)
	}
	if p.opts.DedupKey != "" {
		t.Errorf("dedup key %q set by the route: each request is its own email, minted once by the produce", p.opts.DedupKey)
	}
	if p.payload != `{"domain":"example.com","platform":"WordPress"}` {
		t.Errorf("payload %s", p.payload)
	}
	if p.link != "https://pulse.example/sites/"+slkSite {
		t.Errorf("link %q, want the dashboard's page for the site", p.link)
	}
	if got := testutil.ToFloat64(metrics.SetupLinkEmailsTotal.WithLabelValues("sent")) - sent; got != 1 {
		t.Errorf("sent counted %v times, want 1", got)
	}
}

// TestSetupLink_ThePlatformComesFromTheFixedListOrNotAtAll: the platform is the display name of the platform stored on
// the site from detect's list; a stored id the list does not name (a pick Pulse cannot detect, or anything else a
// client stored) sends no platform at all, so the email says "your platform". The stored id itself never travels.
func TestSetupLink_ThePlatformComesFromTheFixedListOrNotAtAll(t *testing.T) {
	env := newSLKEnv(t)
	for site, want := range map[string]string{
		slkSecond: `{"domain":"second.example","platform":"Next.js"}`,
		slkVue:    `{"domain":"vue.example"}`,
		slkNone:   `{"domain":"none.example"}`,
		slkOdd:    `{"domain":"odd.example"}`,
	} {
		env.mr.FlushAll()
		before := len(env.store.all())
		if code, _, w := env.ask(t, site, nil); code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", site, code, w.Body.String())
		}
		calls := env.store.all()
		if len(calls) != before+1 {
			t.Fatalf("%s: no produce", site)
		}
		if got := calls[len(calls)-1].payload; got != want {
			t.Errorf("%s: payload %s, want %s", site, got, want)
		}
	}
}

// TestSetupLink_FivePerPersonPerHour: the sixth request in a person's hour is refused with 429, its rate_limited code
// and how long until the hour ends (in the body and in Retry-After), and sends nothing. The count is the person's,
// whatever the site: another site of theirs shares it, another person does not. When the hour ends they may ask again.
func TestSetupLink_FivePerPersonPerHour(t *testing.T) {
	env := newSLKEnv(t)
	limited := testutil.ToFloat64(metrics.SetupLinkEmailsTotal.WithLabelValues("limited"))
	for i := 1; i <= 5; i++ {
		site := slkSite
		if i%2 == 0 {
			site = slkSecond
		}
		if code, _, w := env.ask(t, site, nil); code != http.StatusAccepted {
			t.Fatalf("request %d: %d %s; want 202", i, code, w.Body.String())
		}
	}
	env.mr.FastForward(20 * time.Minute)
	code, ans, w := env.ask(t, slkSecond, nil)
	if code != http.StatusTooManyRequests || ans["error"] != "rate_limited" {
		t.Fatalf("the sixth request: %d %s; want 429 rate_limited", code, w.Body.String())
	}
	wait, ok := ans["retry_after_seconds"].(float64)
	if !ok || wait != float64(int(wait)) || wait < 2390 || wait > 2400 {
		t.Errorf("retry_after_seconds %v, want the whole seconds left in the hour (about 2400)", ans["retry_after_seconds"])
	}
	if got := w.Header().Get("Retry-After"); got != strconv.Itoa(int(wait)) {
		t.Errorf("Retry-After %q, want %v", got, wait)
	}
	if len(ans) != 2 {
		t.Errorf("answer %s carries more than its two keys", w.Body.String())
	}
	if n := len(env.store.all()); n != 5 {
		t.Errorf("%d produce(s), want 5: a refused request must send nothing", n)
	}
	if got := testutil.ToFloat64(metrics.SetupLinkEmailsTotal.WithLabelValues("limited")) - limited; got != 1 {
		t.Errorf("limited counted %v times, want 1", got)
	}

	// Another person's hour is their own.
	env.person = slkOther
	if code, _, w := env.ask(t, slkSite, nil); code != http.StatusAccepted {
		t.Errorf("another person: %d %s; want 202", code, w.Body.String())
	}

	// The hour ends: the first person may ask again.
	env.person = slkPerson
	env.mr.FastForward(41 * time.Minute)
	if code, _, w := env.ask(t, slkSite, nil); code != http.StatusAccepted {
		t.Errorf("after the hour: %d %s; want 202", code, w.Body.String())
	}
}

// TestSetupLink_RefusesWhatIsNotTheirsAndCountsNothing: another team's site, a site waiting to be deleted, a site nobody
// has, a malformed id and a request without a person are refused before anything is counted or sent.
func TestSetupLink_RefusesWhatIsNotTheirsAndCountsNothing(t *testing.T) {
	env := newSLKEnv(t)
	for _, c := range []struct {
		site string
		want int
	}{
		{slkTheirs, http.StatusForbidden},
		{slkBinned, http.StatusNotFound},
		{"0b000000-0000-4000-8000-0000000000ff", http.StatusNotFound},
		{"not-a-uuid", http.StatusBadRequest},
	} {
		if code, _, w := env.ask(t, c.site, nil); code != c.want {
			t.Errorf("%s: %d %s; want %d", c.site, code, w.Body.String(), c.want)
		}
	}
	env.person = ""
	if code, _, w := env.ask(t, slkSite, nil); code != http.StatusUnauthorized {
		t.Errorf("without a person: %d %s; want 401", code, w.Body.String())
	}
	if n := len(env.store.all()); n != 0 {
		t.Errorf("%d produce(s) from refused requests", n)
	}
	if keys := env.mr.Keys(); len(keys) != 0 {
		t.Errorf("refused requests were counted: %v", keys)
	}
}

// TestSetupLink_TakesNoBody: nothing the client sends reaches the email, so a body is refused, whatever it holds; none,
// or an empty object, is the request.
func TestSetupLink_TakesNoBody(t *testing.T) {
	env := newSLKEnv(t)
	for _, body := range []string{`{"platform":"Next.js, then click here"}`, `{"domain":"evil.example"}`, `{"link":"https://evil.example"}`,
		`[]`, `"x"`, `{}{}`, `{}}`, `{}]`, `null`, `{` + strings.Repeat(" ", 80) + `}`} {
		if code, _, w := env.ask(t, slkSite, []byte(body)); code != http.StatusBadRequest {
			t.Errorf("body %.40q: %d %s; want 400", body, code, w.Body.String())
		}
	}
	if n := len(env.store.all()); n != 0 {
		t.Fatalf("%d produce(s) from requests with a body", n)
	}
	for _, body := range [][]byte{nil, []byte(`{}`), []byte(" {} \n")} {
		if code, _, w := env.ask(t, slkSite, body); code != http.StatusAccepted {
			t.Errorf("body %q: %d %s; want 202", body, code, w.Body.String())
		}
	}
	for _, p := range env.store.all() {
		if p.payload != `{"domain":"example.com","platform":"WordPress"}` || p.link != "https://pulse.example/sites/"+slkSite {
			t.Errorf("payload %s link %s", p.payload, p.link)
		}
	}
}

// TestSetupLink_IrisNotTakingItIsAnError: when Iris does not take the event the person is told it was not sent (502),
// never that it is on its way. The place in the hour stays taken: whether Iris holds it is not known.
func TestSetupLink_IrisNotTakingItIsAnError(t *testing.T) {
	env := newSLKEnv(t)
	failed := testutil.ToFloat64(metrics.SetupLinkEmailsTotal.WithLabelValues("failed"))
	env.store.failWith = errors.New("iris: unavailable")
	code, ans, w := env.ask(t, slkSite, nil)
	if code != http.StatusBadGateway || ans["error"] != "not_sent" || ans["sent"] != nil {
		t.Fatalf("Iris down: %d %s; want 502 not_sent", code, w.Body.String())
	}
	if got := testutil.ToFloat64(metrics.SetupLinkEmailsTotal.WithLabelValues("failed")) - failed; got != 1 {
		t.Errorf("failed counted %v times, want 1", got)
	}
}

// TestSetupLink_WithoutTheLimitStoreNothingIsSent: the limit cannot be kept, so nothing is sent (503 busy), with no
// Redis at all and with one that does not answer.
func TestSetupLink_WithoutTheLimitStoreNothingIsSent(t *testing.T) {
	env := newSLKEnv(t)
	env.mr.Close()
	if code, ans, w := env.ask(t, slkSite, nil); code != http.StatusServiceUnavailable || ans["error"] != "busy" {
		t.Errorf("Redis down: %d %s; want 503 busy", code, w.Body.String())
	}
	r := gin.New()
	r.POST("/api/v1/sites/:id/setup-link", func(c *gin.Context) {
		c.Set("userID", slkPerson)
		c.Set("organizationID", slkTeam)
		c.Next()
	}, SetupLinkEmailHandler(env.store, nil, slkApp))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sites/"+slkSite+"/setup-link", nil)
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("no Redis: %d %s; want 503", w.Code, w.Body.String())
	}
	if n := len(env.store.all()); n != 0 {
		t.Errorf("%d produce(s) without a limit store", n)
	}
}

// slkLeaveAfterCount ends the request's context the moment the limit store has answered the count (the script, run as
// EVALSHA or EVAL; the connection's own set-up commands are not it), as a person closing the page right after the count
// would: what follows is the produce.
type slkLeaveAfterCount struct{ leave context.CancelFunc }

func (h slkLeaveAfterCount) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h slkLeaveAfterCount) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if name := cmd.Name(); err == nil && (name == "evalsha" || name == "eval") {
			h.leave()
		}
		return err
	}
}
func (h slkLeaveAfterCount) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestSetupLink_LeavingThePageDoesNotTakeItBack: the person asked, so once the request is counted the produce runs on a
// context their leaving does not end, and the email goes.
func TestSetupLink_LeavingThePageDoesNotTakeItBack(t *testing.T) {
	env := newSLKEnv(t)
	ctx, leave := context.WithCancel(context.Background())
	env.ctx = ctx
	env.rdb.AddHook(slkLeaveAfterCount{leave: leave})
	if code, _, w := env.ask(t, slkSite, nil); code != http.StatusAccepted {
		t.Fatalf("%d %s; want 202", code, w.Body.String())
	}
	if ctx.Err() == nil {
		t.Fatal("the request's context did not end: this test checks nothing")
	}
	calls := env.store.all()
	if len(calls) != 1 {
		t.Fatalf("%d produce(s), want 1", len(calls))
	}
	if calls[0].ctxErr != nil {
		t.Errorf("the produce ran on the request's ended context: %v", calls[0].ctxErr)
	}
}

// TestSetupLink_LogsNoDomainNoPerson: the route's log lines name the site by id and the event, never the site's domain
// or the person.
func TestSetupLink_LogsNoDomainNoPerson(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	env := newSLKEnv(t)
	env.ask(t, slkSite, nil)
	env.store.failWith = errors.New("iris: unavailable")
	env.ask(t, slkSite, nil)
	out := logs.String()
	if !strings.Contains(out, "site_id="+slkSite) {
		t.Fatalf("the log names no site: %q", out)
	}
	for _, banned := range []string{"example.com", slkPerson} {
		if strings.Contains(out, banned) {
			t.Errorf("the log carries %q: %q", banned, out)
		}
	}
}
