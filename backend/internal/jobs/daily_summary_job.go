//go:build !community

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
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ─── The daily summary (29-11-2026; plan an internal note, "Ask 17:
// engagement emails", E1; copy round 24, C24-1 A) ──
//
// Each morning, every workspace where somebody switched the daily summary on and a site had visits the day before gets
// one email, addressed to those members and nobody else: per site, its visitors and pageviews against the same weekday
// a week before (a Monday compared with a Sunday says nothing), its top three pages and its top three sources, and a
// link to its dashboard for that day. The weekly summary's table for one day; the person's own data, never promotion.
//
// WHO. The category starts off (Iris migration 061: summary_daily is in_app_only), so the email goes to the people who
// switched it on in Settings. The job asks Iris once per pass (GET /internal/v1/preferences/opted-in, the fan-out's
// own rule), keeps only the people who are still members of the workspace here, and ADDRESSES the event to them.
// 🔴 It never fans out: Iris writes an in-app copy of every event it fans out, so an org fan-out of a type that starts
// off would leave a daily item with every member. A workspace where nobody switched it on is skipped before anything is
// read, with no row; an Iris that cannot answer fails the pass, so nobody is sent anything rather than everybody.
//
// WHEN. A workspace's slot is 08:00 in the timezone of its OLDEST site, every day. The day summarised is the day
// before the slot's, each site midnight to midnight in its OWN timezone, so the email waits for every site's day to
// end. A day is sent within dailySummaryWindow of that moment, never later: the next morning brings the next day.
//
// 🔴 EXACTLY-ONCE IS IRIS'S DEDUP KEY, summary_daily:<workspace>:<day>, which names nothing time-varying. The
// daily_summaries row (migration 282) is claimed before the day is read and finished after, as weekly_summaries is.
//
// Gates: the kill switches daily-summary-disabled and the umbrella customer-email-disabled (both fail closed, asked
// at the top of every tick and again by Dittofeed's delivery); the daily-summary beta per workspace (the Ciphera team
// and every team with beta features on), asked after the workspace is due and before its day is claimed, so a
// workspace outside the beta leaves no row whoever switched it on; the DAILY_SUMMARY_NOT_BEFORE floor (no slot before
// it is ever sent); the demo fence (ListWeeklySummarySites).

const (
	dailySummaryInterval = 15 * time.Minute
	dailySummaryLockName = "daily-summary"
	dailySummaryLockTTL  = 10 * time.Minute
	// dailySummarySendHour is the slot's local hour, in the oldest site's timezone.
	dailySummarySendHour = 8
	// dailySummaryWindow is how long after its moment a day may still be sent. Past it the day is recorded missed: an
	// email about a day that arrives that evening is late, and the next morning's is about to come.
	dailySummaryWindow = 12 * time.Hour
	// dailySummaryStaleClaim is when a claimed row whose pass never finished may be claimed again. Longer than a pass
	// (the lock's TTL) so the other replica never takes a day that is still being read.
	dailySummaryStaleClaim = 30 * time.Minute
	// dailySummaryBatch bounds the workspaces one pass produces; the rest wait for the next tick.
	dailySummaryBatch = 25
	// dailySummaryLookback is how far back the recorded days are listed: further than any day still in its window.
	dailySummaryLookback = 3 * 24 * time.Hour

	// The Iris names the job asks about: the daily summary's category, for Pulse.
	dailySummaryProduct  = "pulse"
	dailySummaryCategory = "summary_daily"
)

// DailySummaryReader reads a site's day and the same weekday a week before (api.SummaryReader.DailySiteNumbers). day is
// a civil date at UTC midnight; the reader turns it into the site's own instants. The numbers are the weekly's shape.
type DailySummaryReader interface {
	DailySiteNumbers(ctx context.Context, site *database.Site, day time.Time) (WeeklySiteNumbers, error)
}

// DailySummaryOptedIn is Iris's answer to who switched the daily summary on (iris.Client.OptedInMembers).
type DailySummaryOptedIn interface {
	OptedInMembers(ctx context.Context, product, category string) ([]iris.OptedInOrg, error)
}

// dailySummaryStore is the database the job reads and writes.
type dailySummaryStore interface {
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	ListDailySummaries(ctx context.Context, from time.Time) ([]database.DailySummaryRow, error)
	ClaimDailySummary(ctx context.Context, orgID string, day, now, staleBefore time.Time) (bool, error)
	FinishDailySummary(ctx context.Context, orgID string, day time.Time, status string, sites, recipients int, now time.Time) error
	CurrentOrgMembers(ctx context.Context, orgID string, userIDs []string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// DailySummaryConfig is the job's configuration.
type DailySummaryConfig struct {
	// NotBefore is DAILY_SUMMARY_NOT_BEFORE: no slot before it is ever sent.
	NotBefore time.Time
	// FrontendURL is the dashboard's origin (FRONTEND_URL), for the links in the email.
	FrontendURL string
}

// DailySummaryJob produces the daily summaries.
type DailySummaryJob struct {
	db      dailySummaryStore
	reader  DailySummaryReader
	optedIn DailySummaryOptedIn
	lock    *distributed.Lock
	flags   features.Flags
	cfg     DailySummaryConfig
	now     func() time.Time
}

// NewDailySummaryJob builds the job without starting it. Its flags are Off's until StartDailySummary sets them: a tick
// of a job built here runs nothing, and no workspace is in the beta.
func NewDailySummaryJob(db dailySummaryStore, reader DailySummaryReader, optedIn DailySummaryOptedIn, lock *distributed.Lock, cfg DailySummaryConfig, now func() time.Time) *DailySummaryJob {
	cfg.FrontendURL = strings.TrimRight(cfg.FrontendURL, "/")
	return &DailySummaryJob{db: db, reader: reader, optedIn: optedIn, lock: lock, flags: features.Off(), cfg: cfg, now: now}
}

// StartDailySummary starts the job's loop, live, and returns. It is stopped at runtime by the daily-summary-disabled
// kill switch or the customer-email-disabled umbrella; while either is engaged, or before the rules have loaded, every
// tick is skipped whole. Each workspace is asked the daily-summary beta before its day is claimed.
func StartDailySummary(ctx context.Context, j *DailySummaryJob, flags features.Flags) {
	if flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("jobs: StartDailySummary needs the feature flags that carry " + features.DailySummaryDisabled)
	}
	j.flags = flags
	slog.Info("daily summary started", "mode", "live", "kill_switch", features.DailySummaryDisabled,
		"beta", features.DailySummary, "not_before", j.cfg.NotBefore.Format(time.RFC3339),
		"interval", dailySummaryInterval.String(), "slot", "08:00 daily, oldest site's timezone")
	go j.run(ctx)
}

// run is the loop: the first tick once the kill switches' rules have loaded, then one every dailySummaryInterval.
func (j *DailySummaryJob) run(ctx context.Context) {
	if !j.flags.WaitReady(ctx) {
		return
	}
	j.tick(ctx)
	ticker := time.NewTicker(dailySummaryInterval)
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

// SetFlags gives a job built with NewDailySummaryJob its flags without starting the loop (the internal preview and
// test-send routes ask the beta nothing but report it, and a test drives RunOnce with its own).
func (j *DailySummaryJob) SetFlags(flags features.Flags) { j.flags = flags }

// RunOnce runs one pass now, without the lock.
func (j *DailySummaryJob) RunOnce(ctx context.Context) error { return j.runOnce(ctx) }

func (j *DailySummaryJob) tick(ctx context.Context) {
	// * Stamped at the end of every tick, a skipped one included: the job is alive.
	defer metrics.DailySummaryLastRun.SetToCurrentTime()
	if ok, engaged := features.MaySend(j.flags, features.DailySummaryDisabled); !ok {
		slog.Info("daily summary: tick skipped, a kill switch is engaged or not yet known", "switch", engaged)
		metrics.DailySummaryTicks.WithLabelValues("skipped_disabled").Inc()
		return
	}
	failed := false
	ran, err := j.lock.RunExclusive(ctx, dailySummaryLockName, dailySummaryLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			failed = true
			slog.Error("daily summary: pass finished with errors", "error", err)
		}
	})
	switch {
	case err != nil:
		slog.Warn("daily summary: lock error", "error", err)
		metrics.DailySummaryTicks.WithLabelValues("error").Inc()
	case failed:
		metrics.DailySummaryTicks.WithLabelValues("error").Inc()
	case !ran:
		metrics.DailySummaryTicks.WithLabelValues("lock_held").Inc()
	default:
		metrics.DailySummaryTicks.WithLabelValues("ran").Inc()
	}
}

// DailySlot returns the workspace's most recent slot at or before now (08:00 in loc, the oldest site's timezone) and
// the day it summarises: the day before the slot's, as a civil date at UTC midnight.
func DailySlot(now time.Time, loc *time.Location) (slot, day time.Time) {
	local := now.In(loc)
	slot = time.Date(local.Year(), local.Month(), local.Day(), dailySummarySendHour, 0, 0, 0, loc)
	if slot.After(now) {
		slot = time.Date(local.Year(), local.Month(), local.Day()-1, dailySummarySendHour, 0, 0, 0, loc)
	}
	day = time.Date(slot.Year(), slot.Month(), slot.Day()-1, 0, 0, 0, 0, time.UTC)
	return slot, day
}

// dayEndsAt is the instant a site's day ends: the next midnight in the site's own timezone.
func dayEndsAt(day time.Time, loc *time.Location) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day()+1, 0, 0, 0, 0, loc)
}

// dailyDue is when a workspace's day may be sent: its slot, or the end of its latest-ending site's day.
func dailyDue(slot, day time.Time, sites []*database.Site) time.Time {
	due := slot
	for _, s := range sites {
		if end := dayEndsAt(day, database.SiteLocation(s)); end.After(due) {
			due = end
		}
	}
	return due
}

func dailyKey(orgID string, day time.Time) string { return orgID + "|" + day.Format("2006-01-02") }

// summaryDailyDedupKey is the exactly-once guarantee for a workspace's day. 🔴 Nothing time-varying.
func summaryDailyDedupKey(orgID string, day time.Time) string {
	return fmt.Sprintf("summary_daily:%s:%s", orgID, day.Format("2006-01-02"))
}

func (j *DailySummaryJob) runOnce(ctx context.Context) error {
	if j.optedIn == nil {
		return errors.New("Iris is not configured: nobody can be known to have switched the daily summary on")
	}
	now := j.now()
	// * First, and once per pass: a workspace nobody switched it on in is never read.
	opted, err := j.optedIn.OptedInMembers(ctx, dailySummaryProduct, dailySummaryCategory)
	if err != nil {
		return fmt.Errorf("ask Iris who switched the daily summary on: %w", err)
	}
	wants := make(map[string][]string, len(opted))
	for _, o := range opted {
		if o.OrgID != "" && len(o.UserIDs) > 0 {
			wants[o.OrgID] = o.UserIDs
		}
	}
	metrics.DailySummaryOptedIn.Set(float64(len(wants)))
	if len(wants) == 0 {
		return nil
	}
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListDailySummaries(ctx, now.Add(-dailySummaryLookback))
	if err != nil {
		return fmt.Errorf("list recorded days: %w", err)
	}
	recorded := make(map[string]database.DailySummaryRow, len(rows))
	for _, r := range rows {
		recorded[dailyKey(r.OrganizationID, r.Day)] = r
	}
	produced, failed := 0, 0
	for _, ws := range groupWeeklySites(sites) {
		if produced >= dailySummaryBatch {
			break
		}
		asked := wants[ws.orgID]
		if len(asked) == 0 {
			continue
		}
		slot, day := DailySlot(now, database.SiteLocation(ws.sites[0]))
		if slot.Before(j.cfg.NotBefore) {
			continue
		}
		due := dailyDue(slot, day, ws.sites)
		if now.Before(due) {
			continue
		}
		r, seen := recorded[dailyKey(ws.orgID, day)]
		if seen && (r.Status != database.DailySummaryClaimed || now.Sub(r.ClaimedAt) < dailySummaryStaleClaim) {
			continue // finished, or being read by the other replica
		}
		if now.Sub(due) > dailySummaryWindow {
			// The window closed. A day claimed and never finished (every pass failed on it) is recorded missed: that
			// is a failure somebody should see. A day nobody claimed is not (the job was stopped, which its heartbeat
			// alert reports, or the person switched it on later in the day).
			if seen {
				if err := j.db.FinishDailySummary(ctx, ws.orgID, day, database.DailySummaryMissed, 0, 0, now); err != nil {
					failed++
					slog.Error("daily summary: recording a missed day failed", "orgID", ws.orgID, "day", day.Format("2006-01-02"), "error", err)
					continue
				}
				metrics.DailySummaryWorkspaces.WithLabelValues("missed").Inc()
				slog.Warn("daily summary: the send window closed on a day no pass could finish; recorded missed, never sent late",
					"orgID", ws.orgID, "day", day.Format("2006-01-02"), "due", due.Format(time.RFC3339))
			}
			continue
		}
		if !j.flags.Enabled(features.DailySummary, features.Subject{OrganizationID: ws.orgID}) {
			continue // outside the beta: no row, whoever switched it on
		}
		// 🔴 A workspace's numbers go to its own members only. Iris's membership mirror can lag a removal, so the
		// people Iris names are kept only while they are members here.
		members, err := j.db.CurrentOrgMembers(ctx, ws.orgID, asked)
		if err != nil {
			failed++
			slog.Error("daily summary: reading the workspace's members failed", "orgID", ws.orgID, "error", err)
			continue
		}
		if len(members) == 0 {
			continue
		}
		claimed, err := j.db.ClaimDailySummary(ctx, ws.orgID, day, now, now.Add(-dailySummaryStaleClaim))
		if err != nil {
			failed++
			slog.Error("daily summary: claim failed", "orgID", ws.orgID, "error", err)
			continue
		}
		if !claimed {
			continue
		}
		produced++
		if err := j.runWorkspace(ctx, ws, day, members, now); err != nil {
			failed++
			metrics.DailySummaryWorkspaces.WithLabelValues("error").Inc()
			slog.Error("daily summary: the day stays claimed and is tried again after the claim goes stale",
				"orgID", ws.orgID, "day", day.Format("2006-01-02"), "error", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d workspace days failed", failed)
	}
	return nil
}

// runWorkspace reads a claimed day, then sends it to members, records it quiet, or records Iris's refusal.
func (j *DailySummaryJob) runWorkspace(ctx context.Context, ws weeklyWorkspace, day time.Time, members []string, now time.Time) error {
	payload, err := j.buildPayload(ctx, ws.sites, day)
	if err != nil {
		return err
	}
	if payload == nil {
		if err := j.db.FinishDailySummary(ctx, ws.orgID, day, database.DailySummaryQuiet, 0, 0, now); err != nil {
			return err
		}
		metrics.DailySummaryWorkspaces.WithLabelValues("quiet").Inc()
		slog.Info("daily summary: quiet day, nothing sent", "orgID", ws.orgID, "day", day.Format("2006-01-02"))
		return nil
	}
	status := database.DailySummarySent
	if err := j.produce(ctx, ws.orgID, payload, messaging.ProduceOpts{
		DedupKey:   summaryDailyDedupKey(ws.orgID, day),
		Recipients: dailyRecipients(members),
	}); err != nil {
		var apiErr *messaging.APIError
		if !errors.As(err, &apiErr) || !apiErr.Terminal() {
			return fmt.Errorf("produce: %w", err)
		}
		// Refused for good (dead-lettered by the chokepoint): retrying cannot fix it.
		status = database.DailySummaryFailed
		slog.Error("daily summary: Iris refused the day for good", "orgID", ws.orgID, "day", day.Format("2006-01-02"), "error", err)
	}
	if err := j.db.FinishDailySummary(ctx, ws.orgID, day, status, len(payload.Sites), len(members), now); err != nil {
		return err
	}
	metrics.DailySummaryWorkspaces.WithLabelValues(status).Inc()
	if status == database.DailySummarySent {
		slog.Info("daily summary: sent", "orgID", ws.orgID, "day", day.Format("2006-01-02"),
			"sites", len(payload.Sites), "moreSites", payload.MoreSites, "recipients", len(members))
	}
	return nil
}

// dailyRecipients addresses the event to each member by their user id, in a stable order.
func dailyRecipients(members []string) []messaging.Subject {
	ids := append([]string(nil), members...)
	sort.Strings(ids)
	out := make([]messaging.Subject, 0, len(ids))
	for _, id := range ids {
		out = append(out, messaging.Subject{SubjectType: messaging.SubjectTypeUser, SubjectRef: id})
	}
	return out
}

func (j *DailySummaryJob) produce(ctx context.Context, orgID string, payload *notifications.SummaryDailyPayload, opts messaging.ProduceOpts) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	link := payload.DashboardURL
	label := "view_dashboard"
	_, _, err = j.db.CreateAndFanoutEvent(ctx, orgID, notifications.SummaryDaily, raw, &link, &label, opts)
	return err
}

// buildPayload reads every site's day and assembles the email: the sites that had visits, most visitors first, at most
// WeeklySummaryMaxSites. nil when no site had a visit (no email: a day with nothing in it says nothing).
func (j *DailySummaryJob) buildPayload(ctx context.Context, sites []*database.Site, day time.Time) (*notifications.SummaryDailyPayload, error) {
	type measured struct {
		site *database.Site
		n    WeeklySiteNumbers
	}
	var withVisits []measured
	for _, s := range sites {
		n, err := j.reader.DailySiteNumbers(ctx, s, day)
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
	p := &notifications.SummaryDailyPayload{
		Day:   day.Format("2006-01-02"),
		Sites: []notifications.SummaryDailySite{},
	}
	for i, m := range withVisits {
		if i == WeeklySummaryMaxSites {
			p.MoreSites = len(withVisits) - WeeklySummaryMaxSites
			break
		}
		site := notifications.SummaryDailySite{
			SiteID:            m.site.ID,
			Domain:            m.site.Domain,
			URL:               j.siteDayURL(m.site.ID, day),
			Visitors:          m.n.Visitors,
			VisitorsPrevious:  m.n.VisitorsPrevious,
			Pageviews:         m.n.Pageviews,
			PageviewsPrevious: m.n.PageviewsPrevious,
			TopPages:          []string{},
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

// siteDayURL is the site's dashboard showing exactly that day (the dashboard reads the date in the site's own timezone,
// as the email's numbers were).
func (j *DailySummaryJob) siteDayURL(siteID string, day time.Time) string {
	q := url.Values{}
	q.Set("period", "custom")
	q.Set("start", day.Format("2006-01-02"))
	q.Set("end", day.Format("2006-01-02"))
	return j.cfg.FrontendURL + "/sites/" + url.PathEscape(siteID) + "?" + q.Encode()
}

// DailyPreview is what a workspace's day would send, read now: the payload, or nil for a quiet day. BetaOn is whether
// the daily-summary beta is on for the workspace, which the pass asks and a preview only reports.
type DailyPreview struct {
	OrganizationID string                             `json:"organization_id"`
	Day            string                             `json:"day"`
	Slot           string                             `json:"slot"`
	Due            string                             `json:"due"`
	Sites          int                                `json:"sites"`
	BetaOn         bool                               `json:"beta_on"`
	Payload        *notifications.SummaryDailyPayload `json:"payload"`
}

// Preview reads a workspace's day without claiming or sending anything. A zero day means the day its most recent slot
// summarises.
func (j *DailySummaryJob) Preview(ctx context.Context, orgID string, day time.Time) (*DailyPreview, error) {
	ws, err := j.workspace(ctx, orgID)
	if err != nil {
		return nil, err
	}
	loc := database.SiteLocation(ws.sites[0])
	slot, last := DailySlot(j.now(), loc)
	if day.IsZero() {
		day = last
	} else {
		slot = time.Date(day.Year(), day.Month(), day.Day()+1, dailySummarySendHour, 0, 0, 0, loc)
	}
	payload, err := j.buildPayload(ctx, ws.sites, day)
	if err != nil {
		return nil, err
	}
	return &DailyPreview{
		OrganizationID: orgID,
		Day:            day.Format("2006-01-02"),
		Slot:           slot.Format(time.RFC3339),
		Due:            dailyDue(slot, day, ws.sites).Format(time.RFC3339),
		Sites:          len(ws.sites),
		BetaOn:         j.flags.Enabled(features.DailySummary, features.Subject{OrganizationID: orgID}),
		Payload:        payload,
	}, nil
}

// SendTest sends a workspace's day to ONE member now, through the same type, payload and path as the morning email,
// with its own dedup key (a test never stands in for the real day, and never blocks it). It claims and records
// nothing. It honours the kill switches like any send; it ignores the beta, the floor and whether the person switched
// the daily summary on, which decide the morning email's audience, not an operator's test.
func (j *DailySummaryJob) SendTest(ctx context.Context, orgID, userID string, day time.Time) (*DailyPreview, error) {
	if ok, engaged := features.MaySend(j.flags, features.DailySummaryDisabled); !ok {
		return nil, fmt.Errorf("%w: %s", ErrDailySummaryHeld, engaged)
	}
	// 🔴 A workspace's numbers go to its own members only, a test's included.
	members, err := j.db.CurrentOrgMembers(ctx, orgID, []string{userID})
	if err != nil {
		return nil, err
	}
	if len(members) != 1 {
		return nil, ErrDailySummaryNotMember
	}
	pv, err := j.Preview(ctx, orgID, day)
	if err != nil {
		return nil, err
	}
	if pv.Payload == nil {
		return pv, ErrDailySummaryQuiet
	}
	key := fmt.Sprintf("summary_daily:test:%s:%s:%s:%d", orgID, pv.Day, userID, j.now().UnixNano())
	if err := j.produce(ctx, orgID, pv.Payload, messaging.ProduceOpts{DedupKey: key, Recipients: dailyRecipients(members)}); err != nil {
		return nil, err
	}
	return pv, nil
}

// ErrDailySummaryHeld is SendTest's answer while a kill switch is engaged or the rules have not loaded.
var ErrDailySummaryHeld = errors.New("a kill switch is engaged or not yet known")

// ErrDailySummaryNotMember is SendTest's answer for a recipient who is not a member of the workspace.
var ErrDailySummaryNotMember = errors.New("the recipient is not a member of the workspace")

// ErrDailySummaryQuiet is SendTest's answer for a day with no visits: there is nothing to send.
var ErrDailySummaryQuiet = errors.New("no site had a visit that day")

// ErrDailySummaryNoSites is the answer for a workspace with no site the daily summary may report on.
var ErrDailySummaryNoSites = errors.New("the workspace has no site the daily summary reports on")

func (j *DailySummaryJob) workspace(ctx context.Context, orgID string) (weeklyWorkspace, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return weeklyWorkspace{}, err
	}
	for _, ws := range groupWeeklySites(sites) {
		if ws.orgID == orgID {
			return ws, nil
		}
	}
	return weeklyWorkspace{}, ErrDailySummaryNoSites
}
