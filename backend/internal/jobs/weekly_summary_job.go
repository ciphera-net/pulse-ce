package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ─── The weekly summary (05-11-2026; plan an internal note, Phase 4) ──
//
// On Mondays, every workspace with a site that had visits in the week before gets one email, to every member (Iris
// fans the event out; each person can turn the category off): per site, its visitors and pageviews with the week
// before's, its top three pages and its top three sources, and a link to its dashboard for that week. The person's
// own data, never promotion: no plan, no feature news, no comparison with anybody else.
//
// WHEN (ruling W6). A workspace's slot is Monday 08:00 in the timezone of its OLDEST site. The week summarised is
// the seven days before that Monday, each site Monday 00:00 to Monday 00:00 in its OWN timezone, so a site west of
// the oldest one finishes its week later: the email waits for every site's week to end, so no number is partial.
// A week is sent within weeklySummaryWindow of that moment, never later: no Thursday email about the week before. The week's identity is its Monday's date, the same for every timezone.
//
// 🔴 EXACTLY-ONCE IS IRIS'S DEDUP KEY, summary_weekly:<workspace>:<week>, which names nothing time-varying. The
// weekly_summaries row (migration 249) is claimed before the week is read and finished after, so a due workspace is
// read once, not every 15 minutes; a row left claimed by a pass that died is claimed again after
// weeklySummaryStaleClaim, and the dedup key drops the second produce if the first one landed.
//
// Gates: the kill switches weekly-summary-disabled and the umbrella customer-email-disabled (both fail closed,
// asked at the top of every tick); the NOT_BEFORE floor (no slot before it is ever sent); the demo fence
// (ListWeeklySummarySites). Every workspace gets it since 09-11-2026: the beta flag weekly-summary that held it to
// the Ciphera workspace and to workspaces with beta features on was released to everyone and removed.

const (
	weeklySummaryInterval = 15 * time.Minute
	weeklySummaryLockName = "weekly-summary"
	weeklySummaryLockTTL  = 10 * time.Minute
	// weeklySummarySendHour is the slot's local hour on Monday, in the oldest site's timezone (ruling W6).
	weeklySummarySendHour = 8
	// weeklySummaryWindow is how long after its moment a week may still be sent. Past it the week is recorded
	// missed: an email about "the week before" that arrives days late is worse than none.
	weeklySummaryWindow = 24 * time.Hour
	// weeklySummaryStaleClaim is when a claimed row whose pass never finished may be claimed again. Longer than a
	// pass (the lock's TTL) so the other replica never takes a week that is still being read.
	weeklySummaryStaleClaim = 30 * time.Minute
	// weeklySummaryBatch bounds the workspaces one pass produces; the rest wait for the next tick.
	weeklySummaryBatch = 25
	// WeeklySummaryMaxSites is how many sites one email lists (Iris's schema allows ten); more_sites counts the rest.
	WeeklySummaryMaxSites = 10
	weeklySummaryTopN     = 3
)

// WeeklySiteNumbers is one site's week as the dashboard's own reads measure it (api.SummaryReader).
type WeeklySiteNumbers struct {
	Visitors, VisitorsPrevious   int64
	Pageviews, PageviewsPrevious int64
	TopPages                     []string       // most viewed first
	TopSources                   []WeeklySource // most visitors first, as stored: up to the dashboard's ten, merged by name here
}

// WeeklySource is one referrer row as stored: a platform label, a host, Direct or Shared Link.
type WeeklySource struct {
	Referrer string
	Visitors int64
}

// WeeklySummaryReader reads a site's week and the week before (api.SummaryReader.WeeklySiteNumbers). week is the
// Monday, a civil date at UTC midnight; the reader turns it into the site's own instants.
type WeeklySummaryReader interface {
	WeeklySiteNumbers(ctx context.Context, site *database.Site, week time.Time) (WeeklySiteNumbers, error)
}

// weeklySummaryStore is the database the job reads and writes.
type weeklySummaryStore interface {
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	ListWeeklySummaries(ctx context.Context, from time.Time) ([]database.WeeklySummaryRow, error)
	ClaimWeeklySummary(ctx context.Context, orgID string, week, now, staleBefore time.Time) (bool, error)
	FinishWeeklySummary(ctx context.Context, orgID string, week time.Time, status string, sites int, now time.Time) error
	CurrentOrgMembers(ctx context.Context, orgID string, userIDs []string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// WeeklySummaryAnalyst is what the summary asks Analyst's weekly watcher (analystwatchjob.Job; design
// an internal note §6 and §11, B4): to run first for the workspace's week, so a
// change it notices exists when the summary is built, then the week's findings to state under the heading. Both say
// nothing before the watcher's floor, while its kill switches are engaged, or for a team without the beta. A failure of
// either is logged and counted and the summary goes out without the changes: the summary never waits on them.
type WeeklySummaryAnalyst interface {
	PrepareSummaryWeek(ctx context.Context, sites []*database.Site, week time.Time) error
	SummaryWeekFindings(ctx context.Context, sites []*database.Site, week time.Time) ([]database.AnalystWatchFinding, error)
}

// WeeklySummaryConfig is the job's configuration.
type WeeklySummaryConfig struct {
	// NotBefore is WEEKLY_SUMMARY_NOT_BEFORE: no slot before it is ever sent.
	NotBefore time.Time
	// FrontendURL is the dashboard's origin (FRONTEND_URL), for the links in the email.
	FrontendURL string
}

// WeeklySummaryJob produces the weekly summaries.
type WeeklySummaryJob struct {
	db      weeklySummaryStore
	reader  WeeklySummaryReader
	lock    *distributed.Lock
	flags   features.Flags
	cfg     WeeklySummaryConfig
	now     func() time.Time
	analyst WeeklySummaryAnalyst // nil: no Analyst watcher runs, and the summary carries no changes
	lines   SummaryLinesReader   // nil: the summary carries no lines (summary_lines.go)
}

// SetAnalyst gives the job the watcher to run first and read from (main.go, when the watcher is started).
func (j *WeeklySummaryJob) SetAnalyst(a WeeklySummaryAnalyst) { j.analyst = a }

// SetLines gives the job the reader of its sites' lines (main.go); they go in only for a workspace in the
// summary-lines beta (summary_lines.go).
func (j *WeeklySummaryJob) SetLines(r SummaryLinesReader) { j.lines = r }

// NewWeeklySummaryJob builds the job without starting it. Its flags are Off's until StartWeeklySummary sets them:
// a tick of a job built here runs nothing, and no workspace is in the beta.
func NewWeeklySummaryJob(db weeklySummaryStore, reader WeeklySummaryReader, lock *distributed.Lock, cfg WeeklySummaryConfig, now func() time.Time) *WeeklySummaryJob {
	cfg.FrontendURL = strings.TrimRight(cfg.FrontendURL, "/")
	return &WeeklySummaryJob{db: db, reader: reader, lock: lock, flags: features.Off(), cfg: cfg, now: now}
}

// StartWeeklySummary starts the job's loop, live, and returns (the package's spawn-and-return shape, as
// StartReportSchedules). It is stopped at runtime by the weekly-summary-disabled kill switch or the
// customer-email-disabled umbrella; while either is engaged, or before the rules have loaded, every tick is skipped
// whole.
func StartWeeklySummary(ctx context.Context, j *WeeklySummaryJob, flags features.Flags) {
	if flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("jobs: StartWeeklySummary needs the feature flags that carry " + features.WeeklySummaryDisabled)
	}
	j.flags = flags
	slog.Info("weekly summary started", "mode", "live", "kill_switch", features.WeeklySummaryDisabled,
		"not_before", j.cfg.NotBefore.Format(time.RFC3339),
		"interval", weeklySummaryInterval.String(), "slot", "Monday 08:00, oldest site's timezone")
	go j.run(ctx)
}

// run is the loop: the first tick once the kill switches' rules have loaded, then one every weeklySummaryInterval.
func (j *WeeklySummaryJob) run(ctx context.Context) {
	if !j.flags.WaitReady(ctx) {
		return
	}
	j.tick(ctx)
	ticker := time.NewTicker(weeklySummaryInterval)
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

// SetFlags gives a job built with NewWeeklySummaryJob its flags without starting the loop (the internal preview and
// test-send routes ask the beta flag nothing, but a test drives RunOnce with its own).
func (j *WeeklySummaryJob) SetFlags(flags features.Flags) { j.flags = flags }

// RunOnce runs one pass now, without the lock.
func (j *WeeklySummaryJob) RunOnce(ctx context.Context) error { return j.runOnce(ctx) }

func (j *WeeklySummaryJob) tick(ctx context.Context) {
	// * Stamped at the end of every tick, a skipped one included: the job is alive.
	defer metrics.WeeklySummaryLastRun.SetToCurrentTime()
	if ok, engaged := features.MaySend(j.flags, features.WeeklySummaryDisabled); !ok {
		slog.Info("weekly summary: tick skipped, a kill switch is engaged or not yet known", "switch", engaged)
		metrics.WeeklySummaryTicks.WithLabelValues("skipped_disabled").Inc()
		return
	}
	failed := false
	ran, err := j.lock.RunExclusive(ctx, weeklySummaryLockName, weeklySummaryLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			failed = true
			slog.Error("weekly summary: pass finished with errors", "error", err)
		}
	})
	switch {
	case err != nil:
		slog.Warn("weekly summary: lock error", "error", err)
		metrics.WeeklySummaryTicks.WithLabelValues("error").Inc()
	case failed:
		metrics.WeeklySummaryTicks.WithLabelValues("error").Inc()
	case !ran:
		metrics.WeeklySummaryTicks.WithLabelValues("lock_held").Inc()
	default:
		metrics.WeeklySummaryTicks.WithLabelValues("ran").Inc()
	}
}

// weeklyWorkspace is one workspace and its sites, oldest first.
type weeklyWorkspace struct {
	orgID string
	sites []*database.Site
}

func groupWeeklySites(sites []*database.Site) []weeklyWorkspace {
	var out []weeklyWorkspace
	for _, s := range sites {
		if s.OrganizationID == nil || *s.OrganizationID == "" {
			continue
		}
		org := *s.OrganizationID
		if n := len(out); n > 0 && out[n-1].orgID == org {
			out[n-1].sites = append(out[n-1].sites, s)
			continue
		}
		out = append(out, weeklyWorkspace{orgID: org, sites: []*database.Site{s}})
	}
	return out
}

// WeeklySlot returns the workspace's most recent slot at or before now (Monday 08:00 in loc, the oldest site's
// timezone) and the week it summarises: its Monday as a civil date at UTC midnight, seven days before the slot's.
func WeeklySlot(now time.Time, loc *time.Location) (slot, week time.Time) {
	local := now.In(loc)
	sinceMonday := (int(local.Weekday()) + 6) % 7
	slot = time.Date(local.Year(), local.Month(), local.Day()-sinceMonday, weeklySummarySendHour, 0, 0, 0, loc)
	if slot.After(now) {
		slot = time.Date(slot.Year(), slot.Month(), slot.Day()-7, weeklySummarySendHour, 0, 0, 0, loc)
	}
	week = time.Date(slot.Year(), slot.Month(), slot.Day()-7, 0, 0, 0, 0, time.UTC)
	return slot, week
}

// weekEndsAt is the instant a site's week ends: the following Monday 00:00 in the site's own timezone.
func weekEndsAt(week time.Time, loc *time.Location) time.Time {
	return time.Date(week.Year(), week.Month(), week.Day()+7, 0, 0, 0, 0, loc)
}

// weeklyDue is when a workspace's week may be sent: its slot, or the end of its latest-ending site's week.
func weeklyDue(slot, week time.Time, sites []*database.Site) time.Time {
	due := slot
	for _, s := range sites {
		if end := weekEndsAt(week, database.SiteLocation(s)); end.After(due) {
			due = end
		}
	}
	return due
}

func weeklyKey(orgID string, week time.Time) string { return orgID + "|" + week.Format("2006-01-02") }

// summaryWeeklyDedupKey is the exactly-once guarantee for a workspace's week. 🔴 Nothing time-varying.
func summaryWeeklyDedupKey(orgID string, week time.Time) string {
	return fmt.Sprintf("summary_weekly:%s:%s", orgID, week.Format("2006-01-02"))
}

func (j *WeeklySummaryJob) runOnce(ctx context.Context) error {
	now := j.now()
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListWeeklySummaries(ctx, now.AddDate(0, 0, -21))
	if err != nil {
		return fmt.Errorf("list recorded weeks: %w", err)
	}
	recorded := make(map[string]database.WeeklySummaryRow, len(rows))
	for _, r := range rows {
		recorded[weeklyKey(r.OrganizationID, r.WeekStart)] = r
	}
	produced, failed := 0, 0
	for _, ws := range groupWeeklySites(sites) {
		if produced >= weeklySummaryBatch {
			break
		}
		slot, week := WeeklySlot(now, database.SiteLocation(ws.sites[0]))
		if slot.Before(j.cfg.NotBefore) {
			continue
		}
		due := weeklyDue(slot, week, ws.sites)
		if now.Before(due) {
			continue
		}
		r, seen := recorded[weeklyKey(ws.orgID, week)]
		if seen && (r.Status != database.WeeklySummaryClaimed || now.Sub(r.ClaimedAt) < weeklySummaryStaleClaim) {
			continue // finished, or being read by the other replica
		}
		if now.Sub(due) > weeklySummaryWindow {
			// The window closed. A week claimed and never finished (every pass failed on it) is recorded missed:
			// that is a failure somebody should see. A week nobody claimed is not: the workspace was not due by
			// then (new, or its beta switched on later), or the job was stopped, which its heartbeat alert reports.
			if seen {
				if err := j.db.FinishWeeklySummary(ctx, ws.orgID, week, database.WeeklySummaryMissed, 0, now); err != nil {
					failed++
					slog.Error("weekly summary: recording a missed week failed", "orgID", ws.orgID, "week", week.Format("2006-01-02"), "error", err)
					continue
				}
				metrics.WeeklySummaryWorkspaces.WithLabelValues("missed").Inc()
				slog.Warn("weekly summary: the send window closed on a week no pass could finish; recorded missed, never sent late",
					"orgID", ws.orgID, "week", week.Format("2006-01-02"), "due", due.Format(time.RFC3339))
			}
			continue
		}
		claimed, err := j.db.ClaimWeeklySummary(ctx, ws.orgID, week, now, now.Add(-weeklySummaryStaleClaim))
		if err != nil {
			failed++
			slog.Error("weekly summary: claim failed", "orgID", ws.orgID, "error", err)
			continue
		}
		if !claimed {
			continue
		}
		produced++
		if err := j.runWorkspace(ctx, ws, week, now); err != nil {
			failed++
			metrics.WeeklySummaryWorkspaces.WithLabelValues("error").Inc()
			slog.Error("weekly summary: the week stays claimed and is tried again after the claim goes stale",
				"orgID", ws.orgID, "week", week.Format("2006-01-02"), "error", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d workspace weeks failed", failed)
	}
	return nil
}

// runWorkspace reads a claimed week, then sends it, records it quiet, or records Iris's refusal.
func (j *WeeklySummaryJob) runWorkspace(ctx context.Context, ws weeklyWorkspace, week, now time.Time) error {
	if j.analyst != nil {
		// * Before the week is read: a change the watcher notices now is in this email (design §6, D1).
		if err := j.analyst.PrepareSummaryWeek(ctx, ws.sites, week); err != nil {
			metrics.WeeklySummaryAnalyst.WithLabelValues("prepare_error").Inc()
			slog.Error("weekly summary: Analyst's watcher could not run first; the week goes out with the changes it has",
				"orgID", ws.orgID, "week", week.Format("2006-01-02"), "error", err)
		}
	}
	payload, err := j.buildPayload(ctx, ws.sites, week)
	if err != nil {
		return err
	}
	if payload != nil {
		j.addAnalystChanges(ctx, payload, ws, week)
		addWeeklyLines(ctx, j.lines, j.flags, payload, ws.orgID, ws.sites, week)
	}
	if payload == nil {
		if err := j.db.FinishWeeklySummary(ctx, ws.orgID, week, database.WeeklySummaryQuiet, 0, now); err != nil {
			return err
		}
		metrics.WeeklySummaryWorkspaces.WithLabelValues("quiet").Inc()
		slog.Info("weekly summary: quiet week, nothing sent", "orgID", ws.orgID, "week", week.Format("2006-01-02"))
		return nil
	}
	status := database.WeeklySummarySent
	if err := j.produce(ctx, ws.orgID, payload, messaging.ProduceOpts{DedupKey: summaryWeeklyDedupKey(ws.orgID, week)}); err != nil {
		var apiErr *messaging.APIError
		if !errors.As(err, &apiErr) || !apiErr.Terminal() {
			return fmt.Errorf("produce: %w", err)
		}
		// Refused for good (dead-lettered by the chokepoint): retrying cannot fix it.
		status = database.WeeklySummaryFailed
		slog.Error("weekly summary: Iris refused the week for good", "orgID", ws.orgID, "week", week.Format("2006-01-02"), "error", err)
	}
	if err := j.db.FinishWeeklySummary(ctx, ws.orgID, week, status, len(payload.Sites), now); err != nil {
		return err
	}
	metrics.WeeklySummaryWorkspaces.WithLabelValues(status).Inc()
	if status == database.WeeklySummarySent {
		slog.Info("weekly summary: sent", "orgID", ws.orgID, "week", week.Format("2006-01-02"),
			"sites", len(payload.Sites), "moreSites", payload.MoreSites)
	}
	return nil
}

// addAnalystChanges puts the week's findings for the workspace's sites into the payload (options round B4): each its
// site's domain, the measured figures and the link to the finding on the site's Analyst page, at most
// WeeklySummaryMaxSites. A failed read sends the summary without them.
func (j *WeeklySummaryJob) addAnalystChanges(ctx context.Context, p *notifications.SummaryWeeklyPayload, ws weeklyWorkspace, week time.Time) {
	if j.analyst == nil {
		return
	}
	findings, err := j.analyst.SummaryWeekFindings(ctx, ws.sites, week)
	if err != nil {
		metrics.WeeklySummaryAnalyst.WithLabelValues("read_error").Inc()
		slog.Error("weekly summary: reading the changes Analyst noticed failed; the week goes out without them",
			"orgID", ws.orgID, "week", week.Format("2006-01-02"), "error", err)
		return
	}
	domains := make(map[string]string, len(ws.sites))
	for _, s := range ws.sites {
		domains[s.ID] = s.Domain
	}
	for _, f := range findings {
		domain, ours := domains[f.SiteID]
		if !ours || domain == "" || (f.Direction != "fall" && f.Direction != "rise") || f.Usual <= 0 {
			continue
		}
		if len(p.AnalystChanges) == WeeklySummaryMaxSites {
			break
		}
		p.AnalystChanges = append(p.AnalystChanges, notifications.SummaryWeeklyAnalystChange{
			SiteID:    f.SiteID,
			Domain:    domain,
			Direction: f.Direction,
			Visitors:  int64(f.Visitors),
			Usual:     f.Usual,
			URL:       j.cfg.FrontendURL + "/sites/" + url.PathEscape(f.SiteID) + "/analyst?finding=" + url.QueryEscape(f.ID),
		})
	}
	metrics.WeeklySummaryAnalyst.WithLabelValues("stated").Add(float64(len(p.AnalystChanges)))
}

func (j *WeeklySummaryJob) produce(ctx context.Context, orgID string, payload *notifications.SummaryWeeklyPayload, opts messaging.ProduceOpts) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	link := payload.DashboardURL
	label := "view_dashboard"
	_, _, err = j.db.CreateAndFanoutEvent(ctx, orgID, notifications.SummaryWeekly, raw, &link, &label, opts)
	return err
}

// buildPayload reads every site's week and assembles the email: the sites that had visits, most visitors first, at
// most WeeklySummaryMaxSites. nil when no site had a visit (ruling W5: no email).
func (j *WeeklySummaryJob) buildPayload(ctx context.Context, sites []*database.Site, week time.Time) (*notifications.SummaryWeeklyPayload, error) {
	type measured struct {
		site *database.Site
		n    WeeklySiteNumbers
	}
	var withVisits []measured
	for _, s := range sites {
		n, err := j.reader.WeeklySiteNumbers(ctx, s, week)
		if err != nil {
			return nil, fmt.Errorf("site %s: %w", s.ID, err)
		}
		if n.Visitors > 0 {
			withVisits = append(withVisits, measured{s, n})
		}
	}
	if len(withVisits) == 0 {
		return nil, nil
	}
	sort.SliceStable(withVisits, func(a, b int) bool {
		if withVisits[a].n.Visitors != withVisits[b].n.Visitors {
			return withVisits[a].n.Visitors > withVisits[b].n.Visitors
		}
		return withVisits[a].site.Domain < withVisits[b].site.Domain
	})
	p := &notifications.SummaryWeeklyPayload{
		WeekStart: week.Format("2006-01-02"),
		WeekEnd:   week.AddDate(0, 0, 6).Format("2006-01-02"),
		Sites:     []notifications.SummaryWeeklySite{},
	}
	for i, m := range withVisits {
		if i == WeeklySummaryMaxSites {
			p.MoreSites = len(withVisits) - WeeklySummaryMaxSites
			break
		}
		site := notifications.SummaryWeeklySite{
			SiteID:            m.site.ID,
			Domain:            m.site.Domain,
			URL:               j.siteWeekURL(m.site.ID, week),
			Visitors:          m.n.Visitors,
			VisitorsPrevious:  m.n.VisitorsPrevious,
			Pageviews:         m.n.Pageviews,
			PageviewsPrevious: m.n.PageviewsPrevious,
			TopPages:          []string{},
			TopSources:        []notifications.SummaryWeeklySource{},
		}
		for _, path := range m.n.TopPages {
			if len(site.TopPages) == weeklySummaryTopN {
				break
			}
			site.TopPages = append(site.TopPages, path)
		}
		site.TopSources = WeeklySourcesFor(m.n.TopSources)
		p.Sites = append(p.Sites, site)
	}
	p.DashboardURL = j.cfg.FrontendURL + "/sites"
	if len(p.Sites) == 1 && p.MoreSites == 0 {
		p.DashboardURL = p.Sites[0].URL
	}
	return p, nil
}

// siteWeekURL is the site's dashboard showing exactly that week (the dashboard reads the dates in the site's own
// timezone, as the email's numbers were).
func (j *WeeklySummaryJob) siteWeekURL(siteID string, week time.Time) string {
	q := url.Values{}
	q.Set("period", "custom")
	q.Set("start", week.Format("2006-01-02"))
	q.Set("end", week.AddDate(0, 0, 6).Format("2006-01-02"))
	return j.cfg.FrontendURL + "/sites/" + url.PathEscape(siteID) + "?" + q.Encode()
}

// WeeklySourcesFor turns a site's stored referrer rows (most visitors first) into the email's sources, named and
// grouped as the dashboard's Sources card names and groups them (mergeReferrersByDisplayName): rows that read the
// same, such as the "DuckDuckGo" a utm_source stores and the duckduckgo.com a browser referrer stores, become one
// source with their visitors added, most visitors first, at most weeklySummaryTopN. Rows the card leaves out
// (Unknown, empty) are left out here too.
func WeeklySourcesFor(rows []WeeklySource) []notifications.SummaryWeeklySource {
	out := []notifications.SummaryWeeklySource{}
	at := map[string]int{}
	for _, r := range rows {
		if r.Referrer == "" || r.Referrer == "Unknown" {
			continue
		}
		s := WeeklySourceFor(r)
		if i, ok := at[s.Label]; ok {
			out[i].Visitors += s.Visitors
			continue
		}
		at[s.Label] = len(out)
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Visitors > out[j].Visitors })
	if len(out) > weeklySummaryTopN {
		out = out[:weeklySummaryTopN]
	}
	return out
}

// WeeklySourceFor turns one stored referrer into the email's source, named as the dashboard names it: Direct and
// Shared Link get their glyphs; a platform, stored as its label, its host (duckduckgo.com) or its new name (X),
// reads as the platform with its logo; any other host reads as itself with its own favicon; anything else (a
// campaign word) keeps its words and the neutral glyph.
func WeeklySourceFor(src WeeklySource) notifications.SummaryWeeklySource {
	out := notifications.SummaryWeeklySource{Label: src.Referrer, Kind: "other", Visitors: src.Visitors}
	switch {
	case src.Referrer == ingestnorm.Direct:
		out.Kind = "direct"
	case src.Referrer == ingestnorm.SharedLink:
		out.Kind = "shared_link"
	default:
		label := ingestnorm.FormatReferrer(src.Referrer)
		if l, ok := ingestnorm.ReferrerLabelForName(label); ok {
			label = l
		}
		if d, ok := ingestnorm.ReferrerLogoDomain(label); ok {
			out.Kind, out.Domain = "favicon", d
		} else if host := strings.ToLower(src.Referrer); strings.Contains(host, ".") && !strings.ContainsAny(host, " /:?#") {
			out.Kind, out.Domain = "favicon", host
		} else {
			label = src.Referrer
		}
		out.Label = ingestnorm.ReferrerDisplayName(label)
	}
	return out
}

// WeeklyPreview is what a workspace's week would send, read now: the payload, or nil for a quiet week.
type WeeklyPreview struct {
	OrganizationID string                              `json:"organization_id"`
	Week           string                              `json:"week"`
	Slot           string                              `json:"slot"`
	Due            string                              `json:"due"`
	Sites          int                                 `json:"sites"`
	Payload        *notifications.SummaryWeeklyPayload `json:"payload"`
}

// Preview reads a workspace's week without claiming or sending anything. A zero week means the last whole week:
// the one its most recent slot summarises.
func (j *WeeklySummaryJob) Preview(ctx context.Context, orgID string, week time.Time) (*WeeklyPreview, error) {
	ws, err := j.workspace(ctx, orgID)
	if err != nil {
		return nil, err
	}
	slot, last := WeeklySlot(j.now(), database.SiteLocation(ws.sites[0]))
	if week.IsZero() {
		week = last
	} else {
		slot = time.Date(week.Year(), week.Month(), week.Day()+7, weeklySummarySendHour, 0, 0, 0, database.SiteLocation(ws.sites[0]))
	}
	payload, err := j.buildPayload(ctx, ws.sites, week)
	if err != nil {
		return nil, err
	}
	// * The lines as the Monday email would carry them (its beta asked as the send asks it), so a test send shows them.
	addWeeklyLines(ctx, j.lines, j.flags, payload, ws.orgID, ws.sites, week)
	return &WeeklyPreview{
		OrganizationID: orgID,
		Week:           week.Format("2006-01-02"),
		Slot:           slot.Format(time.RFC3339),
		Due:            weeklyDue(slot, week, ws.sites).Format(time.RFC3339),
		Sites:          len(ws.sites),
		Payload:        payload,
	}, nil
}

// SendTest sends a workspace's week to ONE member now, through the same type, payload and path as the Monday email,
// with its own dedup key (a test never stands in for the real week, and never blocks it). It claims and records
// nothing. It honours the kill switches like any send; it ignores the beta flag and the floor, which decide the
// Monday email's audience, not an operator's test.
func (j *WeeklySummaryJob) SendTest(ctx context.Context, orgID, userID string, week time.Time) (*WeeklyPreview, error) {
	if ok, engaged := features.MaySend(j.flags, features.WeeklySummaryDisabled); !ok {
		return nil, fmt.Errorf("%w: %s", ErrWeeklySummaryHeld, engaged)
	}
	// 🔴 A workspace's numbers go to its own members only, a test's included.
	members, err := j.db.CurrentOrgMembers(ctx, orgID, []string{userID})
	if err != nil {
		return nil, err
	}
	if len(members) != 1 {
		return nil, ErrWeeklySummaryNotMember
	}
	pv, err := j.Preview(ctx, orgID, week)
	if err != nil {
		return nil, err
	}
	if pv.Payload == nil {
		return pv, ErrWeeklySummaryQuiet
	}
	key := fmt.Sprintf("summary_weekly:test:%s:%s:%s:%d", orgID, pv.Week, userID, j.now().UnixNano())
	if err := j.produce(ctx, orgID, pv.Payload, messaging.ProduceOpts{
		DedupKey:   key,
		Recipients: []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: userID}},
	}); err != nil {
		return nil, err
	}
	return pv, nil
}

// ErrWeeklySummaryHeld is SendTest's answer while a kill switch is engaged or the rules have not loaded.
var ErrWeeklySummaryHeld = errors.New("a kill switch is engaged or not yet known")

// ErrWeeklySummaryNotMember is SendTest's answer for a recipient who is not a member of the workspace.
var ErrWeeklySummaryNotMember = errors.New("the recipient is not a member of the workspace")

// ErrWeeklySummaryQuiet is SendTest's answer for a week with no visits: there is nothing to send.
var ErrWeeklySummaryQuiet = errors.New("no site had a visit that week")

// ErrWeeklySummaryNoSites is the answer for a workspace with no site the summary may report on.
var ErrWeeklySummaryNoSites = errors.New("the workspace has no site the weekly summary reports on")

func (j *WeeklySummaryJob) workspace(ctx context.Context, orgID string) (weeklyWorkspace, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return weeklyWorkspace{}, err
	}
	for _, ws := range groupWeeklySites(sites) {
		if ws.orgID == orgID {
			return ws, nil
		}
	}
	return weeklyWorkspace{}, ErrWeeklySummaryNoSites
}
