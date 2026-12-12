package api

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const icSiteID = "11111111-1111-1111-1111-111111111111"
const icPath = "/sites/" + icSiteID + "/install-check"

type icSites struct{ site *database.Site }

func (s icSites) GetSiteByID(context.Context, string) (*database.Site, error) { return s.site, nil }

type icChecker struct {
	mu      sync.Mutex
	raw     json.RawMessage
	err     error
	release chan struct{}
	// releaseFor holds a check of one URL until its channel is closed, so a test can end two checks in an order of
	// its choosing.
	releaseFor map[string]chan struct{}
	urls       []string
}

func (f *icChecker) Verify(ctx context.Context, u string) (json.RawMessage, error) {
	f.mu.Lock()
	f.urls = append(f.urls, u)
	f.mu.Unlock()
	if f.release != nil {
		<-f.release
	}
	if ch := f.releaseFor[u]; ch != nil {
		<-ch
	}
	return f.raw, f.err
}

func icRouter(t *testing.T, checker InstallChecker, org string) (*gin.Engine, *redis.Client) {
	t.Helper()
	orgID := "org-1"
	return icRouterFor(t, checker, org, &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID})
}

// icRouterFor mounts the two routes over site, which the test may change between requests (its address, as a
// change of address does).
func icRouterFor(t *testing.T, checker InstallChecker, org string, site *database.Site) (*gin.Engine, *redis.Client) {
	t.Helper()
	r, rdb, _ := icRouterWithServer(t, checker, org, site)
	return r, rdb
}

// icRouterWithServer is icRouterFor that also hands back the Redis server, for a test that moves its clock.
func icRouterWithServer(t *testing.T, checker InstallChecker, org string, site *database.Site) (*gin.Engine, *redis.Client, *miniredis.Miniredis) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r := gin.New()
	g := r.Group("", func(c *gin.Context) { c.Set("organizationID", org); c.Set("userID", "user-1") })
	allow := func(permissions.Permission) gin.HandlerFunc { return func(c *gin.Context) { c.Next() } }
	if !MountInstallCheck(g, icSites{site}, rdb, checker, allow) {
		t.Fatal("routes not mounted")
	}
	return r, rdb, mr
}

func icDo(r *gin.Engine, method string) (int, InstallCheckState) {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, icPath, nil))
	var st InstallCheckState
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	return w.Code, st
}

func icWaitFor(t *testing.T, r *gin.Engine, status string) InstallCheckState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, st := icDo(r, http.MethodGet); st.Status == status {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("check never reached %q", status)
	return InstallCheckState{}
}

func TestInstallCheckRunsAndStoresTheSteps(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	checker := &icChecker{raw: raw, release: make(chan struct{})}
	r, _ := icRouter(t, checker, "org-1")

	if code, st := icDo(r, http.MethodGet); code != http.StatusOK || st.Status != "none" {
		t.Fatalf("before any check: %d %+v", code, st)
	}
	code, st := icDo(r, http.MethodPost)
	if code != http.StatusAccepted || st.Status != "running" || st.StartedAt == nil {
		t.Fatalf("start: %d %+v", code, st)
	}
	// A second start while one runs shows that check, never a second one.
	if code, st := icDo(r, http.MethodPost); code != http.StatusConflict || st.Status != "running" {
		t.Fatalf("second start: %d %+v", code, st)
	}
	close(checker.release)
	done := icWaitFor(t, r, "done")
	if done.Passed == nil || !*done.Passed || len(done.Steps) != 4 || done.FinishedAt == nil {
		t.Fatalf("done: %+v", done)
	}
	if len(checker.urls) != 1 || checker.urls[0] != "https://ciphera.net" {
		t.Fatalf("checked %v, want the homepage once", checker.urls)
	}
	// The lock is gone, so the next click starts a new check.
	if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted {
		t.Fatalf("restart after done: %d", code)
	}
}

func TestInstallCheckStatesARunnerFailure(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{{performance.ErrRunnerBusy, "busy"}, {errors.New("boom"), "failed"}} {
		r, _ := icRouter(t, &icChecker{err: c.err}, "org-1")
		if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted {
			t.Fatalf("start: %d", code)
		}
		if st := icWaitFor(t, r, "error"); st.Error != c.want || st.Passed != nil {
			t.Errorf("%v: got %+v, want error %q", c.err, st, c.want)
		}
	}
}

func TestInstallCheckRefusesAnotherTeamsSite(t *testing.T) {
	checker := &icChecker{}
	r, _ := icRouter(t, checker, "org-2")
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		if code, _ := icDo(r, m); code != http.StatusForbidden {
			t.Errorf("%s on another team's site: %d, want 403", m, code)
		}
	}
	if len(checker.urls) != 0 {
		t.Errorf("another team's start ran a check: %v", checker.urls)
	}
}

func TestInstallCheckMountsNothingWithoutARunner(t *testing.T) {
	g := gin.New().Group("")
	if MountInstallCheck(g, icSites{}, redis.NewClient(&redis.Options{}), nil, nil) {
		t.Error("mounted without a runner")
	}
}

// * A site's address can be changed until its first visit, and a check is kept under the site's id. A check that was
// * made for another address than the site has now is never shown, and neither is one that names no address at all
// * (kept before the address was recorded, or by a server of the older build): nothing says which address it was
// * made for.
// *
// * MUTATION CHECK: answer the kept state as it is (drop installCheckFor from the GET) and the changed site shows
// * the old address's result; show a state without a host as it is and the last case goes red.
func TestInstallCheckOfAnotherAddressIsNeverShown(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org-1"
	site := &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID}
	r, rdb := icRouterFor(t, &icChecker{raw: raw}, "org-1", site)

	if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted {
		t.Fatalf("start: %d", code)
	}
	if done := icWaitFor(t, r, "done"); done.Host != "ciphera.net" {
		t.Fatalf("the finished check names the address %q, want ciphera.net: %+v", done.Host, done)
	}

	// The address is changed. The kept result is still in Redis (the change's own delete is not what this proves).
	site.Domain = "example.org"
	if rdb.Exists(context.Background(), installCheckKeyPrefix+icSiteID).Val() != 1 {
		t.Fatal("the kept result is gone: the check below proves nothing")
	}
	if code, st := icDo(r, http.MethodGet); code != http.StatusOK || st.Status != "none" || st.Passed != nil || len(st.Steps) != 0 {
		t.Errorf("after the change the site shows %d %+v; want none, with nothing of the old address in it", code, st)
	}

	// A check of the new address is shown again.
	if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Host != "example.org" {
		t.Fatalf("a start for the new address: %d %+v", code, st)
	}
	if done := icWaitFor(t, r, "done"); done.Host != "example.org" {
		t.Errorf("the new check names %q, want example.org", done.Host)
	}

	// A state that names no address is not shown: it could be of an address the site left.
	if err := rdb.Set(context.Background(), installCheckKeyPrefix+icSiteID, `{"status":"done","passed":true}`, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if code, st := icDo(r, http.MethodGet); code != http.StatusOK || st.Status != "none" || st.Passed != nil {
		t.Errorf("a state without a host reads %d %+v; want none", code, st)
	}
	// And a start is not held up by it.
	if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Host != "example.org" {
		t.Errorf("a start over a state without a host: %d %+v; want 202 for example.org", code, st)
	}
}

// icAfterScript runs on() right after every run of a check's final step (installCheckFinish) that Redis ran without an
// error, before the caller of that script is given its answer: what a test reads in on() is what holds at the very
// moment the script has ended. Other scripts (a start's installCheckStart) do not call it.
type icAfterScript struct{ on func() }

func (icAfterScript) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h icAfterScript) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && icIsScript(cmd, installCheckFinish) {
			h.on()
		}
		return err
	}
}

// icIsScript reports whether cmd runs script: an EVALSHA of its hash, or an EVAL of its source.
func icIsScript(cmd redis.Cmder, script *redis.Script) bool {
	args := cmd.Args()
	if len(args) < 2 {
		return false
	}
	body, _ := args[1].(string)
	switch strings.ToLower(cmd.Name()) {
	case "evalsha":
		return body == script.Hash()
	case "eval":
		return fmt.Sprintf("%x", sha1.Sum([]byte(body))) == script.Hash()
	}
	return false
}

func (icAfterScript) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// * A check's result and the release of its claim are ONE step (installCheckFinish). As two steps there is a moment
// * in which a reader is shown "done" while a start is still answered "a check runs already": the last start of
// * TestInstallCheckOfAnotherAddressIsNeverShown met that moment in CI once in a while (04-12-2026).
// *
// * Held without any timing: the claim and the kept state are read at the very moment the final step has ended,
// * inside the Redis client, before the check's goroutine can do anything else.
// *
// * MUTATION CHECK: take the release out of the script (the claim then goes a step later, with the goroutine's own
// * delete) and the claim is still held at that moment.
func TestInstallCheckResultAndClaimReleaseAreOneStep(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org-1"
	site := &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID}
	r, rdb := icRouterFor(t, &icChecker{raw: raw}, "org-1", site)
	ctx := context.Background()
	// A client of its own for the reading: a command sent through rdb would run the hook again.
	side := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
	t.Cleanup(func() { _ = side.Close() })
	// What held at the end of each script, handed over on a channel: the test takes each reading when it has been
	// made, and never has to guess whether it has.
	atTheEnd := make(chan string, 8)
	rdb.AddHook(icAfterScript{on: func() {
		held := side.Exists(ctx, installCheckLockKey(icSiteID, "ciphera.net")).Val()
		var st InstallCheckState
		if kept, err := side.Get(ctx, installCheckKeyPrefix+icSiteID).Bytes(); err == nil {
			_ = json.Unmarshal(kept, &st)
		}
		atTheEnd <- fmt.Sprintf("the kept state is %q and the claim is held by %d", st.Status, held)
	}})
	const want = `the kept state is "done" and the claim is held by 0`

	for round := 1; round <= 2; round++ {
		// The second start comes right after the first check's final step: a new check, never "runs already".
		if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Status != "running" {
			t.Fatalf("start %d: %d %+v; want 202 with the running check", round, code, st)
		}
		select {
		case got := <-atTheEnd:
			if got != want {
				t.Fatalf("at the end of check %d's final step, %s; want: %s", round, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("check %d never came to its final step", round)
		}
	}
	// A member's own check runs its final step once: nothing else was read.
	select {
	case got := <-atTheEnd:
		t.Fatalf("a script nobody expected ended: %s", got)
	default:
	}
}

// * A check of the address a site left may still be running when the address changes. It must not hold up a check
// * of the address the site has now, and must not write over that check's state when it ends: not over its result,
// * and not over its "running" either (the second test below).
// *
// * MUTATION CHECK: lock by the site alone (drop the address from installCheckLockKey) and the second start answers
// * 409; write the old check's result whatever is kept (SET in place of installCheckFinish) and the page ends on
// * "none" in both tests (the new address's state was replaced by one that is not shown).
func TestACheckOfTheOldAddressNeitherBlocksNorReplacesTheNewOne(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org-1"
	site := &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID}
	oldDone, newDone := make(chan struct{}), make(chan struct{})
	checker := &icChecker{raw: raw, releaseFor: map[string]chan struct{}{"https://ciphera.net": oldDone, "https://example.org": newDone}}
	r, rdb := icRouterFor(t, checker, "org-1", site)
	ctx := context.Background()
	lockGone := func(host string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for rdb.Exists(ctx, installCheckLockKey(icSiteID, host)).Val() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if rdb.Exists(ctx, installCheckLockKey(icSiteID, host)).Val() != 0 {
			t.Fatalf("the check of %s never ended: its lock is still held", host)
		}
	}

	if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Host != "ciphera.net" {
		t.Fatalf("the first start: %d %+v", code, st)
	}
	site.Domain = "example.org"
	code, st := icDo(r, http.MethodPost)
	if code != http.StatusAccepted || st.Status != "running" || st.Host != "example.org" {
		t.Fatalf("a start for the new address while the old one's check runs: %d %+v; want 202 running for example.org", code, st)
	}
	// The new address's check ends first, and the old address's after it: the worst order, because the last write
	// is the old one's.
	close(newDone)
	lockGone("example.org")
	if _, st := icDo(r, http.MethodGet); st.Status != "done" || st.Host != "example.org" {
		t.Fatalf("the new address's check ended and the site shows %+v; want it done", st)
	}
	close(oldDone)
	lockGone("ciphera.net")
	if _, st := icDo(r, http.MethodGet); st.Status != "done" || st.Host != "example.org" {
		t.Errorf("after the old address's check ended too, the site shows %+v; want the new address's finished check still", st)
	}
	checker.mu.Lock()
	urls := append([]string(nil), checker.urls...)
	checker.mu.Unlock()
	if len(urls) != 2 || urls[0] != "https://ciphera.net" || urls[1] != "https://example.org" {
		t.Errorf("checked %v, want each address once", urls)
	}
}

// * The other order: the old address's check ends WHILE the new address's is still running. Its result must not
// * take the place of the running state, or the page would show no check at all until the new one ended. And when
// * the address was changed and nothing was started since, the old check's result goes nowhere: the change deleted
// * its running state (ChangeSiteAddressHandler), and a finished check replaces only its own.
func TestACheckThatEndsLateReplacesOnlyItsOwnRunningState(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org-1"
	ctx := context.Background()
	lockGone := func(rdb *redis.Client, host string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for rdb.Exists(ctx, installCheckLockKey(icSiteID, host)).Val() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if rdb.Exists(ctx, installCheckLockKey(icSiteID, host)).Val() != 0 {
			t.Fatalf("the check of %s never ended: its lock is still held", host)
		}
	}

	// 1. A newer check is running when the old one ends.
	site := &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID}
	oldDone, newDone := make(chan struct{}), make(chan struct{})
	checker := &icChecker{raw: raw, releaseFor: map[string]chan struct{}{"https://ciphera.net": oldDone, "https://example.org": newDone}}
	r, rdb := icRouterFor(t, checker, "org-1", site)
	if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted {
		t.Fatalf("the first start: %d", code)
	}
	site.Domain = "example.org"
	if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Host != "example.org" {
		t.Fatalf("a start for the new address: %d %+v", code, st)
	}
	close(oldDone)
	lockGone(rdb, "ciphera.net")
	if _, st := icDo(r, http.MethodGet); st.Status != "running" || st.Host != "example.org" {
		t.Errorf("after the old address's check ended, the site shows %+v; want the new address's check still running", st)
	}
	close(newDone)
	if done := icWaitFor(t, r, "done"); done.Host != "example.org" {
		t.Errorf("the new address's check ended as %+v; want it done for example.org", done)
	}

	// 2. The address was changed, the kept state deleted with it, and nothing started since.
	site = &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID}
	release := make(chan struct{})
	r, rdb = icRouterFor(t, &icChecker{raw: raw, release: release}, "org-1", site)
	if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted {
		t.Fatalf("the start: %d", code)
	}
	site.Domain = "example.org"
	if err := rdb.Del(ctx, installCheckKeyPrefix+icSiteID).Err(); err != nil {
		t.Fatal(err)
	}
	close(release)
	lockGone(rdb, "ciphera.net")
	if n := rdb.Exists(ctx, installCheckKeyPrefix+icSiteID).Val(); n != 0 {
		t.Errorf("a check that ended after the change of address kept a state (%d key); want none", n)
	}
}

// The install check's log lines name the site by its id, never by its address, and a failure by its cause's class:
// the runner's error text names the address it was asked to open (R90, 10-12-2026).
//
// MUTATION CHECK: log the domain, or the runner's error, on any of the three lines and the address goes red; log the
// failure without its class and the cause goes red.
func TestInstallCheckLogsTheSiteNotItsAddress(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	const domain = "shop.secret-site.example"
	pass, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		checker *icChecker
		want    []string
	}{
		{"the runner could not open the page", &icChecker{err: fmt.Errorf("verify: runner returned 400: dns lookup failed for %s: ENOTFOUND", domain)},
			[]string{`"msg":"install check did not run"`, `"outcome":"failed"`, `"cause":"dns"`}},
		{"the runner was busy", &icChecker{err: performance.ErrRunnerBusy}, []string{`"outcome":"busy"`, `"cause":"other"`}},
		{"the evidence is unreadable", &icChecker{raw: json.RawMessage(`not json ` + domain)}, []string{`"msg":"install check evidence unreadable"`}},
		{"the check ran", &icChecker{raw: pass}, []string{`"msg":"install check finished"`}},
	} {
		logs.Reset()
		runInstallCheck(context.Background(), tc.checker, icSiteID, domain, "", time.Now().UTC())
		line := logs.String()
		for _, want := range append(tc.want, `"siteID":"`+icSiteID+`"`) {
			if !strings.Contains(line, want) {
				t.Errorf("%s: the log lacks %s: %s", tc.name, want, line)
			}
		}
		if strings.Contains(line, "secret-site") || strings.Contains(line, `"domain"`) {
			t.Errorf("%s: the log names the site's address: %s", tc.name, line)
		}
	}
}
