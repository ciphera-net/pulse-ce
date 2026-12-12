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
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ─── The monthly summary (09-11-2026), the weekly summary's sibling (weekly_summary_job.go) ──
//
// On the 1st of each month, every workspace with a site that had visits in the month before gets one email, to every
// member (Iris fans the event out; each person can turn the category off): per site, its visitors and pageviews with
// the month before's, its top three pages and its top three sources, and a link to its dashboard for that month. The
// person's own data, never promotion: no plan, no feature news, no comparison with anybody else. It is a category of
// its own, so a person can keep the weekly and turn the monthly off, or the other way round.
//
// WHEN. A workspace's slot is the 1st of the month at 08:00 in the timezone of its OLDEST site, as the weekly's is
// Monday. The month summarised is the calendar month before that day, each site from its 1st at 00:00 to the next
// 1st at 00:00 in its OWN timezone, so a site west of the oldest one finishes its month later: the email waits for
// every site's month to end, so no number is partial. A month is sent within monthlySummaryWindow of that moment,
// never later: no email on the 3rd about the month before. The month's identity is its first day's date, the same
// for every timezone. When the 1st is a Monday both summaries go, each by its own rules; nothing here knows the other.
//
// 🔴 EXACTLY-ONCE IS IRIS'S DEDUP KEY, summary_monthly:<workspace>:<YYYY-MM>, which names nothing time-varying. The
// monthly_summaries row (migration 266) is claimed before the month is read and finished after, so a due workspace is
// read once, not every 15 minutes; a row left claimed by a pass that died is claimed again after
// monthlySummaryStaleClaim, and the dedup key drops the second produce if the first one landed.
//
// Gates: the kill switches monthly-summary-disabled and the umbrella customer-email-disabled (both fail closed,
// asked at the top of every tick); the beta flag monthly-summary per workspace (the Ciphera workspace and every
// workspace with beta features on, the beta rule), asked before a month is claimed, so a workspace outside the beta
// leaves no row; the NOT_BEFORE floor (no slot before it is ever sent); the demo fence (ListWeeklySummarySites, the
// weekly's own list of the sites a summary may report on).

const (
	monthlySummaryInterval = 15 * time.Minute
	monthlySummaryLockName = "monthly-summary"
	monthlySummaryLockTTL  = 10 * time.Minute
	// monthlySummarySendHour is the slot's local hour on the 1st, in the oldest site's timezone.
	monthlySummarySendHour = 8
	// monthlySummaryWindow is how long after its moment a month may still be sent. Past it the month is recorded
	// missed: an email about "the month before" that arrives days late is worse than none.
	monthlySummaryWindow = 24 * time.Hour
	// monthlySummaryStaleClaim is when a claimed row whose pass never finished may be claimed again. Longer than a
	// pass (the lock's TTL) so the other replica never takes a month that is still being read.
	monthlySummaryStaleClaim = 30 * time.Minute
	// monthlySummaryBatch bounds the workspaces one pass produces; the rest wait for the next tick.
	monthlySummaryBatch = 25
	// monthlySummaryLookBackDays is how far back the pass lists the months it has recorded. The month it judges starts
	// up to 63 days before now (measured over 2026 to 2028 in eight timezones, 62.8 at most: the month before the
	// slot's, when the slot is about to roll over to the next one), and a month the window closed on while claimed is
	// recorded missed for as long as it is the one judged, so the look-back has to reach its first day. The weekly's
	// 21 days cover its 14; 70 covers this with a margin.
	monthlySummaryLookBackDays = 70
	// MonthlySummaryMaxSites is how many sites one email lists (Iris's schema allows ten); more_sites counts the rest.
	MonthlySummaryMaxSites = 10
	// monthlySummaryTopN is how many pages a site lists. It is the weekly's, which MonthlySourcesFor also takes for
	// the sources: the two emails rank a site the same way.
	monthlySummaryTopN = weeklySummaryTopN
)

// MonthlySiteNumbers is one site's month as the dashboard's own reads measure it (api.SummaryReader). It is
// WeeklySiteNumbers' shape for a month.
type MonthlySiteNumbers struct {
	Visitors, VisitorsPrevious   int64
	Pageviews, PageviewsPrevious int64
	TopPages                     []string        // most viewed first
	TopSources                   []MonthlySource // most visitors first, as stored: up to the dashboard's ten, merged by name here
}

// MonthlySource is one referrer row as stored: a platform label, a host, Direct or Shared Link.
type MonthlySource struct {
	Referrer string
	Visitors int64
}

// MonthlySummaryReader reads a site's month and the month before (api.SummaryReader.MonthlySiteNumbers). month is the
// month's first day, a civil date at UTC midnight; the reader turns it into the site's own instants.
type MonthlySummaryReader interface {
	MonthlySiteNumbers(ctx context.Context, site *database.Site, month time.Time) (MonthlySiteNumbers, error)
}

// monthlySummaryStore is the database the job reads and writes. ListWeeklySummarySites is the live, non-demo sites of
// the workspaces that exist, ordered by workspace, oldest site first: the weekly summary's own definition of a site to
// report on, which a second query would only copy.
type monthlySummaryStore interface {
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	ListMonthlySummaries(ctx context.Context, from time.Time) ([]database.MonthlySummaryRow, error)
	ClaimMonthlySummary(ctx context.Context, orgID string, month, now, staleBefore time.Time) (bool, error)
	FinishMonthlySummary(ctx context.Context, orgID string, month time.Time, status string, sites int, now time.Time) error
	CurrentOrgMembers(ctx context.Context, orgID string, userIDs []string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// MonthlySummaryConfig is the job's configuration.
type MonthlySummaryConfig struct {
	// NotBefore is MONTHLY_SUMMARY_NOT_BEFORE: no slot before it is ever sent.
	NotBefore time.Time
	// FrontendURL is the dashboard's origin (FRONTEND_URL), for the links in the email.
	FrontendURL string
}

// MonthlySummaryJob produces the monthly summaries.
type MonthlySummaryJob struct {
	db     monthlySummaryStore
	reader MonthlySummaryReader
	lock   *distributed.Lock
	flags  features.Flags
	cfg    MonthlySummaryConfig
	now    func() time.Time
	lines  SummaryLinesReader // nil: the summary carries no lines (summary_lines.go)
}

// SetLines gives the job the reader of its sites' lines (main.go); they go in only for a workspace in the
// summary-lines beta (summary_lines.go).
func (j *MonthlySummaryJob) SetLines(r SummaryLinesReader) { j.lines = r }

// NewMonthlySummaryJob builds the job without starting it. Its flags are Off's until StartMonthlySummary sets them:
// a tick of a job built here runs nothing, and no workspace is in the beta.
func NewMonthlySummaryJob(db monthlySummaryStore, reader MonthlySummaryReader, lock *distributed.Lock, cfg MonthlySummaryConfig, now func() time.Time) *MonthlySummaryJob {
	cfg.FrontendURL = strings.TrimRight(cfg.FrontendURL, "/")
	return &MonthlySummaryJob{db: db, reader: reader, lock: lock, flags: features.Off(), cfg: cfg, now: now}
}

// StartMonthlySummary starts the job's loop, live, and returns (the package's spawn-and-return shape, as
// StartWeeklySummary). It is stopped at runtime by the monthly-summary-disabled kill switch or the
// customer-email-disabled umbrella; while either is engaged, or before the rules have loaded, every tick is skipped
// whole.
func StartMonthlySummary(ctx context.Context, j *MonthlySummaryJob, flags features.Flags) {
	if flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("jobs: StartMonthlySummary needs the feature flags that carry " + features.MonthlySummaryDisabled)
	}
	j.flags = flags
	slog.Info("monthly summary started", "mode", "live", "kill_switch", features.MonthlySummaryDisabled,
		"not_before", j.cfg.NotBefore.Format(time.RFC3339),
		"interval", monthlySummaryInterval.String(), "slot", "the 1st, 08:00, oldest site's timezone")
	go j.run(ctx)
}

// run is the loop: the first tick once the kill switches' rules have loaded, then one every monthlySummaryInterval.
func (j *MonthlySummaryJob) run(ctx context.Context) {
	if !j.flags.WaitReady(ctx) {
		return
	}
	j.tick(ctx)
	ticker := time.NewTicker(monthlySummaryInterval)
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

// SetFlags gives a job built with NewMonthlySummaryJob its flags without starting the loop (the internal preview and
// test-send routes ask the beta flag nothing but report it, and a test drives RunOnce with its own).
func (j *MonthlySummaryJob) SetFlags(flags features.Flags) { j.flags = flags }

// RunOnce runs one pass now, without the lock.
func (j *MonthlySummaryJob) RunOnce(ctx context.Context) error { return j.runOnce(ctx) }

func (j *MonthlySummaryJob) tick(ctx context.Context) {
	// * Stamped at the end of every tick, a skipped one included: the job is alive.
	defer metrics.MonthlySummaryLastRun.SetToCurrentTime()
	if ok, engaged := features.MaySend(j.flags, features.MonthlySummaryDisabled); !ok {
		slog.Info("monthly summary: tick skipped, a kill switch is engaged or not yet known", "switch", engaged)
		metrics.MonthlySummaryTicks.WithLabelValues("skipped_disabled").Inc()
		return
	}
	failed := false
	ran, err := j.lock.RunExclusive(ctx, monthlySummaryLockName, monthlySummaryLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			failed = true
			slog.Error("monthly summary: pass finished with errors", "error", err)
		}
	})
	switch {
	case err != nil:
		slog.Warn("monthly summary: lock error", "error", err)
		metrics.MonthlySummaryTicks.WithLabelValues("error").Inc()
	case failed:
		metrics.MonthlySummaryTicks.WithLabelValues("error").Inc()
	case !ran:
		metrics.MonthlySummaryTicks.WithLabelValues("lock_held").Inc()
	default:
		metrics.MonthlySummaryTicks.WithLabelValues("ran").Inc()
	}
}

// monthlyWorkspace is one workspace and its sites, oldest first: the weekly's grouping of the same site list.
type monthlyWorkspace = weeklyWorkspace

func groupMonthlySites(sites []*database.Site) []monthlyWorkspace { return groupWeeklySites(sites) }

// MonthlySlot returns the workspace's most recent slot at or before now (the 1st at 08:00 in loc, the oldest site's
// timezone) and the month it summarises: its first day as a civil date at UTC midnight, the month before the slot's.
func MonthlySlot(now time.Time, loc *time.Location) (slot, month time.Time) {
	local := now.In(loc)
	slot = time.Date(local.Year(), local.Month(), 1, monthlySummarySendHour, 0, 0, 0, loc)
	if slot.After(now) {
		slot = time.Date(slot.Year(), slot.Month()-1, 1, monthlySummarySendHour, 0, 0, 0, loc)
	}
	month = time.Date(slot.Year(), slot.Month()-1, 1, 0, 0, 0, 0, time.UTC)
	return slot, month
}

// monthEndsAt is the instant a site's month ends: the following 1st at 00:00 in the site's own timezone.
func monthEndsAt(month time.Time, loc *time.Location) time.Time {
	return time.Date(month.Year(), month.Month()+1, 1, 0, 0, 0, 0, loc)
}

// monthLastDay is the month's last day, a civil date at UTC midnight.
func monthLastDay(month time.Time) time.Time {
	return time.Date(month.Year(), month.Month()+1, 0, 0, 0, 0, 0, time.UTC)
}

// monthlyDue is when a workspace's month may be sent: its slot, or the end of its latest-ending site's month.
func monthlyDue(slot, month time.Time, sites []*database.Site) time.Time {
	due := slot
	for _, s := range sites {
		if end := monthEndsAt(month, database.SiteLocation(s)); end.After(due) {
			due = end
		}
	}
	return due
}

func monthlyKey(orgID string, month time.Time) string {
	return orgID + "|" + month.Format("2006-01-02")
}

// summaryMonthlyDedupKey is the exactly-once guarantee for a workspace's month. 🔴 Nothing time-varying.
func summaryMonthlyDedupKey(orgID string, month time.Time) string {
	return fmt.Sprintf("summary_monthly:%s:%s", orgID, month.Format("2006-01"))
}

func (j *MonthlySummaryJob) runOnce(ctx context.Context) error {
	now := j.now()
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListMonthlySummaries(ctx, now.AddDate(0, 0, -monthlySummaryLookBackDays))
	if err != nil {
		return fmt.Errorf("list recorded months: %w", err)
	}
	recorded := make(map[string]database.MonthlySummaryRow, len(rows))
	for _, r := range rows {
		recorded[monthlyKey(r.OrganizationID, r.MonthStart)] = r
	}
	produced, failed := 0, 0
	for _, ws := range groupMonthlySites(sites) {
		if produced >= monthlySummaryBatch {
			break
		}
		slot, month := MonthlySlot(now, database.SiteLocation(ws.sites[0]))
		if slot.Before(j.cfg.NotBefore) {
			continue
		}
		due := monthlyDue(slot, month, ws.sites)
		if now.Before(due) {
			continue
		}
		r, seen := recorded[monthlyKey(ws.orgID, month)]
		if seen && (r.Status != database.MonthlySummaryClaimed || now.Sub(r.ClaimedAt) < monthlySummaryStaleClaim) {
			continue // finished, or being read by the other replica
		}
		if now.Sub(due) > monthlySummaryWindow {
			// The window closed. A month claimed and never finished (every pass failed on it) is recorded missed:
			// that is a failure somebody should see. A month nobody claimed is not: the workspace was not due by
			// then (new, or its beta switched on later), or the job was stopped, which its heartbeat alert reports.
			if seen {
				if err := j.db.FinishMonthlySummary(ctx, ws.orgID, month, database.MonthlySummaryMissed, 0, now); err != nil {
					failed++
					slog.Error("monthly summary: recording a missed month failed", "orgID", ws.orgID, "month", month.Format("2006-01"), "error", err)
					continue
				}
				metrics.MonthlySummaryWorkspaces.WithLabelValues("missed").Inc()
				slog.Warn("monthly summary: the send window closed on a month no pass could finish; recorded missed, never sent late",
					"orgID", ws.orgID, "month", month.Format("2006-01"), "due", due.Format(time.RFC3339))
			}
			continue
		}
		claimed, err := j.db.ClaimMonthlySummary(ctx, ws.orgID, month, now, now.Add(-monthlySummaryStaleClaim))
		if err != nil {
			failed++
			slog.Error("monthly summary: claim failed", "orgID", ws.orgID, "error", err)
			continue
		}
		if !claimed {
			continue
		}
		produced++
		if err := j.runWorkspace(ctx, ws, month, now); err != nil {
			failed++
			metrics.MonthlySummaryWorkspaces.WithLabelValues("error").Inc()
			slog.Error("monthly summary: the month stays claimed and is tried again after the claim goes stale",
				"orgID", ws.orgID, "month", month.Format("2006-01"), "error", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d workspace months failed", failed)
	}
	return nil
}

// runWorkspace reads a claimed month, then sends it, records it quiet, or records Iris's refusal.
func (j *MonthlySummaryJob) runWorkspace(ctx context.Context, ws monthlyWorkspace, month, now time.Time) error {
	payload, err := j.buildPayload(ctx, ws.sites, month)
	if err != nil {
		return err
	}
	addMonthlyLines(ctx, j.lines, j.flags, payload, ws.orgID, ws.sites, month)
	if payload == nil {
		if err := j.db.FinishMonthlySummary(ctx, ws.orgID, month, database.MonthlySummaryQuiet, 0, now); err != nil {
			return err
		}
		metrics.MonthlySummaryWorkspaces.WithLabelValues("quiet").Inc()
		slog.Info("monthly summary: quiet month, nothing sent", "orgID", ws.orgID, "month", month.Format("2006-01"))
		return nil
	}
	status := database.MonthlySummarySent
	if err := j.produce(ctx, ws.orgID, payload, messaging.ProduceOpts{DedupKey: summaryMonthlyDedupKey(ws.orgID, month)}); err != nil {
		var apiErr *messaging.APIError
		if !errors.As(err, &apiErr) || !apiErr.Terminal() {
			return fmt.Errorf("produce: %w", err)
		}
		// Refused for good (dead-lettered by the chokepoint): retrying cannot fix it.
		status = database.MonthlySummaryFailed
		slog.Error("monthly summary: Iris refused the month for good", "orgID", ws.orgID, "month", month.Format("2006-01"), "error", err)
	}
	if err := j.db.FinishMonthlySummary(ctx, ws.orgID, month, status, len(payload.Sites), now); err != nil {
		return err
	}
	metrics.MonthlySummaryWorkspaces.WithLabelValues(status).Inc()
	if status == database.MonthlySummarySent {
		slog.Info("monthly summary: sent", "orgID", ws.orgID, "month", month.Format("2006-01"),
			"sites", len(payload.Sites), "moreSites", payload.MoreSites)
	}
	return nil
}

func (j *MonthlySummaryJob) produce(ctx context.Context, orgID string, payload *notifications.SummaryMonthlyPayload, opts messaging.ProduceOpts) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	link := payload.DashboardURL
	label := "view_dashboard"
	_, _, err = j.db.CreateAndFanoutEvent(ctx, orgID, notifications.SummaryMonthly, raw, &link, &label, opts)
	return err
}

// buildPayload reads every site's month and assembles the email: the sites that had visits, most visitors first, at
// most MonthlySummaryMaxSites. nil when no site had a visit: no email.
func (j *MonthlySummaryJob) buildPayload(ctx context.Context, sites []*database.Site, month time.Time) (*notifications.SummaryMonthlyPayload, error) {
	type measured struct {
		site *database.Site
		n    MonthlySiteNumbers
	}
	var withVisits []measured
	for _, s := range sites {
		n, err := j.reader.MonthlySiteNumbers(ctx, s, month)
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
	p := &notifications.SummaryMonthlyPayload{
		MonthStart: month.Format("2006-01-02"),
		MonthEnd:   monthLastDay(month).Format("2006-01-02"),
		Sites:      []notifications.SummaryMonthlySite{},
	}
	for i, m := range withVisits {
		if i == MonthlySummaryMaxSites {
			p.MoreSites = len(withVisits) - MonthlySummaryMaxSites
			break
		}
		site := notifications.SummaryMonthlySite{
			SiteID:            m.site.ID,
			Domain:            m.site.Domain,
			URL:               j.siteMonthURL(m.site.ID, month),
			Visitors:          m.n.Visitors,
			VisitorsPrevious:  m.n.VisitorsPrevious,
			Pageviews:         m.n.Pageviews,
			PageviewsPrevious: m.n.PageviewsPrevious,
			TopPages:          []string{},
			TopSources:        []notifications.SummaryMonthlySource{},
		}
		for _, path := range m.n.TopPages {
			if len(site.TopPages) == monthlySummaryTopN {
				break
			}
			site.TopPages = append(site.TopPages, path)
		}
		site.TopSources = MonthlySourcesFor(m.n.TopSources)
		p.Sites = append(p.Sites, site)
	}
	p.DashboardURL = j.cfg.FrontendURL + "/sites"
	if len(p.Sites) == 1 && p.MoreSites == 0 {
		p.DashboardURL = p.Sites[0].URL
	}
	return p, nil
}

// siteMonthURL is the site's dashboard showing exactly that month (the dashboard reads the dates in the site's own
// timezone, as the email's numbers were).
func (j *MonthlySummaryJob) siteMonthURL(siteID string, month time.Time) string {
	q := url.Values{}
	q.Set("period", "custom")
	q.Set("start", month.Format("2006-01-02"))
	q.Set("end", monthLastDay(month).Format("2006-01-02"))
	return j.cfg.FrontendURL + "/sites/" + url.PathEscape(siteID) + "?" + q.Encode()
}

// MonthlySourcesFor turns a site's stored referrer rows (most visitors first) into the email's sources. It is
// WeeklySourcesFor over the same rows, so the two emails name and group a source one way, as the dashboard's Sources
// card does: rows that read the same become one source with their visitors added, most visitors first, at most three.
func MonthlySourcesFor(rows []MonthlySource) []notifications.SummaryMonthlySource {
	stored := make([]WeeklySource, len(rows))
	for i, r := range rows {
		stored[i] = WeeklySource(r)
	}
	merged := WeeklySourcesFor(stored)
	out := make([]notifications.SummaryMonthlySource, len(merged))
	for i, s := range merged {
		out[i] = notifications.SummaryMonthlySource(s)
	}
	return out
}

// MonthlyPreview is what a workspace's month would send, read now: the payload, or nil for a quiet month.
type MonthlyPreview struct {
	OrganizationID string                               `json:"organization_id"`
	Month          string                               `json:"month"`
	Slot           string                               `json:"slot"`
	Due            string                               `json:"due"`
	Sites          int                                  `json:"sites"`
	Payload        *notifications.SummaryMonthlyPayload `json:"payload"`
}

// Preview reads a workspace's month without claiming or sending anything. A zero month means the last whole month:
// the one its most recent slot summarises.
func (j *MonthlySummaryJob) Preview(ctx context.Context, orgID string, month time.Time) (*MonthlyPreview, error) {
	ws, err := j.workspace(ctx, orgID)
	if err != nil {
		return nil, err
	}
	loc := database.SiteLocation(ws.sites[0])
	slot, last := MonthlySlot(j.now(), loc)
	if month.IsZero() {
		month = last
	} else {
		slot = time.Date(month.Year(), month.Month()+1, 1, monthlySummarySendHour, 0, 0, 0, loc)
	}
	payload, err := j.buildPayload(ctx, ws.sites, month)
	if err != nil {
		return nil, err
	}
	// * The lines as the email on the 1st would carry them, so a test send shows them.
	addMonthlyLines(ctx, j.lines, j.flags, payload, ws.orgID, ws.sites, month)
	return &MonthlyPreview{
		OrganizationID: orgID,
		Month:          month.Format("2006-01-02"),
		Slot:           slot.Format(time.RFC3339),
		Due:            monthlyDue(slot, month, ws.sites).Format(time.RFC3339),
		Sites:          len(ws.sites),
		Payload:        payload,
	}, nil
}

// SendTest sends a workspace's month to ONE member now, through the same type, payload and path as the summary on the
// 1st, with its own dedup key (a test never stands in for the real month, and never blocks it). It claims and records
// nothing. It honours the kill switches like any send; it ignores the floor, which decides when the monthly
// email starts, not an operator's test.
func (j *MonthlySummaryJob) SendTest(ctx context.Context, orgID, userID string, month time.Time) (*MonthlyPreview, error) {
	if ok, engaged := features.MaySend(j.flags, features.MonthlySummaryDisabled); !ok {
		return nil, fmt.Errorf("%w: %s", ErrMonthlySummaryHeld, engaged)
	}
	// 🔴 A workspace's numbers go to its own members only, a test's included.
	members, err := j.db.CurrentOrgMembers(ctx, orgID, []string{userID})
	if err != nil {
		return nil, err
	}
	if len(members) != 1 {
		return nil, ErrMonthlySummaryNotMember
	}
	pv, err := j.Preview(ctx, orgID, month)
	if err != nil {
		return nil, err
	}
	if pv.Payload == nil {
		return pv, ErrMonthlySummaryQuiet
	}
	key := fmt.Sprintf("summary_monthly:test:%s:%s:%s:%d", orgID, pv.Month[:7], userID, j.now().UnixNano())
	if err := j.produce(ctx, orgID, pv.Payload, messaging.ProduceOpts{
		DedupKey:   key,
		Recipients: []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: userID}},
	}); err != nil {
		return nil, err
	}
	return pv, nil
}

// ErrMonthlySummaryHeld is SendTest's answer while a kill switch is engaged or the rules have not loaded.
var ErrMonthlySummaryHeld = errors.New("a kill switch is engaged or not yet known")

// ErrMonthlySummaryNotMember is SendTest's answer for a recipient who is not a member of the workspace.
var ErrMonthlySummaryNotMember = errors.New("the recipient is not a member of the workspace")

// ErrMonthlySummaryQuiet is SendTest's answer for a month with no visits: there is nothing to send.
var ErrMonthlySummaryQuiet = errors.New("no site had a visit that month")

// ErrMonthlySummaryNoSites is the answer for a workspace with no site the summaries may report on.
var ErrMonthlySummaryNoSites = errors.New("the workspace has no site the monthly summary reports on")

func (j *MonthlySummaryJob) workspace(ctx context.Context, orgID string) (monthlyWorkspace, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return monthlyWorkspace{}, err
	}
	for _, ws := range groupMonthlySites(sites) {
		if ws.orgID == orgID {
			return ws, nil
		}
	}
	return monthlyWorkspace{}, ErrMonthlySummaryNoSites
}
