package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// ─── The best-day and visitor-milestone emails (29-11-2026; plan an internal note
// plan.md, "Ask 17: engagement emails", E2 and E3; copy round 24, C24-2 A and C24-3 A with "only for visitors.") ──
//
// Every hour, for each site of a workspace in the site-moments beta, the job reads the days that CLOSED since it last
// looked (a day settles 50 hours after it ends, daystate.SettlingHorizon, so its count no longer moves) and tells the
// workspace's members (Iris fans the event out; anyone can switch Site activity off) about two moments of the site's
// own numbers:
//
//   - its best day yet (site_best_day): a closed day with more visitors than every earlier closed day of the site, at
//     least siteBestDayMinVisitors, after at least siteBestDayMinHistory closed days with visits; at most one email
//     every siteBestDayEvery per site, the newest record;
//   - a visitor milestone (site_visit_milestone): its visitors since its own tracking began passed 100, 1,000, 10,000,
//     100,000 or 1,000,000, counted as the dashboard counts a range (a visitor seen on several days once).
//
// Both are the site's own tracking (api.SiteMomentsReader): the days before the site existed and an import's days are
// left out, which is what the emails' "since Pulse started counting on" and "after its first visit on" say.
//
// 🔑 ONLY FRESH MOMENTS ARE NEWS. A moment is sent only when its day began on or after the SITE_MOMENTS_NOT_BEFORE floor
// and is within siteMomentFresh of the newest closed day; anything older is recorded without an email. So a site's
// first pass (the day it joins: the beta switched on, a new site, the job's first day) records every record day and
// mark already passed, and a week of downtime is caught up silently rather than as a stack of stale emails.
//
// 🔴 THE LEDGER (site_moments, migration 283) ADVANCES ONLY AFTER THE EMAILS. A pass produces first, then saves the
// row; a produce that fails for now leaves the row as it was and the next pass reads the same days again, while Iris's
// dedup keys (site_best_day:<site>:<day>, site_visit_milestone:<site>:<mark>) drop what was already produced. The
// highest mark only rises, so the retention purge lowering a site's total can never send a mark twice. An analytics
// reset deletes the row with the events it was counted from (database.analyticsDerivedTables): the site's next pass is
// a first pass, and a mark it passes again meets its dedup key at Iris (duplicate, nothing sent).
//
// Gates: the kill switches site-moments-disabled and the umbrella customer-email-disabled (fail closed, at the top of
// every tick and again by Dittofeed's delivery); the site-moments beta per workspace, asked before a site is read; the
// floor; the demo fence (ListWeeklySummarySites). No cap with the other moment emails (ruled 29-11-2026): a best day
// and a milestone on the same day are two emails.

const (
	siteMomentsInterval = time.Hour
	siteMomentsLockName = "site-moments"
	siteMomentsLockTTL  = 10 * time.Minute
	// siteMomentsSitesPerPass bounds the sites one pass reads; the rest wait for the next tick.
	siteMomentsSitesPerPass = 100
	// siteBestDayMinVisitors and siteBestDayMinHistory: a record day needs this many visitors, and this many closed days
	// with visits before it, or a new site's every early day would be a record.
	siteBestDayMinVisitors = 50
	siteBestDayMinHistory  = 60
	// siteBestDayEvery: at most one best-day email per site in this many days (C24-2 A).
	siteBestDayEvery = 7 * 24 * time.Hour
	// siteMomentFreshDays: a moment is news only when its day is one of the newest this many closed days.
	siteMomentFreshDays  = 7
	siteMomentsDayLayout = "2006-01-02"
)

// siteMilestoneMarks are the visitor milestones, lowest first (iris schema pulse.site_visit_milestone.v1).
var siteMilestoneMarks = []int64{100, 1000, 10000, 100000, 1000000}

// SiteMomentsReader reads a site's own figures (api.SiteMomentsReader). Days are civil dates at UTC midnight.
type SiteMomentsReader interface {
	// DayVisitors returns the visitors of each day first..last its own tracking covers, and its first such day ("" for
	// none). A day with no visitors has no entry.
	DayVisitors(ctx context.Context, site *database.Site, first, last time.Time) (map[string]int64, string, error)
	// VisitorsBetween returns the visitors first..last as one range read (each visitor once).
	VisitorsBetween(ctx context.Context, site *database.Site, first, last time.Time) (int64, error)
	// DaySources returns a day's stored referrer rows, most visitors first.
	DaySources(ctx context.Context, site *database.Site, day time.Time) ([]WeeklySource, error)
}

// siteMomentsStore is the database the job reads and writes.
type siteMomentsStore interface {
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	ListSiteMoments(ctx context.Context) (map[string]database.SiteMoments, error)
	SaveSiteMoments(ctx context.Context, m database.SiteMoments, now time.Time) error
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// SiteMomentsConfig is the job's configuration.
type SiteMomentsConfig struct {
	// NotBefore is SITE_MOMENTS_NOT_BEFORE: no moment of a day that began before it is ever sent.
	NotBefore time.Time
	// FrontendURL is the dashboard's origin (FRONTEND_URL), for the links in the emails.
	FrontendURL string
}

// SiteMomentsJob produces the best-day and visitor-milestone emails.
type SiteMomentsJob struct {
	db     siteMomentsStore
	reader SiteMomentsReader
	lock   *distributed.Lock
	flags  features.Flags
	cfg    SiteMomentsConfig
	now    func() time.Time
}

// NewSiteMomentsJob builds the job without starting it. Its flags are Off's until StartSiteMoments sets them: a tick of
// a job built here runs nothing, and no workspace is in the beta.
func NewSiteMomentsJob(db siteMomentsStore, reader SiteMomentsReader, lock *distributed.Lock, cfg SiteMomentsConfig, now func() time.Time) *SiteMomentsJob {
	cfg.FrontendURL = strings.TrimRight(cfg.FrontendURL, "/")
	return &SiteMomentsJob{db: db, reader: reader, lock: lock, flags: features.Off(), cfg: cfg, now: now}
}

// StartSiteMoments starts the job's loop, live, and returns. It is stopped at runtime by site-moments-disabled or the
// customer-email-disabled umbrella; while either is engaged, or before the rules have loaded, every tick is skipped.
func StartSiteMoments(ctx context.Context, j *SiteMomentsJob, flags features.Flags) {
	if flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("jobs: StartSiteMoments needs the feature flags that carry " + features.SiteMomentsDisabled)
	}
	j.flags = flags
	slog.Info("site moments started", "mode", "live", "kill_switch", features.SiteMomentsDisabled,
		"beta", features.SiteMoments, "not_before", j.cfg.NotBefore.Format(time.RFC3339),
		"interval", siteMomentsInterval.String())
	go j.run(ctx)
}

func (j *SiteMomentsJob) run(ctx context.Context) {
	if !j.flags.WaitReady(ctx) {
		return
	}
	j.tick(ctx)
	ticker := time.NewTicker(siteMomentsInterval)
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

// SetFlags gives a job built with NewSiteMomentsJob its flags without starting the loop (a test drives RunOnce).
func (j *SiteMomentsJob) SetFlags(flags features.Flags) { j.flags = flags }

// RunOnce runs one pass now, without the lock.
func (j *SiteMomentsJob) RunOnce(ctx context.Context) error { return j.runOnce(ctx) }

func (j *SiteMomentsJob) tick(ctx context.Context) {
	// * Stamped at the end of every tick, a skipped one included: the job is alive.
	defer metrics.SiteMomentsLastRun.SetToCurrentTime()
	if ok, engaged := features.MaySend(j.flags, features.SiteMomentsDisabled); !ok {
		slog.Info("site moments: tick skipped, a kill switch is engaged or not yet known", "switch", engaged)
		metrics.SiteMomentsTicks.WithLabelValues("skipped_disabled").Inc()
		return
	}
	failed := false
	ran, err := j.lock.RunExclusive(ctx, siteMomentsLockName, siteMomentsLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			failed = true
			slog.Error("site moments: pass finished with errors", "error", err)
		}
	})
	switch {
	case err != nil:
		slog.Warn("site moments: lock error", "error", err)
		metrics.SiteMomentsTicks.WithLabelValues("error").Inc()
	case failed:
		metrics.SiteMomentsTicks.WithLabelValues("error").Inc()
	case !ran:
		metrics.SiteMomentsTicks.WithLabelValues("lock_held").Inc()
	default:
		metrics.SiteMomentsTicks.WithLabelValues("ran").Inc()
	}
}

// NewestClosedDay is the newest site-local day whose figures no longer move at now: the latest day outside the
// settling horizon (daystate.IsSettling), as a civil date at UTC midnight.
func NewestClosedDay(now time.Time, loc *time.Location) time.Time {
	local := now.In(loc)
	d := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	for daystate.IsSettling(d, loc, now) {
		d = d.AddDate(0, 0, -1)
	}
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
}

func (j *SiteMomentsJob) runOnce(ctx context.Context) error {
	now := j.now()
	sites, err := j.db.ListWeeklySummarySites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	ledger, err := j.db.ListSiteMoments(ctx)
	if err != nil {
		return fmt.Errorf("read the ledger: %w", err)
	}
	read, failed := 0, 0
	for _, s := range sites {
		if s.OrganizationID == nil || *s.OrganizationID == "" {
			continue
		}
		if read >= siteMomentsSitesPerPass {
			break
		}
		if !j.flags.Enabled(features.SiteMoments, features.Subject{OrganizationID: *s.OrganizationID}) {
			continue // outside the beta: nothing read, no row
		}
		var row *database.SiteMoments
		if r, ok := ledger[s.ID]; ok {
			row = &r
		}
		closed := NewestClosedDay(now, database.SiteLocation(s))
		if row != nil && !row.CheckedThrough.Before(closed) {
			continue // no day closed since the last pass
		}
		read++
		if err := j.runSite(ctx, s, row, closed, now); err != nil {
			failed++
			metrics.SiteMomentsSites.WithLabelValues("error").Inc()
			slog.Error("site moments: the site's days are read again next pass", "siteID", s.ID, "error", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d sites failed", failed)
	}
	return nil
}

// siteBestDay is a record day found in a pass, with the record it beat.
type siteBestDay struct {
	day, previousDay   time.Time
	visitors, previous int64
}

// runSite reads the days of one site that closed since its ledger row (all of its history on a first pass), sends
// what is news, then saves the row.
func (j *SiteMomentsJob) runSite(ctx context.Context, s *database.Site, row *database.SiteMoments, closed, now time.Time) error {
	loc := database.SiteLocation(s)
	created := s.CreatedAt.In(loc)
	from := time.Date(created.Year(), created.Month(), created.Day(), 0, 0, 0, 0, time.UTC)
	if row != nil {
		from = row.CheckedThrough.AddDate(0, 0, 1)
	}
	if from.After(closed) {
		return nil // a site created after its newest closed day
	}
	days, own, err := j.reader.DayVisitors(ctx, s, from, closed)
	if err != nil {
		return fmt.Errorf("read days: %w", err)
	}
	next := database.SiteMoments{SiteID: s.ID}
	if row != nil {
		next = *row
	} else {
		if own == "" || len(days) == 0 {
			return nil // nothing counted yet: the first pass waits for the first visit
		}
		first, err := time.Parse(siteMomentsDayLayout, own)
		if err != nil {
			return fmt.Errorf("first day %q: %w", own, err)
		}
		next.FirstDay = first
	}

	// * The days in order: the record so far, and the newest fresh record day that beat it.
	fresh := closed.AddDate(0, 0, -(siteMomentFreshDays - 1))
	var best *siteBestDay
	for d := from; !d.After(closed); d = d.AddDate(0, 0, 1) {
		v := days[d.Format(siteMomentsDayLayout)]
		if v <= 0 {
			continue
		}
		if v > next.RecordVisitors && v >= siteBestDayMinVisitors && next.DaysWithVisits >= siteBestDayMinHistory &&
			next.RecordDay != nil && j.isNews(d, fresh, loc) {
			best = &siteBestDay{day: d, visitors: v, previous: next.RecordVisitors, previousDay: *next.RecordDay}
		}
		if v > next.RecordVisitors {
			day := d
			next.RecordVisitors, next.RecordDay = v, &day
		}
		next.DaysWithVisits++
	}

	// * The visitors so far, as the dashboard counts the range, and the highest mark it newly passed.
	total, err := j.reader.VisitorsBetween(ctx, s, next.FirstDay, closed)
	if err != nil {
		return fmt.Errorf("read the visitors so far: %w", err)
	}
	var mark int64
	for _, m := range siteMilestoneMarks {
		if m > next.HighestMark && m <= total {
			mark = m
		}
	}
	var milestoneOn *time.Time
	if mark > 0 {
		if on, ok := milestoneDay(days, from, closed, total, mark); ok && j.isNews(on, fresh, loc) {
			milestoneOn = &on
		}
		next.HighestMark = mark
	}
	next.VisitorsTotal, next.CheckedThrough = total, closed

	// * The emails first, the row after: a produce that fails for now leaves the row, and these days are read again.
	if best != nil {
		if next.BestDaySentOn != nil && best.day.Sub(*next.BestDaySentOn) < siteBestDayEvery {
			metrics.SiteMomentsEmails.WithLabelValues("best_day", "held_weekly").Inc()
			slog.Info("site moments: a record day within a week of the last best-day email, recorded without one",
				"siteID", s.ID, "day", best.day.Format(siteMomentsDayLayout))
		} else {
			sent, err := j.sendBestDay(ctx, s, next, *best)
			if err != nil {
				return err
			}
			if sent {
				day := best.day
				next.BestDaySentOn = &day
			}
		}
	}
	if milestoneOn != nil {
		if err := j.sendMilestone(ctx, s, next, mark, *milestoneOn); err != nil {
			return err
		}
	}
	if err := j.db.SaveSiteMoments(ctx, next, now); err != nil {
		return fmt.Errorf("save the ledger: %w", err)
	}
	metrics.SiteMomentsSites.WithLabelValues("read").Inc()
	return nil
}

// isNews reports whether a moment of day d may be sent: one of the newest siteMomentFreshDays closed days, and a day
// that began on or after the floor.
func (j *SiteMomentsJob) isNews(d, fresh time.Time, loc *time.Location) bool {
	if d.Before(fresh) {
		return false
	}
	start := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	return !start.Before(j.cfg.NotBefore)
}

// milestoneDay finds the day the visitors so far passed mark, walking back from closed with each day's visitors: the
// latest day before which the count was still under the mark. ok is false when the pass's days cannot place it (it
// was passed before from): such a mark is recorded without an email.
func milestoneDay(days map[string]int64, from, closed time.Time, total, mark int64) (time.Time, bool) {
	cum := total
	for d := closed; !d.Before(from); d = d.AddDate(0, 0, -1) {
		v := days[d.Format(siteMomentsDayLayout)]
		if cum-v < mark {
			return d, v > 0
		}
		cum -= v
	}
	return time.Time{}, false
}

// sendBestDay produces one site_best_day. sent is false when Iris refused it for good (the row still advances).
func (j *SiteMomentsJob) sendBestDay(ctx context.Context, s *database.Site, m database.SiteMoments, b siteBestDay) (bool, error) {
	day := b.day.Format(siteMomentsDayLayout)
	p := notifications.SiteBestDayPayload{
		SiteID:            s.ID,
		Domain:            s.Domain,
		Day:               day,
		Visitors:          b.visitors,
		PreviousRecord:    b.previous,
		PreviousRecordDay: b.previousDay.Format(siteMomentsDayLayout),
		FirstDay:          m.FirstDay.Format(siteMomentsDayLayout),
	}
	rows, err := j.reader.DaySources(ctx, s, b.day)
	if err != nil {
		return false, fmt.Errorf("read the day's sources: %w", err)
	}
	if srcs := WeeklySourcesFor(rows); len(srcs) > 0 && srcs[0].Visitors > 0 {
		label, n := srcs[0].Label, srcs[0].Visitors
		p.TopSource, p.TopSourceVisitors = &label, &n
	}
	link := j.cfg.FrontendURL + "/sites/" + url.PathEscape(s.ID) + "?" + url.Values{
		"period": {"custom"}, "start": {day}, "end": {day}}.Encode()
	return j.produce(ctx, s, notifications.SiteBestDay, p, link, "site_best_day:"+s.ID+":"+day, "best_day")
}

// sendMilestone produces one site_visit_milestone.
func (j *SiteMomentsJob) sendMilestone(ctx context.Context, s *database.Site, m database.SiteMoments, mark int64, on time.Time) error {
	p := notifications.SiteVisitMilestonePayload{
		SiteID:    s.ID,
		Domain:    s.Domain,
		Mark:      mark,
		ReachedOn: on.Format(siteMomentsDayLayout),
		FirstDay:  m.FirstDay.Format(siteMomentsDayLayout),
	}
	link := j.cfg.FrontendURL + "/sites/" + url.PathEscape(s.ID)
	_, err := j.produce(ctx, s, notifications.SiteVisitMilestone, p, link, fmt.Sprintf("site_visit_milestone:%s:%d", s.ID, mark), "milestone")
	return err
}

// produce hands one moment to Iris, fanned out to the site's workspace. A refusal for good is logged and counted and
// answers sent=false with no error, so the row still advances; any other failure is returned and the days are read
// again next pass.
func (j *SiteMomentsJob) produce(ctx context.Context, s *database.Site, typ notifications.NotificationType, payload any, link, key, moment string) (bool, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("marshal %s: %w", typ, err)
	}
	label := "view_dashboard"
	if _, _, err := j.db.CreateAndFanoutEvent(ctx, *s.OrganizationID, typ, raw, &link, &label, messaging.ProduceOpts{DedupKey: key}); err != nil {
		var apiErr *messaging.APIError
		if !errors.As(err, &apiErr) || !apiErr.Terminal() {
			return false, fmt.Errorf("produce %s: %w", typ, err)
		}
		metrics.SiteMomentsEmails.WithLabelValues(moment, "failed").Inc()
		slog.Error("site moments: Iris refused the email for good", "siteID", s.ID, "type", typ, "error", err)
		return false, nil
	}
	metrics.SiteMomentsEmails.WithLabelValues(moment, "sent").Inc()
	slog.Info("site moments: sent", "siteID", s.ID, "type", typ, "dedupKey", key)
	return true, nil
}
