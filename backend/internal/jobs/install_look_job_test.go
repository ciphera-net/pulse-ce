//go:build !community

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/installlook"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/sitescan"
)

var (
	lookFloor = mustTime("2026-10-01T00:00:00Z")
	lookT0    = mustTime("2026-12-08T12:00:00Z")
)

// lookCfg is production's timing: the 24-hour email, the day-4 note (never looked for), days 14, 30 and 60.
func lookCfg() LifecycleInstallStalledConfig {
	return LifecycleInstallStalledConfig{AfterHours: 24, NotBefore: lookFloor, NoteAfterDays: 4, FinalAfterDays: 14,
		LiveAfterDays: 30, LastAfterDays: 60}
}

// ─── fakes ───────────────────────────────────────────────────────────────────────────────────────────────────────

type lookStoreFake struct {
	mu         sync.Mutex
	candidates []database.InstallLookCandidate
	stored     []installlook.Look
	storeErr   error
	purges     int
	from       time.Time
}

func (s *lookStoreFake) ListInstallLookCandidates(_ context.Context, from time.Time) ([]database.InstallLookCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.from = from
	return append([]database.InstallLookCandidate(nil), s.candidates...), nil
}

// StoreInstallLook keeps the row as the candidate's look, as the table would.
func (s *lookStoreFake) StoreInstallLook(_ context.Context, l installlook.Look) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storeErr != nil {
		return s.storeErr
	}
	s.stored = append(s.stored, l)
	for i := range s.candidates {
		if s.candidates[i].SiteID == l.SiteID {
			c := l
			s.candidates[i].Look = &c
		}
	}
	return nil
}

func (s *lookStoreFake) PurgeInstallLooks(context.Context, time.Time) (int64, error) {
	s.purges++
	return 0, nil
}

func (s *lookStoreFake) last(siteID string) *installlook.Look {
	for i := len(s.stored) - 1; i >= 0; i-- {
		if s.stored[i].SiteID == siteID {
			return &s.stored[i]
		}
	}
	return nil
}

// pagesFake answers a name's look-up and its homepage from tables; a name with neither answers "connection refused".
type pagesFake struct {
	dns   map[string]error
	sites map[string]*detect.Site
	asked []string
}

func (p *pagesFake) CheckPublic(_ context.Context, host string) error {
	p.asked = append(p.asked, "dns "+host)
	return p.dns[host]
}

func (p *pagesFake) Lookup(_ context.Context, host string) (*detect.Site, error) {
	p.asked = append(p.asked, "get "+host)
	if s, ok := p.sites[host]; ok {
		return s, nil
	}
	return nil, errors.New("dial tcp: connection refused")
}

func (p *pagesFake) read(host string) bool {
	for _, a := range p.asked {
		if strings.HasSuffix(a, " "+host) {
			return true
		}
	}
	return false
}

// verifierFake answers the runner's checks in order: evidence, or an error.
type verifierFake struct {
	answers []any // string (evidence JSON) or error
	targets []string
}

func (v *verifierFake) VerifyInBackground(_ context.Context, target string) (json.RawMessage, error) {
	v.targets = append(v.targets, target)
	if len(v.answers) == 0 {
		return nil, errors.New("verify: no answer scripted")
	}
	a := v.answers[0]
	v.answers = v.answers[1:]
	if err, ok := a.(error); ok {
		return nil, err
	}
	return json.RawMessage(a.(string)), nil
}

const (
	evidenceMissing = `{"page":{"status":200,"ms":120,"error":""},"scripts":[],"sends":[],"read":{"finalUrl":"https://example.com/","tags":[],"pulseConfig":false,"violations":[]}}`
	evidenceWorks   = `{"page":{"status":200,"ms":120,"error":""},"scripts":[{"url":"https://js.ciphera.net/script.js","status":200}],"sends":[{"kind":"event","method":"POST","domain":"example.com","pageview":true}],"read":{"finalUrl":"https://example.com/","tags":[{"src":"https://js.ciphera.net/script.js","domain":"example.com"}],"pulseConfig":false,"violations":[]}}`
)

// candidate is a site of org whose 24-hour email is due at lookT0 + in.
func candidate(id, org, domain string, in time.Duration) database.InstallLookCandidate {
	return database.InstallLookCandidate{SiteID: id, OrganizationID: org, Domain: domain, SiteKey: "0123456789abcdef",
		CreatedAt: lookT0.Add(in - 24*time.Hour)}
}

type lookRig struct {
	store *lookStoreFake
	pages *pagesFake
	ver   *verifierFake
	flags *featurestest.Fake
	clock time.Time
	job   *InstallLookJob
}

func newLookRig(t *testing.T, cands ...database.InstallLookCandidate) *lookRig {
	t.Helper()
	r := &lookRig{store: &lookStoreFake{candidates: cands}, pages: &pagesFake{dns: map[string]error{}, sites: map[string]*detect.Site{}},
		ver: &verifierFake{}, flags: featurestest.New(), clock: lookT0}
	r.job = NewInstallLookJob(r.store, r.pages, r.ver, nil, lookCfg(), func() time.Time { return r.clock })
	r.job.SetFlags(r.flags)
	return r
}

func (r *lookRig) pass(t *testing.T) {
	t.Helper()
	if err := r.job.RunOnce(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}
}

// ─── due-ness ────────────────────────────────────────────────────────────────────────────────────────────────────

// A site is looked at inside its next reminder's window, again when its look is three hours old or about another
// address, or when its browser check is missing; never outside a window, before the floor, or for the day-4 note.
//
// MUST FAIL ON: a window that starts later than nine hours before a reminder or ends later than six after it; a fresh
// look done again; a look at another address used; the note looked for; an unconfigured reminder looked for.
func TestInstallLookDue(t *testing.T) {
	cfg := lookCfg()
	now := lookT0
	opened := func(pageAge time.Duration, browserAge time.Duration, mod ...func(*installlook.Look)) *installlook.Look {
		l := &installlook.Look{Host: "example.com", PageAt: now.Add(-pageAge), Page: installlook.PageOpened, PageStatus: 200, PageTag: installlook.TagNone}
		if browserAge >= 0 {
			b := now.Add(-browserAge)
			l.BrowserAt, l.Browser = &b, installlook.BrowserMissing
		}
		for _, m := range mod {
			m(l)
		}
		return l
	}
	at := func(created time.Duration) database.InstallLookCandidate {
		return database.InstallLookCandidate{SiteID: "s", OrganizationID: "o", Domain: "example.com", CreatedAt: now.Add(-created)}
	}
	with := func(c database.InstallLookCandidate, l *installlook.Look) database.InstallLookCandidate {
		c.Look = l
		return c
	}
	unconfigured := cfg
	unconfigured.LiveAfterDays = 0
	for _, c := range []struct {
		name    string
		cfg     LifecycleInstallStalledConfig
		c       database.InstallLookCandidate
		browser bool
		due     bool
		for_    time.Duration // the reminder's offset from creation, when due
	}{
		{"day 1, nine hours ahead, no look", cfg, at(15 * time.Hour), true, true, 24 * time.Hour},
		{"day 1, ten hours ahead", cfg, at(14 * time.Hour), true, false, 0},
		{"day 1, six hours after", cfg, at(30 * time.Hour), true, true, 24 * time.Hour},
		{"day 1, six hours and a minute after", cfg, at(30*time.Hour + time.Minute), true, false, 0},
		{"the day-4 note is not looked for", cfg, at(4*24*time.Hour - 2*time.Hour), true, false, 0},
		{"day 14, five hours ahead", cfg, at(14*24*time.Hour - 5*time.Hour), true, true, 14 * 24 * time.Hour},
		{"day 30", cfg, at(30*24*time.Hour + time.Hour), true, true, 30 * 24 * time.Hour},
		{"day 30 not configured", unconfigured, at(30*24*time.Hour + time.Hour), true, false, 0},
		{"day 60", cfg, at(60*24*time.Hour - 8*time.Hour), true, true, 60 * 24 * time.Hour},
		{"a fresh look with a fresh browser check", cfg, with(at(20*time.Hour), opened(time.Hour, time.Hour)), true, false, 0},
		{"a look three hours old", cfg, with(at(20*time.Hour), opened(3*time.Hour, time.Hour)), true, true, 24 * time.Hour},
		{"a look at another address", cfg, with(at(20*time.Hour), opened(time.Hour, time.Hour, func(l *installlook.Look) { l.Host = "example.org" })), true, true, 24 * time.Hour},
		{"no browser check yet", cfg, with(at(20*time.Hour), opened(time.Hour, -1)), true, true, 24 * time.Hour},
		{"no browser check, and none can be made", cfg, with(at(20*time.Hour), opened(time.Hour, -1)), false, false, 0},
		{"no browser check for a redirect elsewhere", cfg, with(at(20*time.Hour), opened(time.Hour, -1, func(l *installlook.Look) { l.FinalHost = "example.org" })), true, false, 0},
		{"a failed read an hour old", cfg, with(at(20*time.Hour), &installlook.Look{Host: "example.com", PageAt: now.Add(-time.Hour), Page: installlook.PageNoAnswer}), true, false, 0},
		{"added before the floor", LifecycleInstallStalledConfig{AfterHours: 24, NotBefore: now}, at(15 * time.Hour), true, false, 0},
	} {
		got, due := installLookDue(c.cfg, c.c, c.browser, now)
		if due != c.due {
			t.Errorf("%s: due %v, want %v", c.name, due, c.due)
			continue
		}
		if due && !got.Equal(c.c.CreatedAt.Add(c.for_)) {
			t.Errorf("%s: for the reminder at %s, want %s", c.name, got, c.c.CreatedAt.Add(c.for_))
		}
	}
	if from := installLookCreatedFrom(cfg, now); !from.Equal(now.Add(-60*24*time.Hour - installLookGrace)) {
		t.Errorf("created from %s", from)
	}
	if from := installLookCreatedFrom(LifecycleInstallStalledConfig{AfterHours: 24, LastAfterDays: 60, NotBefore: now.Add(-time.Hour)}, now); !from.Equal(now.Add(-time.Hour)) {
		t.Errorf("created from %s, want the floor", from)
	}
}

// ─── passes ──────────────────────────────────────────────────────────────────────────────────────────────────────

// A pass looks at the sites of the teams with the beta, reads the homepage and the tag in it, asks the test browser
// once, and stores what it found; a send then reads the platform state from it.
//
// MUST FAIL ON: a site of a team without the beta read; the browser asked for another address than the one that
// answered; the look not stored, or stored without what the read and the browser found.
func TestInstallLookPassLooksAndStores(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour), candidate("b", "org-b", "example.net", 3*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 200, Framework: "wordpress"}
	r.ver.answers = []any{evidenceMissing}
	r.pass(t)

	if r.pages.read("example.net") {
		t.Error("a site of a team without the beta was read")
	}
	if len(r.ver.targets) != 1 || r.ver.targets[0] != "https://example.com/" {
		t.Errorf("runner asked %v, want https://example.com/ once", r.ver.targets)
	}
	l := r.store.last("a")
	if l == nil || l.Page != installlook.PageOpened || l.Platform != "wordpress" || l.PageTag != installlook.TagNone ||
		l.Browser != installlook.BrowserMissing || l.BrowserAt == nil || l.Host != "example.com" {
		t.Fatalf("stored %+v", l)
	}
	f := installlook.Decide(l, installlook.Site{Domain: "example.com"}, r.clock.Add(10*time.Minute))
	if f == nil || f.State != installlook.StatePlatform || f.PlatformName != "WordPress" {
		t.Errorf("finding %+v, want the platform", f)
	}
	if r.store.purges != 1 || !r.store.from.Equal(installLookCreatedFrom(lookCfg(), lookT0)) {
		t.Errorf("purges %d, candidates from %s", r.store.purges, r.store.from)
	}
}

// The twin answers when the address does not: the browser checks the host that answered.
func TestInstallLookReadsTheTwin(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.dns["example.com"] = sitescan.ErrNoSuchSite
	r.pages.sites["www.example.com"] = &detect.Site{FinalHost: "www.example.com", Status: 200}
	r.ver.answers = []any{evidenceWorks}
	r.pass(t)
	if len(r.ver.targets) != 1 || r.ver.targets[0] != "https://www.example.com/" {
		t.Errorf("runner asked %v", r.ver.targets)
	}
	if l := r.store.last("a"); l == nil || l.Page != installlook.PageOpened || l.Browser != installlook.BrowserWorks || l.FinalHost != "" {
		t.Errorf("stored %+v", l)
	}
}

// Two failed reads of the same kind three hours apart are what lets a reminder say the address does not exist; one is
// not enough.
func TestInstallLookTwoFailedReads(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 8*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.dns["example.com"] = sitescan.ErrNoSuchSite
	r.pages.dns["www.example.com"] = sitescan.ErrNoSuchSite
	r.pass(t)
	first := r.store.last("a")
	if first == nil || first.Page != installlook.PageNoSuchName || first.FailingSince == nil || !first.FailingSince.Equal(lookT0) {
		t.Fatalf("first read stored %+v", first)
	}
	if f := installlook.Decide(first, installlook.Site{Domain: "example.com"}, lookT0.Add(10*time.Minute)); f != nil {
		t.Errorf("after one failed read: %+v, want nothing said", f)
	}
	if len(r.ver.targets) != 0 {
		t.Errorf("the browser was asked about a name that does not exist: %v", r.ver.targets)
	}
	r.clock = lookT0.Add(3 * time.Hour)
	r.pass(t)
	second := r.store.last("a")
	if second == nil || second.FailingSince == nil || !second.FailingSince.Equal(lookT0) {
		t.Fatalf("second read stored %+v", second)
	}
	if f := installlook.Decide(second, installlook.Site{Domain: "example.com"}, r.clock.Add(10*time.Minute)); f == nil || f.State != installlook.StateNoSuchName {
		t.Errorf("after two failed reads three hours apart: %+v, want no_such_name", f)
	}
}

// An error answer is said only after a second one some hours later (R227): a restart or a deploy is a moment. Any
// error status carries the run, and an answer of 200 ends it.
func TestInstallLookTwoErrorAnswers(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 8*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 503}
	r.pass(t)
	first := r.store.last("a")
	if first == nil || first.Page != installlook.PageOpened || first.PageStatus != 503 || first.FailingSince == nil || !first.FailingSince.Equal(lookT0) {
		t.Fatalf("first read stored %+v", first)
	}
	if f := installlook.Decide(first, installlook.Site{Domain: "example.com"}, lookT0.Add(10*time.Minute)); f != nil {
		t.Errorf("after one error answer: %+v, want nothing said", f)
	}
	r.clock = lookT0.Add(3 * time.Hour)
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 500}
	r.pass(t)
	second := r.store.last("a")
	if second == nil || second.FailingSince == nil || !second.FailingSince.Equal(lookT0) {
		t.Fatalf("second read stored %+v", second)
	}
	if f := installlook.Decide(second, installlook.Site{Domain: "example.com"}, r.clock.Add(10*time.Minute)); f == nil ||
		f.State != installlook.StateErrorStatus || f.HTTPStatus != 500 {
		t.Errorf("after two error answers three hours apart: %+v, want error_status 500", f)
	}
	r.clock = lookT0.Add(6 * time.Hour)
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 200}
	r.pass(t)
	if third := r.store.last("a"); third == nil || third.FailingSince != nil {
		t.Errorf("an answer of 200 kept the run: %+v", third)
	}
}

// A redirect to another site is said as such, and the browser is not asked.
func TestInstallLookRedirectElsewhere(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "www.Example.org", Status: 200}
	r.pass(t)
	if len(r.ver.targets) != 0 {
		t.Errorf("runner asked %v for a site whose visitors end up elsewhere", r.ver.targets)
	}
	l := r.store.last("a")
	if l == nil || l.FinalHost != "www.example.org" {
		t.Fatalf("stored %+v", l)
	}
	if f := installlook.Decide(l, installlook.Site{Domain: "example.com"}, r.clock); f == nil || f.State != installlook.StateRedirectsElsewhere {
		t.Errorf("finding %+v", f)
	}
}

// A busy runner is never waited out: that site keeps its last browser result, no other site's check is asked in the
// same pass, and the next pass asks again.
func TestInstallLookRespectsABusyRunner(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour), candidate("b", "org-a2", "example.net", 4*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a", "org-a2")
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 200}
	r.pages.sites["example.net"] = &detect.Site{FinalHost: "example.net", Status: 200}
	r.ver.answers = []any{performance.ErrRunnerBusy}
	r.pass(t)
	if len(r.ver.targets) != 1 {
		t.Fatalf("runner asked %d times in a pass after it answered busy, want once", len(r.ver.targets))
	}
	for _, id := range []string{"a", "b"} {
		if l := r.store.last(id); l == nil || l.Page != installlook.PageOpened || l.BrowserAt != nil {
			t.Errorf("site %s stored %+v: the page, without a browser result", id, l)
		}
	}
	r.clock = r.clock.Add(installLookInterval)
	r.ver.answers = []any{evidenceMissing, evidenceMissing}
	r.pass(t)
	if len(r.ver.targets) != 3 {
		t.Errorf("runner asked %v: the next pass should ask for both", r.ver.targets)
	}
}

// A runner that fails a site's check backs that site off for an hour; another site is still checked.
func TestInstallLookBacksOffAFailedCheck(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 200}
	r.ver.answers = []any{errors.New("verify: runner returned 502: navigation to https://example.com/ failed")}
	r.pass(t)
	if l := r.store.last("a"); l == nil || l.BrowserAt != nil {
		t.Fatalf("stored %+v", l)
	}
	reads := len(r.pages.asked)
	r.clock = r.clock.Add(installLookInterval)
	r.pass(t)
	if len(r.ver.targets) != 1 || len(r.pages.asked) != reads {
		t.Errorf("within the hour: runner asked %d times, %d reads, want neither again", len(r.ver.targets), len(r.pages.asked)-reads)
	}
	r.clock = lookT0.Add(installLookBrowserBackoff)
	r.ver.answers = []any{evidenceMissing}
	r.pass(t)
	if len(r.ver.targets) != 2 {
		t.Errorf("after the hour: runner asked %d times, want again", len(r.ver.targets))
	}
}

// A pass is bounded: the soonest reminders first, twelve sites and four browser checks.
func TestInstallLookPassIsBounded(t *testing.T) {
	var cands []database.InstallLookCandidate
	for i := 0; i < 20; i++ {
		id := string(rune('a' + i))
		cands = append(cands, candidate(id, "org-"+id, id+".example.com", time.Duration(i)*10*time.Minute))
	}
	r := newLookRig(t, cands...)
	var orgs []string
	for _, c := range cands {
		orgs = append(orgs, c.OrganizationID)
		r.pages.sites[c.Domain] = &detect.Site{FinalHost: c.Domain, Status: 200}
	}
	r.flags.SetFor(features.SetupFlow, orgs...) // * SetFor names the whole set of teams
	for i := 0; i < 20; i++ {
		r.ver.answers = append(r.ver.answers, evidenceMissing)
	}
	r.pass(t)
	if len(r.store.stored) != installLookSitesPerPass || len(r.ver.targets) != installLookBrowserPerPass {
		t.Errorf("stored %d, runner asked %d; want %d and %d", len(r.store.stored), len(r.ver.targets), installLookSitesPerPass, installLookBrowserPerPass)
	}
	if r.store.stored[0].SiteID != "a" || r.store.stored[11].SiteID != "l" {
		t.Errorf("order %s..%s, want the soonest reminders first", r.store.stored[0].SiteID, r.store.stored[11].SiteID)
	}
}

// A look overtaken by a change of address is no error: nothing is written, and the next pass looks again.
func TestInstallLookAddressChangedMeanwhile(t *testing.T) {
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 200}
	r.ver.answers = []any{evidenceMissing}
	r.store.storeErr = database.ErrSiteAddressChanged
	r.pass(t)
	r.store.storeErr = errors.New("database down")
	r.ver.answers = []any{evidenceMissing}
	if err := r.job.RunOnce(context.Background()); err == nil {
		t.Error("a failed write is not reported")
	}
}

// Paused: the job's own switch, or install email that cannot go. A paused tick reads nothing.
func TestInstallLookPauses(t *testing.T) {
	for _, sw := range []string{features.InstallReminderLooksDisabled, features.LifecycleInstallStalledDisabled, features.CustomerEmailDisabled} {
		r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour))
		r.flags.SetFor(features.SetupFlow, "org-a")
		r.flags.Set(sw, true)
		r.job.tick(context.Background())
		if len(r.pages.asked) != 0 || len(r.store.stored) != 0 {
			t.Errorf("%s engaged: %d reads, %d stored", sw, len(r.pages.asked), len(r.store.stored))
		}
	}
	// * Until the rules load, the switch reads engaged (fails closed).
	r := newLookRig(t, candidate("a", "org-a", "example.com", 3*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a")
	r.flags.SetReady(false)
	r.job.tick(context.Background())
	if len(r.pages.asked) != 0 {
		t.Error("a tick before the rules loaded read a page")
	}
	// * The control: released, the same rig reads.
	r.flags.SetReady(true)
	r.pages.sites["example.com"] = &detect.Site{FinalHost: "example.com", Status: 200}
	r.ver.answers = []any{evidenceMissing}
	r.job.tick(context.Background())
	if len(r.pages.asked) == 0 {
		t.Error("the control read nothing: the pause test proves nothing")
	}
}

// No log line names a host: not the address, not its twin, not where a redirect ended, not the runner's error text.
func TestInstallLookLogsNoHost(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	r := newLookRig(t, candidate("a", "org-a", "secret-shop.example", 3*time.Hour), candidate("b", "org-b", "other-shop.example", 4*time.Hour))
	r.flags.SetFor(features.SetupFlow, "org-a", "org-b")
	r.pages.sites["secret-shop.example"] = &detect.Site{FinalHost: "secret-shop.example", Status: 200}
	r.pages.sites["other-shop.example"] = &detect.Site{FinalHost: "elsewhere-shop.example", Status: 200}
	r.ver.answers = []any{errors.New("verify: runner returned 400: dns lookup failed for secret-shop.example")}
	r.pass(t)
	r.store.storeErr = database.ErrSiteAddressChanged
	r.clock = r.clock.Add(4 * time.Hour)
	r.pass(t)
	if buf.Len() == 0 {
		t.Fatal("nothing was logged: the test proves nothing")
	}
	for _, host := range []string{"secret-shop", "other-shop", "elsewhere-shop"} {
		if strings.Contains(buf.String(), host) {
			t.Errorf("a log line names %s:\n%s", host, buf.String())
		}
	}
}
