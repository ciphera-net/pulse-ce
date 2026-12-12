//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/installcheck"
	"github.com/ciphera/pulse-backend/internal/installlook"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/sitescan"
)

// ─── The look before an install reminder (08-12-2026) ─────────────────────────────────────────────────────────────────
//
// Before each install reminder of day 1, 14, 30 and 60, Pulse looks at the site and the reminder says what it saw
// (design an internal note). Dittofeed's call into the send has no timeout
// and is never retried, so the send fetches nothing: this job looks AHEAD of it and keeps what it found in
// site_install_looks, and the send reads that row (installReminderAdditionsFor, install_reminder_look.go).
//
// Every 15 minutes, one pass across the replicas (a lease). Candidates: per team, the site the install journeys ask
// about, from which nothing has reached ingest (database.ListInstallLookCandidates), of a team with the setup-flow beta.
// A site is due inside the window [T - installLookLead, T + installLookGrace] of its next reminder T when its last read
// is installLookRefresh old, is about another address, or is missing; or when its page opened and its browser check is
// missing or as old. So a site near a reminder is looked at about every three hours, and a send reads a look a little
// over three hours old at most. The day-4 note is not looked for: it stays a person's note.
//
// One look: the homepage read as the sign-up look-up reads it (sitescan.CheckPublic, then detect.LookupSite: the
// address, then its www. twin), the Pulse tag in the HTML it got, and, when the page opened on the site's own tree,
// the install check's test browser (performance.Runner.VerifyInBackground: one attempt, marked background).
//
// 🔴 PRIVACY. Only https://<address>/ and its twin are requested. No log line and no metric carries a host or anything
// a page said; the runner's error text is never logged (it can name the host), and the runner leaves the address out
// of its own log lines for a background check.
//
// 🔑 THE RUNNER IS SHARED. A busy runner is never waited out: that site's browser check waits for the next pass and no
// other site's is asked this pass. A runner error backs that site's check off for an hour. At most
// installLookBrowserPerPass checks a pass, one at a time.
//
// Paused while its kill switch install-reminder-looks-disabled is engaged, and while install email cannot go
// (customer-email-disabled, lifecycle-install-stalled-disabled): a look nobody will read is not made.

const (
	installLookInterval = 15 * time.Minute
	installLookLockName = "install-looks"
	// installLookLease is a little shorter than the interval, so the replica that took a pass finds the lease expired at
	// its own next tick (distributed.RunLeased).
	installLookLease = installLookInterval - 30*time.Second
	// installLookLead and installLookGrace are a reminder's window: looks start this long before it is due, and go on
	// this long after it (the day-14, 30 and 60 journeys ask when the lifecycle feed's 15-minute pass moves a day; day
	// 1 asks ten minutes late). A reminder asked later than the grace reads an old look and says today's words.
	installLookLead  = 9 * time.Hour
	installLookGrace = 6 * time.Hour
	// installLookRefresh is how often a site in its window is looked at again; installlook.AgreeAfter is what two
	// failed reads must span, and installlook.FreshFor how old a fact a send may use.
	installLookRefresh = 3 * time.Hour
	// installLookKeepFor: a row older than this is deleted; no send can use it (FreshFor is hours).
	installLookKeepFor = 14 * 24 * time.Hour
	// The bounds of one pass: at most this many sites (the soonest reminder first) and test-browser checks, inside
	// installLookPassBudget, well inside the lease.
	installLookSitesPerPass   = 12
	installLookBrowserPerPass = 4
	installLookPassBudget     = 12 * time.Minute
	// One name's read: its look-up within installLookDNSBudget, its homepage within installLookHostBudget (the sign-up
	// look-up's 8 seconds for both names; here each name gets its own).
	installLookDNSBudget  = 3 * time.Second
	installLookHostBudget = 8 * time.Second
	// installLookBrowserBudget bounds one test-browser check: the runner's own 45 seconds plus its launch and answer.
	installLookBrowserBudget = 75 * time.Second
	// installLookBrowserBackoff: a site whose check the runner failed is not asked again for this long.
	installLookBrowserBackoff = time.Hour
)

// InstallVerifier runs one install check for a job nobody waits on (*performance.Runner).
type InstallVerifier interface {
	VerifyInBackground(ctx context.Context, targetURL string) (json.RawMessage, error)
}

// InstallPageReader reads a homepage the way the sign-up look-up does: the name's addresses first, then the page.
type InstallPageReader interface {
	CheckPublic(ctx context.Context, host string) error
	Lookup(ctx context.Context, host string) (*detect.Site, error)
}

// DefaultInstallPageReader is the production reader: the system resolver and the SSRF-guarded client of internal/detect.
var DefaultInstallPageReader InstallPageReader = pageReader{}

type pageReader struct{}

func (pageReader) CheckPublic(ctx context.Context, host string) error {
	return sitescan.CheckPublic(ctx, net.DefaultResolver, host)
}

func (pageReader) Lookup(ctx context.Context, host string) (*detect.Site, error) {
	return detect.LookupSite(ctx, host)
}

// installLookStore is the database the job reads and writes.
type installLookStore interface {
	ListInstallLookCandidates(ctx context.Context, createdFrom time.Time) ([]database.InstallLookCandidate, error)
	StoreInstallLook(ctx context.Context, l installlook.Look) error
	PurgeInstallLooks(ctx context.Context, olderThan time.Time) (int64, error)
}

// InstallLookJob looks at sites before their install reminders.
type InstallLookJob struct {
	db      installLookStore
	pages   InstallPageReader
	browser InstallVerifier // nil: no runner, so no browser check
	lock    *distributed.Lock
	flags   features.Flags
	cfg     LifecycleInstallStalledConfig
	now     func() time.Time

	mu      sync.Mutex
	backoff map[string]time.Time // site id → no browser check before
}

// NewInstallLookJob builds the job without starting it. Its flags are Off's until StartInstallLooks (or SetFlags) sets
// them: no team has the beta, so a pass of a job built here looks at nothing. browser may be nil (no runner).
func NewInstallLookJob(db installLookStore, pages InstallPageReader, browser InstallVerifier, lock *distributed.Lock,
	cfg LifecycleInstallStalledConfig, now func() time.Time) *InstallLookJob {
	return &InstallLookJob{db: db, pages: pages, browser: browser, lock: lock, flags: features.Off(), cfg: cfg, now: now,
		backoff: map[string]time.Time{}}
}

// StartInstallLooks starts the job's loop and returns.
func StartInstallLooks(ctx context.Context, j *InstallLookJob, flags features.Flags) {
	if flags == nil {
		// * The beta is what keeps the looks to the teams that will read them.
		panic("jobs: StartInstallLooks needs the feature flags that carry " + features.SetupFlow)
	}
	j.flags = flags
	slog.Info("install looks started", "beta", features.SetupFlow, "interval", installLookInterval.String(),
		"browser", j.browser != nil, "sites_per_pass", installLookSitesPerPass)
	go j.run(ctx)
}

// SetFlags gives a job built with NewInstallLookJob its flags without starting the loop (a test drives RunOnce).
func (j *InstallLookJob) SetFlags(flags features.Flags) { j.flags = flags }

// RunOnce runs one pass now, without the lease and the switches.
func (j *InstallLookJob) RunOnce(ctx context.Context) error { return j.runOnce(ctx) }

func (j *InstallLookJob) run(ctx context.Context) {
	if !j.flags.WaitReady(ctx) {
		return
	}
	j.tick(ctx)
	ticker := time.NewTicker(installLookInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			j.tick(ctx)
		}
	}
}

// paused reports whether a pass must not run: the job's own switch, or install email that cannot go.
func (j *InstallLookJob) paused() bool {
	if j.flags.Disabled(features.InstallReminderLooksDisabled, features.FailClosed) {
		return true
	}
	ok, _ := features.MaySend(j.flags, features.LifecycleInstallStalledDisabled)
	return !ok
}

func (j *InstallLookJob) tick(ctx context.Context) {
	// * Stamped at the end of every tick, a paused one and one another replica took included: the job is alive.
	defer metrics.InstallLooksLastRun.SetToCurrentTime()
	if j.paused() {
		metrics.InstallLooksTicks.WithLabelValues("paused").Inc()
		return
	}
	failed := false
	ran, err := j.lock.RunLeased(ctx, installLookLockName, installLookLease, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			failed = true
			slog.Error("install looks: pass finished with errors", "error", err)
		}
	})
	switch {
	case err != nil:
		slog.Warn("install looks: lease error", "error", err)
		metrics.InstallLooksTicks.WithLabelValues("error").Inc()
	case failed:
		metrics.InstallLooksTicks.WithLabelValues("error").Inc()
	case !ran:
		metrics.InstallLooksTicks.WithLabelValues("lock_held").Inc()
	default:
		metrics.InstallLooksTicks.WithLabelValues("ran").Inc()
	}
}

// installReminderOffsets are how long after a site is added each install reminder that is looked for becomes due: the
// 24-hour email, day 14, day 30 and day 60, as configured (a zero is a reminder that is not configured). Sorted.
func installReminderOffsets(cfg LifecycleInstallStalledConfig) []time.Duration {
	var out []time.Duration
	if cfg.AfterHours > 0 {
		out = append(out, time.Duration(cfg.AfterHours)*time.Hour)
	}
	for _, days := range []int{cfg.FinalAfterDays, cfg.LiveAfterDays, cfg.LastAfterDays} {
		if days > 0 {
			out = append(out, time.Duration(days)*24*time.Hour)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}

// nextInstallReminder is the instant of the reminder whose window holds now, for a site added at created; false when
// now is in no window.
func nextInstallReminder(cfg LifecycleInstallStalledConfig, created, now time.Time) (time.Time, bool) {
	for _, off := range installReminderOffsets(cfg) {
		t := created.Add(off)
		if !now.Before(t.Add(-installLookLead)) && !now.After(t.Add(installLookGrace)) {
			return t, true
		}
	}
	return time.Time{}, false
}

// installLookCreatedFrom is the earliest a site can have been added and still have a reminder whose window is open now,
// and never before the reminders' floor: the bound of the candidates' read.
func installLookCreatedFrom(cfg LifecycleInstallStalledConfig, now time.Time) time.Time {
	offs := installReminderOffsets(cfg)
	from := now
	if len(offs) > 0 {
		from = now.Add(-offs[len(offs)-1] - installLookGrace)
	}
	if from.Before(cfg.NotBefore) {
		from = cfg.NotBefore
	}
	return from
}

// endsElsewhere reports whether the look's read ended on a host outside the site's tree (a redirect to another site):
// then no browser check is made, because the reminder says where visitors end up.
func endsElsewhere(l *installlook.Look, domain string) bool {
	return l.FinalHost != "" && !installlook.InAddressTree(l.FinalHost, domain)
}

// installLookDue reports whether a candidate is due for a look at now, and the instant of the reminder it is for.
// browserWanted is whether a browser check could be made for it now (a runner, and the site not backed off).
func installLookDue(cfg LifecycleInstallStalledConfig, c database.InstallLookCandidate, browserWanted bool, now time.Time) (time.Time, bool) {
	if c.CreatedAt.Before(cfg.NotBefore) {
		return time.Time{}, false
	}
	t, ok := nextInstallReminder(cfg, c.CreatedAt, now)
	if !ok {
		return time.Time{}, false
	}
	l := c.Look
	switch {
	case l == nil || l.Host != c.Domain:
		return t, true
	case now.Sub(l.PageAt) >= installLookRefresh:
		return t, true
	case browserWanted && l.Page == installlook.PageOpened && !endsElsewhere(l, c.Domain) &&
		(l.BrowserAt == nil || now.Sub(*l.BrowserAt) >= installLookRefresh):
		return t, true
	}
	return t, false
}

func (j *InstallLookJob) backedOff(siteID string, now time.Time) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	until, ok := j.backoff[siteID]
	if ok && !now.Before(until) {
		delete(j.backoff, siteID)
		return false
	}
	return ok
}

func (j *InstallLookJob) backOff(siteID string, until time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.backoff[siteID] = until
}

func (j *InstallLookJob) runOnce(ctx context.Context) error {
	now := j.now().UTC()
	var errs []error
	if _, err := j.db.PurgeInstallLooks(ctx, now.Add(-installLookKeepFor)); err != nil {
		errs = append(errs, fmt.Errorf("purge: %w", err))
	}
	candidates, err := j.db.ListInstallLookCandidates(ctx, installLookCreatedFrom(j.cfg, now))
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list candidates: %w", err))...)
	}
	type dueSite struct {
		c  database.InstallLookCandidate
		at time.Time
	}
	var due []dueSite
	for _, c := range candidates {
		if !j.flags.Enabled(features.SetupFlow, features.Subject{OrganizationID: c.OrganizationID}) {
			continue // * outside the beta: its page is not even read
		}
		browserWanted := j.browser != nil && !j.backedOff(c.SiteID, now)
		if at, ok := installLookDue(j.cfg, c, browserWanted, now); ok {
			due = append(due, dueSite{c: c, at: at})
		}
	}
	sort.SliceStable(due, func(a, b int) bool { return due[a].at.Before(due[b].at) })
	if len(due) > installLookSitesPerPass {
		due = due[:installLookSitesPerPass]
	}

	deadline := now.Add(installLookPassBudget)
	asked, busy := 0, false
	for _, d := range due {
		if ctx.Err() != nil || j.now().After(deadline) {
			break
		}
		allowBrowser := j.browser != nil && !busy && asked < installLookBrowserPerPass && !j.backedOff(d.c.SiteID, j.now())
		r := j.look(ctx, d.c, allowBrowser)
		if r.asked {
			asked++
		}
		busy = busy || r.busy
		if r.look == nil {
			continue
		}
		switch err := j.db.StoreInstallLook(ctx, *r.look); {
		case err == nil:
			metrics.InstallLookStores.WithLabelValues("stored").Inc()
		case errors.Is(err, database.ErrSiteAddressChanged):
			// * The address was changed while the site was looked at: the next pass looks at the new one.
			metrics.InstallLookStores.WithLabelValues("moved").Inc()
		default:
			metrics.InstallLookStores.WithLabelValues("error").Inc()
			errs = append(errs, fmt.Errorf("store a look (site %s): %w", d.c.SiteID, err))
		}
	}
	return errors.Join(errs...)
}

// lookResult is one look: the row to write (nil when the pass is stopping), whether the runner was asked, and whether
// it answered busy.
type lookResult struct {
	look  *installlook.Look
	asked bool
	busy  bool
}

// look reads one site's homepage (the address, then its twin), the Pulse tag in its HTML, and, when allowed and the page
// opened on the site's own tree, makes the test browser's check.
func (j *InstallLookJob) look(ctx context.Context, c database.InstallLookCandidate, allowBrowser bool) lookResult {
	hosts := []string{c.Domain, installlook.Twin(c.Domain)}
	reads := make([]installlook.HostRead, 0, len(hosts))
	for _, h := range hosts {
		r := j.readHost(ctx, h)
		reads = append(reads, r)
		if r.Site != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return lookResult{} // * our own stop is no statement about the site
	}
	page, answered := installlook.PageOutcome(reads)
	metrics.InstallLookPages.WithLabelValues(page).Inc()
	at := j.now().UTC()
	l := &installlook.Look{SiteID: c.SiteID, Host: c.Domain, PageAt: at, Page: page, PageTag: installlook.TagNone,
		FailingSince: installlook.NextFailingSince(c.Look, c.Domain, page, 0, at)}
	// * The last browser result for this address stays until a new one replaces it: a busy runner must not erase it.
	if p := c.Look; p != nil && p.Host == c.Domain && p.BrowserAt != nil {
		l.BrowserAt, l.Browser, l.BrowserStatus, l.BrowserDomain = p.BrowserAt, p.Browser, p.BrowserStatus, p.BrowserDomain
	}
	if page != installlook.PageOpened {
		return lookResult{look: l}
	}
	s := reads[answered].Site
	l.PageStatus, l.PageChallenge = s.Status, s.Challenge
	l.FailingSince = installlook.NextFailingSince(c.Look, c.Domain, page, s.Status, at) // * an error answer is a failed read (R227)
	if final := installlook.CleanHost(s.FinalHost); final != "" && !installlook.SameSite(final, c.Domain) {
		l.FinalHost = final
	}
	if detect.FrameworkName(s.Framework) != "" {
		l.Platform = s.Framework
	}
	l.PageTag, l.PageTagDomain, l.PageTagKey = installlook.PageTag(s.PulseTags, c.Domain, c.SiteKey)
	if !allowBrowser || endsElsewhere(l, c.Domain) {
		return lookResult{look: l}
	}
	outcome, status, domain, busy, ok := j.browse(ctx, sitescan.TargetURL(hosts[answered]), c)
	if ok {
		bat := j.now().UTC()
		l.BrowserAt, l.Browser, l.BrowserStatus, l.BrowserDomain = &bat, outcome, status, domain
	}
	return lookResult{look: l, asked: true, busy: busy}
}

// readHost reads one name: its addresses, then its homepage.
func (j *InstallLookJob) readHost(ctx context.Context, host string) installlook.HostRead {
	dctx, cancel := context.WithTimeout(ctx, installLookDNSBudget)
	err := j.pages.CheckPublic(dctx, host)
	cancel()
	if err != nil {
		return installlook.HostRead{DNS: err}
	}
	lctx, cancel := context.WithTimeout(ctx, installLookHostBudget)
	defer cancel()
	site, err := j.pages.Lookup(lctx, host)
	if err != nil || site == nil {
		if err == nil {
			err = errors.New("no answer")
		}
		return installlook.HostRead{Fetch: err}
	}
	return installlook.HostRead{Site: site}
}

// browse makes one test-browser check of target for the candidate: its outcome, status and named address, whether the
// runner was busy, and whether there is a result to keep.
func (j *InstallLookJob) browse(ctx context.Context, target string, c database.InstallLookCandidate) (string, int, string, bool, bool) {
	bctx, cancel := context.WithTimeout(ctx, installLookBrowserBudget)
	defer cancel()
	raw, err := j.browser.VerifyInBackground(bctx, target)
	if err == nil {
		var ev installcheck.Evidence
		if ev, err = installcheck.Parse(raw); err == nil {
			outcome, status, domain := installlook.BrowserOutcome(installcheck.Evaluate(ev, c.Domain, c.SiteKey))
			metrics.InstallLookBrowser.WithLabelValues(outcome).Inc()
			return outcome, status, domain, false, true
		}
	}
	switch {
	case errors.Is(err, performance.ErrRunnerBusy):
		metrics.InstallLookBrowser.WithLabelValues("busy").Inc()
		return "", 0, "", true, false
	case ctx.Err() != nil:
		return "", 0, "", false, false // * our own stop
	}
	metrics.InstallLookBrowser.WithLabelValues("failed").Inc()
	j.backOff(c.SiteID, j.now().Add(installLookBrowserBackoff))
	// 🔴 Never the error itself: the runner's text names the host it was given.
	slog.Warn("install looks: the test browser did not check the site; it is asked again in an hour", "siteID", c.SiteID)
	return "", 0, "", false, false
}
