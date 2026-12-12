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

// ─── The yearly summary, the monthly summary's sibling (monthly_summary_job.go) ──
//
// On 1 January, every workspace with a site that had visits in the year before gets one email, to every member (Iris
// fans the event out; each person can turn the category off): per site, its visitors and pageviews over the year, its
// top three pages and its top three sources, and a link to its dashboard for that year, plus two optional facts: the
// first day its numbers cover (only when that is after 1 January) and its busiest month (only when two or more months
// had visitors). The person's own data, never promotion, and NO comparison with the year before. A category of its own
// (summary_yearly), so a person can keep the weekly and the monthly and turn the yearly off, or the other way round.
//
// WHEN. A workspace's slot is 1 January at 08:00 in the timezone of its OLDEST site, as the monthly's is the 1st.
// The year summarised is the calendar year before that day, each site from 1 January 00:00 to the next 1 January
// 00:00 in its OWN timezone, so a site west of the oldest one finishes its year later: the email waits for every
// site's year to end, so no number is partial. A year is sent within yearlySummaryWindow of that moment, never later.
// The year's identity is its first day's date, the same for every timezone. December's monthly summary goes the same
// morning; the two jobs know nothing of each other.
//
// DECEMBER ONLY. A workspace whose visits in the year ALL fall in December (the sites' month series, read by the
// reader) would get a yearly email that repeats December's monthly one. Nothing is sent and the row is finished
// `december_only`, counted under its own metric label.
//
// 🔴 EXACTLY-ONCE IS IRIS'S DEDUP KEY, summary_yearly:<workspace>:<YYYY>, which names nothing time-varying. The
// yearly_summaries row (migration 280) is claimed before the year is read and finished after, so a due workspace is
// read once, not every 15 minutes; a row left claimed by a pass that died is claimed again after
// yearlySummaryStaleClaim, and the dedup key drops the second produce if the first one landed.
//
// Gates: the kill switches yearly-summary-disabled and the umbrella customer-email-disabled (both fail closed, asked
// at the top of every tick); the yearly-summary beta per workspace (the Ciphera workspace and every workspace with
// beta features on, the beta rule), asked after the workspace is due and before its year is claimed, so a workspace
// outside the beta leaves no row; the YEARLY_SUMMARY_NOT_BEFORE floor (no slot before it is ever sent); the demo fence
// (ListWeeklySummarySites, the weekly's own list of the sites a summary may report on).

const (
	yearlySummaryInterval = 15 * time.Minute
	yearlySummaryLockName = "yearly-summary"
	yearlySummaryLockTTL  = 10 * time.Minute
	// yearlySummarySendHour is the slot's local hour on 1 January, in the oldest site's timezone.
	yearlySummarySendHour = 8
	// yearlySummaryWindow is how long after its moment a year may still be sent. Past it the year is recorded
	// missed: an email about "the year before" that arrives days late is worse than none.
	yearlySummaryWindow = 24 * time.Hour
	// yearlySummaryStaleClaim is when a claimed row whose pass never finished may be claimed again. Longer than a
	// pass (the lock's TTL) so the other replica never takes a year that is still being read.
	yearlySummaryStaleClaim = 30 * time.Minute
	// yearlySummaryBatch bounds the workspaces one pass produces; the rest wait for the next tick.
	yearlySummaryBatch = 25
	// yearlySummaryLookBackDays is how far back the pass lists the years it has recorded. On 31 December of year Y
	// the most recent slot is still 1 January of Y, so the year it judges, Y-1, started 1 January of Y-1: up to 365
	// + 365 = 730 days before now, 731 when Y or Y-1 is a leap year, and up to a day more in the far east or west
	// where the slot's 08:00 and the UTC date differ (731 days and 8 hours from the slot's start to the next slot, plus
	// the zone's offset against UTC, at most 14 hours: under 732). A year the window closed on while claimed is recorded
	// missed for as long as it is the one judged, so the look-back has to reach its first day. The monthly's 70 days
	// cover its 63; 750 covers this with a margin (a test measures it over eight zones and ten years).
	yearlySummaryLookBackDays = 750
	// YearlySummaryMaxSites is how many sites one email lists (Iris's schema allows ten); more_sites counts the rest.
	YearlySummaryMaxSites = 10
	// yearlySummaryTopN is how many pages a site lists: the weekly's, so the emails rank a site the same way.
	yearlySummaryTopN = weeklySummaryTopN
)

// YearlySiteNumbers is one site's year as the dashboard's own reads measure it (api.SummaryReader). It is
// MonthlySiteNumbers' shape without the previous period, plus the two facts the email may state.
type YearlySiteNumbers struct {
	Visitors, Pageviews int64
	TopPages            []string       // most viewed first
	TopSources          []YearlySource // most visitors first, as stored: up to the dashboard's ten, merged by name here
	// FirstDay is the first day the site's numbers cover, a civil date at UTC midnight, set only when it is after
	// the year's first day and inside the year. nil otherwise (never a zero time).
	FirstDay *time.Time
	// BusiestMonth is the month of the year with the most visitors (the earliest on a tie), set only when two or more
	// months had visitors. nil otherwise.
	BusiestMonth *YearlyBusiestMonth
	// AllVisitsInDecember is true when the site's month series shows visitors in December and in no other month.
	// False when no month shows visitors (the series says nothing: the number is not guessed from it).
	AllVisitsInDecember bool
}

// YearlyBusiestMonth is a month of the year and its visitors.
type YearlyBusiestMonth struct {
	Month    time.Time // the month's first day, a civil date at UTC midnight
	Visitors int64
}

// YearlySource is one referrer row as stored: a platform label, a host, Direct or Shared Link.
type YearlySource struct {
	Referrer string
	Visitors int64
}

// YearlySummaryReader reads a site's year (api.SummaryReader.YearlySiteNumbers). year is the year's first day, a civil
// date at UTC midnight; the reader turns it into the site's own instants.
type YearlySummaryReader interface {
	YearlySiteNumbers(ctx context.Context, site *database.Site, year time.Time) (YearlySiteNumbers, error)
}

// yearlySummaryStore is the database the job reads and writes. ListWeeklySummarySites is the live, non-demo sites of
// the workspaces that exist, ordered by workspace, oldest site first: the weekly summary's own definition of a site to
// report on, which a second query would only copy.
type yearlySummaryStore interface {
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	ListYearlySummaries(ctx context.Context, from time.Time) ([]database.YearlySummaryRow, error)
	ClaimYearlySummary(ctx context.Context, orgID string, year, now, staleBefore time.Time) (bool, error)
	FinishYearlySummary(ctx context.Context, orgID string, year time.Time, status string, sites int, now time.Time) error
	CurrentOrgMembers(ctx context.Context, orgID string, userIDs []string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// YearlySummaryConfig is the job's configuration.
type YearlySummaryConfig struct {
	// NotBefore is YEARLY_SUMMARY_NOT_BEFORE: no slot before it is ever sent.
	NotBefore time.Time
	// FrontendURL is the dashboard's origin (FRONTEND_URL), for the links in the email.
	FrontendURL string
}

// YearlySummaryJob produces the yearly summaries.
type YearlySummaryJob struct {
	db     yearlySummaryStore
	reader YearlySummaryReader
	lock   *distributed.Lock
	flags  features.Flags
	cfg    YearlySummaryConfig
	now    func() time.Time
}

// NewYearlySummaryJob builds the job without starting it. Its flags are Off's until StartYearlySummary sets them:
// a tick of a job built here runs nothing, and no workspace is in the beta.
func NewYearlySummaryJob(db yearlySummaryStore, reader YearlySummaryReader, lock *distributed.Lock, cfg YearlySummaryConfig, now func() time.Time) *YearlySummaryJob {
	cfg.FrontendURL = strings.TrimRight(cfg.FrontendURL, "/")
	return &YearlySummaryJob{db: db, reader: reader, lock: lock, flags: features.Off(), cfg: cfg, now: now}
}

// StartYearlySummary starts the job's loop, live, and returns (the package's spawn-and-return shape, as
// StartMonthlySummary). It is stopped at runtime by the yearly-summary-disabled kill switch or the
// customer-email-disabled umbrella; while either is engaged, or before the rules have loaded, every tick is skipped
// whole. Each workspace is asked the yearly-summary beta before its year is claimed.
func StartYearlySummary(ctx context.Context, j *YearlySummaryJob, flags features.Flags) {
	if flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("jobs: StartYearlySummary needs the feature flags that carry " + features.YearlySummaryDisabled)
	}
	j.flags = flags
	slog.Info("yearly summary started", "mode", "live", "kill_switch", features.YearlySummaryDisabled,
		"beta", features.YearlySummary, "not_before", j.cfg.NotBefore.Format(time.RFC3339),
		"interval", yearlySummaryInterval.String(), "slot", "1 January, 08:00, oldest site's timezone")
	go j.run(ctx)
}

// run is the loop: the first tick once the kill switches' rules have loaded, then one every yearlySummaryInterval.
func (j *YearlySummaryJob) run(ctx context.Context) {
	if !j.flags.WaitReady(ctx) {
		return
	}
	j.tick(ctx)
	ticker := time.NewTicker(yearlySummaryInterval)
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

// SetFlags gives a job built with NewYearlySummaryJob its flags without starting the loop (the internal preview and
// test-send routes ask the beta flag nothing but report it, and a test drives RunOnce with its own).
func (j *YearlySummaryJob) SetFlags(flags features.Flags) { j.flags = flags }

// RunOnce runs one pass now, without the lock.
func (j *YearlySummaryJob) RunOnce(ctx context.Context) error { return j.runOnce(ctx) }

func (j *YearlySummaryJob) tick(ctx context.Context) {
	// * Stamped at the end of every tick, a skipped one included: the job is alive.
	defer metrics.YearlySummaryLastRun.SetToCurrentTime()
	if ok, engaged := features.MaySend(j.flags, features.YearlySummaryDisabled); !ok {
		slog.Info("yearly summary: tick skipped, a kill switch is engaged or not yet known", "switch", engaged)
		metrics.YearlySummaryTicks.WithLabelValues("skipped_disabled").Inc()
		return
	}
	failed := false
	ran, err := j.lock.RunExclusive(ctx, yearlySummaryLockName, yearlySummaryLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			failed = true
			slog.Error("yearly summary: pass finished with errors", "error", err)
		}
	})
	switch {
	case err != nil:
		slog.Warn("yearly summary: lock error", "error", err)
		metrics.YearlySummaryTicks.WithLabelValues("error").Inc()
	case failed:
		metrics.YearlySummaryTicks.WithLabelValues("error").Inc()
	case !ran:
		metrics.YearlySummaryTicks.WithLabelValues("lock_held").Inc()
	default:
		metrics.YearlySummaryTicks.WithLabelValues("ran").Inc()
	}
}

// yearlyWorkspace is one workspace and its sites, oldest first: the weekly's grouping of the same site list.
type yearlyWorkspace = weeklyWorkspace

func groupYearlySites(sites []*database.Site) []yearlyWorkspace { return groupWeeklySites(sites) }

// YearlySlot returns the workspace's most recent slot at or before now (1 January at 08:00 in loc, the oldest site's
// timezone) and the year it summarises: its first day as a civil date at UTC midnight, the year before the slot's.
func YearlySlot(now time.Time, loc *time.Location) (slot, year time.Time) {
	local := now.In(loc)
	slot = time.Date(local.Year(), time.January, 1, yearlySummarySendHour, 0, 0, 0, loc)
	if slot.After(now) {
		slot = time.Date(slot.Year()-1, time.January, 1, yearlySummarySendHour, 0, 0, 0, loc)
	}
	year = time.Date(slot.Year()-1, time.January, 1, 0, 0, 0, 0, time.UTC)
	return slot, year
}

// yearEndsAt is the instant a site's year ends: the following 1 January at 00:00 in the site's own timezone.
func yearEndsAt(year time.Time, loc *time.Location) time.Time {
	return time.Date(year.Year()+1, time.January, 1, 0, 0, 0, 0, loc)
}

// yearLastDay is the year's last day (31 December), a civil date at UTC midnight.
func yearLastDay(year time.Time) time.Time {
	return time.Date(year.Year(), time.December, 31, 0, 0, 0, 0, time.UTC)
}

// yearlyDue is when a workspace's year may be sent: its slot, or the end of its latest-ending site's year.
func yearlyDue(slot, year time.Time, sites []*database.Site) time.Time {
	due := slot
	for _, s := range sites {
		if end := yearEndsAt(year, database.SiteLocation(s)); end.After(due) {
			due = end
		}
	}
	return due
}

func yearlyKey(orgID string, year time.Time) string {
	return orgID + "|" + year.Format("2006-01-02")
}

// summaryYearlyDedupKey is the exactly-once guarantee for a workspace's year. 🔴 Nothing time-varying.
func summaryYearlyDedupKey(orgID string, year time.Time) string {
	return fmt.Sprintf("summary_yearly:%s:%s", orgID, year.Format("2006"))
}

func (j *YearlySummaryJob) runOnce(ctx context.Context) error {
	now := j.now()
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	rows, err := j.db.ListYearlySummaries(ctx, now.AddDate(0, 0, -yearlySummaryLookBackDays))
	if err != nil {
		return fmt.Errorf("list recorded years: %w", err)
	}
	recorded := make(map[string]database.YearlySummaryRow, len(rows))
	for _, r := range rows {
		recorded[yearlyKey(r.OrganizationID, r.YearStart)] = r
	}
	produced, failed := 0, 0
	for _, ws := range groupYearlySites(sites) {
		if produced >= yearlySummaryBatch {
			break
		}
		slot, year := YearlySlot(now, database.SiteLocation(ws.sites[0]))
		if slot.Before(j.cfg.NotBefore) {
			continue
		}
		due := yearlyDue(slot, year, ws.sites)
		if now.Before(due) {
			continue
		}
		if !j.flags.Enabled(features.YearlySummary, features.Subject{OrganizationID: ws.orgID}) {
			continue
		}
		r, seen := recorded[yearlyKey(ws.orgID, year)]
		if seen && (r.Status != database.YearlySummaryClaimed || now.Sub(r.ClaimedAt) < yearlySummaryStaleClaim) {
			continue // finished, or being read by the other replica
		}
		if now.Sub(due) > yearlySummaryWindow {
			// The window closed. A year claimed and never finished (every pass failed on it) is recorded missed:
			// that is a failure somebody should see. A year nobody claimed is not: the workspace was not due by
			// then (new, or its beta switched on later), or the job was stopped, which its heartbeat alert reports.
			if seen {
				if err := j.db.FinishYearlySummary(ctx, ws.orgID, year, database.YearlySummaryMissed, 0, now); err != nil {
					failed++
					slog.Error("yearly summary: recording a missed year failed", "orgID", ws.orgID, "year", year.Format("2006"), "error", err)
					continue
				}
				metrics.YearlySummaryWorkspaces.WithLabelValues("missed").Inc()
				slog.Warn("yearly summary: the send window closed on a year no pass could finish; recorded missed, never sent late",
					"orgID", ws.orgID, "year", year.Format("2006"), "due", due.Format(time.RFC3339))
			}
			continue
		}
		claimed, err := j.db.ClaimYearlySummary(ctx, ws.orgID, year, now, now.Add(-yearlySummaryStaleClaim))
		if err != nil {
			failed++
			slog.Error("yearly summary: claim failed", "orgID", ws.orgID, "error", err)
			continue
		}
		if !claimed {
			continue
		}
		produced++
		if err := j.runWorkspace(ctx, ws, year, now); err != nil {
			failed++
			metrics.YearlySummaryWorkspaces.WithLabelValues("error").Inc()
			slog.Error("yearly summary: the year stays claimed and is tried again after the claim goes stale",
				"orgID", ws.orgID, "year", year.Format("2006"), "error", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d workspace years failed", failed)
	}
	return nil
}

// runWorkspace reads a claimed year, then sends it, records it quiet or december_only, or records Iris's refusal.
func (j *YearlySummaryJob) runWorkspace(ctx context.Context, ws yearlyWorkspace, year, now time.Time) error {
	built, err := j.build(ctx, ws.sites, year)
	if err != nil {
		return err
	}
	if built.decemberOnly {
		if err := j.db.FinishYearlySummary(ctx, ws.orgID, year, database.YearlySummaryDecemberOnly, 0, now); err != nil {
			return err
		}
		metrics.YearlySummaryWorkspaces.WithLabelValues("december_only").Inc()
		slog.Info("yearly summary: every visit fell in December, nothing sent (December's monthly summary has them)",
			"orgID", ws.orgID, "year", year.Format("2006"))
		return nil
	}
	payload := built.payload
	if payload == nil {
		if err := j.db.FinishYearlySummary(ctx, ws.orgID, year, database.YearlySummaryQuiet, 0, now); err != nil {
			return err
		}
		metrics.YearlySummaryWorkspaces.WithLabelValues("quiet").Inc()
		slog.Info("yearly summary: quiet year, nothing sent", "orgID", ws.orgID, "year", year.Format("2006"))
		return nil
	}
	status := database.YearlySummarySent
	if err := j.produce(ctx, ws.orgID, payload, messaging.ProduceOpts{DedupKey: summaryYearlyDedupKey(ws.orgID, year)}); err != nil {
		var apiErr *messaging.APIError
		if !errors.As(err, &apiErr) || !apiErr.Terminal() {
			return fmt.Errorf("produce: %w", err)
		}
		// Refused for good (dead-lettered by the chokepoint): retrying cannot fix it.
		status = database.YearlySummaryFailed
		slog.Error("yearly summary: Iris refused the year for good", "orgID", ws.orgID, "year", year.Format("2006"), "error", err)
	}
	if err := j.db.FinishYearlySummary(ctx, ws.orgID, year, status, len(payload.Sites), now); err != nil {
		return err
	}
	metrics.YearlySummaryWorkspaces.WithLabelValues(status).Inc()
	if status == database.YearlySummarySent {
		slog.Info("yearly summary: sent", "orgID", ws.orgID, "year", year.Format("2006"),
			"sites", len(payload.Sites), "moreSites", payload.MoreSites)
	}
	return nil
}

func (j *YearlySummaryJob) produce(ctx context.Context, orgID string, payload *notifications.SummaryYearlyPayload, opts messaging.ProduceOpts) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	link := payload.DashboardURL
	label := "view_dashboard"
	_, _, err = j.db.CreateAndFanoutEvent(ctx, orgID, notifications.SummaryYearly, raw, &link, &label, opts)
	return err
}

// yearlyBuild is what a workspace's year came to: an email, nothing to say (payload nil, decemberOnly false), or a
// year whose every visit fell in December (decemberOnly, payload nil).
type yearlyBuild struct {
	payload      *notifications.SummaryYearlyPayload
	decemberOnly bool
}

// build reads every site's year and assembles the email: the sites that had visits, most visitors first, at most
// YearlySummaryMaxSites. No site with a visit is a quiet year; visits in December alone are a december_only year.
func (j *YearlySummaryJob) build(ctx context.Context, sites []*database.Site, year time.Time) (yearlyBuild, error) {
	type measured struct {
		site *database.Site
		n    YearlySiteNumbers
	}
	var withVisits []measured
	allDecember := true
	for _, s := range sites {
		n, err := j.reader.YearlySiteNumbers(ctx, s, year)
		if err != nil {
			return yearlyBuild{}, fmt.Errorf("site %s: %w", s.ID, err)
		}
		if n.Visitors > 0 {
			withVisits = append(withVisits, measured{s, n})
			if !n.AllVisitsInDecember {
				allDecember = false
			}
		}
	}
	if len(withVisits) == 0 {
		return yearlyBuild{}, nil
	}
	if allDecember {
		return yearlyBuild{decemberOnly: true}, nil
	}
	sort.SliceStable(withVisits, func(a, b int) bool {
		if withVisits[a].n.Visitors != withVisits[b].n.Visitors {
			return withVisits[a].n.Visitors > withVisits[b].n.Visitors
		}
		return withVisits[a].site.Domain < withVisits[b].site.Domain
	})
	p := &notifications.SummaryYearlyPayload{
		YearStart: year.Format("2006-01-02"),
		YearEnd:   yearLastDay(year).Format("2006-01-02"),
		Sites:     []notifications.SummaryYearlySite{},
	}
	for i, m := range withVisits {
		if i == YearlySummaryMaxSites {
			p.MoreSites = len(withVisits) - YearlySummaryMaxSites
			break
		}
		site := notifications.SummaryYearlySite{
			SiteID:     m.site.ID,
			Domain:     m.site.Domain,
			URL:        j.siteYearURL(m.site.ID, year),
			Visitors:   m.n.Visitors,
			Pageviews:  m.n.Pageviews,
			TopPages:   []string{},
			TopSources: []notifications.SummaryYearlySource{},
		}
		for _, path := range m.n.TopPages {
			if len(site.TopPages) == yearlySummaryTopN {
				break
			}
			site.TopPages = append(site.TopPages, path)
		}
		site.TopSources = YearlySourcesFor(m.n.TopSources)
		if m.n.FirstDay != nil {
			d := m.n.FirstDay.Format("2006-01-02")
			site.FirstDay = &d
		}
		if m.n.BusiestMonth != nil {
			site.BusiestMonth = &notifications.SummaryYearlyBusiest{
				Month:    m.n.BusiestMonth.Month.Format("2006-01-02"),
				Visitors: m.n.BusiestMonth.Visitors,
			}
		}
		p.Sites = append(p.Sites, site)
	}
	p.DashboardURL = j.cfg.FrontendURL + "/sites"
	if len(p.Sites) == 1 && p.MoreSites == 0 {
		p.DashboardURL = p.Sites[0].URL
	}
	return yearlyBuild{payload: p}, nil
}

// siteYearURL is the site's dashboard showing exactly that year (the dashboard reads the dates in the site's own
// timezone, as the email's numbers were).
func (j *YearlySummaryJob) siteYearURL(siteID string, year time.Time) string {
	q := url.Values{}
	q.Set("period", "custom")
	q.Set("start", year.Format("2006-01-02"))
	q.Set("end", yearLastDay(year).Format("2006-01-02"))
	return j.cfg.FrontendURL + "/sites/" + url.PathEscape(siteID) + "?" + q.Encode()
}

// YearlySourcesFor turns a site's stored referrer rows (most visitors first) into the email's sources. It is
// WeeklySourcesFor over the same rows, so the emails name and group a source one way, as the dashboard's Sources card
// does: rows that read the same become one source with their visitors added, most visitors first, at most three.
func YearlySourcesFor(rows []YearlySource) []notifications.SummaryYearlySource {
	stored := make([]WeeklySource, len(rows))
	for i, r := range rows {
		stored[i] = WeeklySource(r)
	}
	merged := WeeklySourcesFor(stored)
	out := make([]notifications.SummaryYearlySource, len(merged))
	for i, s := range merged {
		out[i] = notifications.SummaryYearlySource(s)
	}
	return out
}

// YearlyPreview is what a workspace's year would send, read now: the payload, or nil for a quiet year or a
// december_only one. BetaOn is whether the yearly-summary beta is on for the workspace, which the pass asks and a
// preview does not.
type YearlyPreview struct {
	OrganizationID string                              `json:"organization_id"`
	Year           string                              `json:"year"`
	Slot           string                              `json:"slot"`
	Due            string                              `json:"due"`
	BetaOn         bool                                `json:"beta_on"`
	Sites          int                                 `json:"sites"`
	DecemberOnly   bool                                `json:"december_only"`
	Payload        *notifications.SummaryYearlyPayload `json:"payload"`
}

// Preview reads a workspace's year without claiming or sending anything. A zero year means the last whole year: the
// one its most recent slot summarises.
func (j *YearlySummaryJob) Preview(ctx context.Context, orgID string, year time.Time) (*YearlyPreview, error) {
	ws, err := j.workspace(ctx, orgID)
	if err != nil {
		return nil, err
	}
	loc := database.SiteLocation(ws.sites[0])
	slot, last := YearlySlot(j.now(), loc)
	if year.IsZero() {
		year = last
	} else {
		slot = time.Date(year.Year()+1, time.January, 1, yearlySummarySendHour, 0, 0, 0, loc)
	}
	built, err := j.build(ctx, ws.sites, year)
	if err != nil {
		return nil, err
	}
	return &YearlyPreview{
		OrganizationID: orgID,
		Year:           year.Format("2006-01-02"),
		Slot:           slot.Format(time.RFC3339),
		Due:            yearlyDue(slot, year, ws.sites).Format(time.RFC3339),
		BetaOn:         j.flags.Enabled(features.YearlySummary, features.Subject{OrganizationID: orgID}),
		Sites:          len(ws.sites),
		DecemberOnly:   built.decemberOnly,
		Payload:        built.payload,
	}, nil
}

// SendTest sends a workspace's year to ONE member now, through the same type, payload and path as the summary on
// 1 January, with its own dedup key (a test never stands in for the real year, and never blocks it). It claims and
// records nothing. It honours the kill switches like any send; it ignores the beta flag and the floor, which decide
// the yearly email's audience and start, not an operator's test.
func (j *YearlySummaryJob) SendTest(ctx context.Context, orgID, userID string, year time.Time) (*YearlyPreview, error) {
	if ok, engaged := features.MaySend(j.flags, features.YearlySummaryDisabled); !ok {
		return nil, fmt.Errorf("%w: %s", ErrYearlySummaryHeld, engaged)
	}
	// 🔴 A workspace's numbers go to its own members only, a test's included.
	members, err := j.db.CurrentOrgMembers(ctx, orgID, []string{userID})
	if err != nil {
		return nil, err
	}
	if len(members) != 1 {
		return nil, ErrYearlySummaryNotMember
	}
	pv, err := j.Preview(ctx, orgID, year)
	if err != nil {
		return nil, err
	}
	if pv.DecemberOnly {
		return pv, ErrYearlySummaryDecemberOnly
	}
	if pv.Payload == nil {
		return pv, ErrYearlySummaryQuiet
	}
	key := fmt.Sprintf("summary_yearly:test:%s:%s:%s:%d", orgID, pv.Year[:4], userID, j.now().UnixNano())
	if err := j.produce(ctx, orgID, pv.Payload, messaging.ProduceOpts{
		DedupKey:   key,
		Recipients: []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: userID}},
	}); err != nil {
		return nil, err
	}
	return pv, nil
}

// ErrYearlySummaryHeld is SendTest's answer while a kill switch is engaged or the rules have not loaded.
var ErrYearlySummaryHeld = errors.New("a kill switch is engaged or not yet known")

// ErrYearlySummaryNotMember is SendTest's answer for a recipient who is not a member of the workspace.
var ErrYearlySummaryNotMember = errors.New("the recipient is not a member of the workspace")

// ErrYearlySummaryQuiet is SendTest's answer for a year with no visits: there is nothing to send.
var ErrYearlySummaryQuiet = errors.New("no site had a visit that year")

// ErrYearlySummaryDecemberOnly is SendTest's answer for a year whose every visit fell in December: the job sends
// nothing for it, so neither does a test.
var ErrYearlySummaryDecemberOnly = errors.New("every visit that year fell in December: the yearly summary sends nothing for it")

// ErrYearlySummaryNoSites is the answer for a workspace with no site the yearly summary reports on.
var ErrYearlySummaryNoSites = errors.New("the workspace has no site the yearly summary reports on")

func (j *YearlySummaryJob) workspace(ctx context.Context, orgID string) (yearlyWorkspace, error) {
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return yearlyWorkspace{}, err
	}
	for _, ws := range groupYearlySites(sites) {
		if ws.orgID == orgID {
			return ws, nil
		}
	}
	return yearlyWorkspace{}, ErrYearlySummaryNoSites
}
