// Package retentionnotice sends the notice before a site's oldest data is first deleted (round 23, D1 A and D2 A, ruled
// 28-11-2026; plan an internal note, "The data-deletion notice (R2)").
//
// Once a day the retention purge (internal/retention) deletes each site's visits and events older than its plan's
// period, with the per-day state behind every chart: deleted for good, a longer plan later brings nothing back. A site
// is told once, 30 days before the purge first removes its first counted day, by an email to every member who can export
// its data (analytics.export, in every built-in role by default), in Iris's `account` category, which nobody can switch
// off. After that first day the deletion goes on daily without email. A plan that ends, which shortens the period at
// once after its 30-day hold, is the plan-end emails' to tell (internal/jobs, plan_end_retention.go).
//
// The pass is level-triggered and keeps no state: it reads every live site, measures when the purge first deletes its
// data, and produces the notice for each site inside the 30 days, every pass, under one dedup key per site. The
// chokepoint stores a routed message once by that key and Iris sends it once, so a repeat costs one no-op insert.
package retentionnotice

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

const (
	lockName = "data-deletion-notice"
	// lockTTL outlasts passTimeout: the lock is not renewed.
	lockTTL     = 30 * time.Minute
	passTimeout = 25 * time.Minute
	// interval: hourly, as the inactive-workspace rule; a site's notice goes within the hour it is due.
	interval    = time.Hour
	initialWait = 3 * time.Minute
	// NoticeBefore is how long before the first deletion the notice goes (ruling D1 A).
	NoticeBefore = 30 * 24 * time.Hour
	// candidateSlack widens the cheap first-event filter by a day, so a site is never ruled out by the gap between
	// sites.first_event_at and its first counted pageview.
	candidateSlack = 24 * time.Hour
	// exportLinkLabel is the button's label key; the link is the site's Data settings, where the export is.
	exportLinkLabel = "export_data"
)

// InForceFrom is the notice's floor, the one every Pulse email type carries: a deletion that starts before it is never
// announced, so a first pass cannot send a back catalogue. The day the notice was built: no site had lost data to the
// purge then (measured 28-11-2026: every live site's watermark was older than its first event), and the first deletion
// is due 17-03-2027.
var InForceFrom = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

// Store is what the job reads and writes: database.Client in production.
type Store interface {
	ListDataDeletionNoticeSites(ctx context.Context) ([]database.DataDeletionNoticeSite, error)
	FirstCountedPageview(ctx context.Context, siteID string) (sql.NullTime, error)
	ListSiteMembersWithPermission(ctx context.Context, orgID, siteID, perm string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType,
		payload json.RawMessage, linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// Config is what the job needs besides the database. Flags is required: Start refuses to run without it.
type Config struct {
	// Flags carries the kill switches: the umbrella customer-email-disabled and the notice's own
	// data-deletion-notice-disabled. While either is engaged, or before the rules load, a pass only reads and logs.
	Flags features.Flags
}

// Job is the notice's pass. Construct with New; run with Start.
type Job struct {
	store Store
	lock  *distributed.Lock
	cfg   Config
	now   func() time.Time
}

// New builds a Job. lock may be nil in single-instance mode.
func New(store Store, lock *distributed.Lock, cfg Config) *Job {
	return &Job{store: store, lock: lock, cfg: cfg, now: time.Now}
}

// Start runs the loop until ctx is cancelled, and says so: a job that is silently off, or silently on, is this estate's
// recorded failure shape.
func Start(ctx context.Context, store Store, lock *distributed.Lock, cfg Config) *Job {
	if cfg.Flags == nil {
		panic("retentionnotice: Start needs the feature flags that carry " + features.DataDeletionNoticeDisabled)
	}
	j := New(store, lock, cfg)
	for _, outcome := range metrics.DataDeletionNoticeOutcomeNames {
		metrics.DataDeletionNoticeOutcomes.WithLabelValues(outcome).Add(0)
	}
	slog.Info("data-deletion notice started",
		"mode", "sends while "+features.DataDeletionNoticeDisabled+" and "+features.CustomerEmailDisabled+" are released; otherwise reads and logs",
		"notice_before", NoticeBefore.String(), "in_force_from", InForceFrom.Format(time.RFC3339), "interval", interval.String())
	go func() {
		select {
		case <-time.After(initialWait):
		case <-ctx.Done():
			return
		}
		j.tick(ctx)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				slog.Info("data-deletion notice stopped")
				return
			case <-ticker.C:
				j.tick(ctx)
			}
		}
	}()
	return j
}

func (j *Job) tick(ctx context.Context) {
	live, engaged := features.MaySend(j.cfg.Flags, features.DataDeletionNoticeDisabled)
	if !live {
		slog.Info("data-deletion notice: a kill switch is engaged or not yet known; this pass only reads", "switch", engaged)
	}
	run := func(c context.Context) {
		c, cancel := context.WithTimeout(c, passTimeout)
		defer cancel()
		if err := j.RunOnce(c, live); err != nil {
			slog.Error("data-deletion notice: pass finished with errors", "error", err)
		}
	}
	if j.lock == nil {
		run(ctx)
		return
	}
	ran, err := j.lock.RunExclusive(ctx, lockName, lockTTL, run)
	if err != nil {
		slog.Warn("data-deletion notice: lock error", "error", err)
		return
	}
	if !ran {
		slog.Debug("data-deletion notice pass skipped: other replica holds the lock")
	}
}

// RunOnce is one pass. live false only reads: every due site is logged with the notice it would get, and nothing is
// produced. A site whose read or produce fails is counted, logged and retried on the next pass; it never stops the rest.
func (j *Job) RunOnce(ctx context.Context, live bool) error {
	now := j.now().UTC()
	sites, err := j.store.ListDataDeletionNoticeSites(ctx)
	if err != nil {
		metrics.DataDeletionNoticeOutcomes.WithLabelValues("failed").Inc()
		return err
	}
	failed := 0
	for _, s := range sites {
		if !mayBeDue(s, now) {
			continue
		}
		first, err := j.store.FirstCountedPageview(ctx, s.SiteID)
		if err != nil {
			failed++
			metrics.DataDeletionNoticeOutcomes.WithLabelValues("failed").Inc()
			slog.Error("data-deletion notice: the first counted pageview could not be read", "site_id", s.SiteID, "error", err)
			continue
		}
		if !first.Valid {
			continue
		}
		n, due := Decide(first.Time, s.RetentionMonths, now)
		if !due {
			continue
		}
		if err := j.notify(ctx, s, n, live); err != nil {
			failed++
			metrics.DataDeletionNoticeOutcomes.WithLabelValues("failed").Inc()
			slog.Error("data-deletion notice: produce failed", "site_id", s.SiteID, "error", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("data-deletion notice: %d site(s) failed", failed)
	}
	metrics.DataDeletionNoticeLastSuccess.SetToCurrentTime()
	return nil
}

// mayBeDue is the cheap filter before the ClickHouse read: a site that keeps everything, or whose first event is too
// recent for its first counted day to reach the period within NoticeBefore, cannot be due.
func mayBeDue(s database.DataDeletionNoticeSite, now time.Time) bool {
	if s.RetentionMonths <= 0 {
		return false
	}
	return !s.FirstEventAt.Add(retentionSpan(s.RetentionMonths, now)).After(now.Add(NoticeBefore + candidateSlack))
}

// Notice is what a due site's email states: when the purge first deletes its data, the first counted day it removes,
// and the period.
type Notice struct {
	FirstDeletionAt time.Time
	Oldest          time.Time
	Months          int
}

// Decide says whether a site whose first counted pageview is at oldest, kept for months, is due its notice at now: the
// purge first deletes it at oldest plus the period (FirstDeletionAt), and the notice is due from NoticeBefore ahead of
// that until it happens. A deletion that has started, or that starts before InForceFrom, is never announced.
func Decide(oldest time.Time, months int, now time.Time) (Notice, bool) {
	if months <= 0 {
		return Notice{}, false
	}
	at := oldest.Add(retentionSpan(months, now))
	n := Notice{FirstDeletionAt: at, Oldest: oldest, Months: months}
	switch {
	case !at.After(now):
		return n, false
	case at.Before(InForceFrom):
		return n, false
	case at.Sub(now) > NoticeBefore:
		return n, false
	}
	return n, true
}

// retentionSpan is how long a period keeps data, in the purge's own arithmetic (database.EventsRetentionCutoff: the
// cutoff at t is t minus the span), so the day the notice states is the day the purge acts.
func retentionSpan(months int, now time.Time) time.Duration {
	return now.Sub(database.EventsRetentionCutoff(months, now))
}

// notify produces one site's notice to the members who can export its data, or logs it on a pass that only reads.
func (j *Job) notify(ctx context.Context, s database.DataDeletionNoticeSite, n Notice, live bool) error {
	loc := siteLocation(s.Timezone)
	payload := notifications.AccountDataDeletionNoticePayload{
		SiteID:          s.SiteID,
		Domain:          s.Domain,
		DeletesFrom:     n.FirstDeletionAt.In(loc).Format(time.DateOnly),
		OldestDay:       n.Oldest.In(loc).Format(time.DateOnly),
		RetentionMonths: n.Months,
	}
	if !live {
		metrics.DataDeletionNoticeOutcomes.WithLabelValues("would_notify").Inc()
		slog.Info("data-deletion notice: would notify", "site_id", s.SiteID, "org_id", s.OrganizationID,
			"deletes_from", payload.DeletesFrom, "oldest_day", payload.OldestDay, "months", payload.RetentionMonths)
		return nil
	}
	members, err := j.store.ListSiteMembersWithPermission(ctx, s.OrganizationID, s.SiteID, string(permissions.AnalyticsExport))
	if err != nil {
		return fmt.Errorf("list members who can export: %w", err)
	}
	if len(members) == 0 {
		metrics.DataDeletionNoticeOutcomes.WithLabelValues("no_recipient").Inc()
		slog.Warn("data-deletion notice: nobody can export this site's data; not notifying", "site_id", s.SiteID, "org_id", s.OrganizationID)
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	recipients := make([]messaging.Subject, 0, len(members))
	for _, id := range members {
		recipients = append(recipients, messaging.Subject{SubjectType: messaging.SubjectTypeUser, SubjectRef: id})
	}
	link := ExportLink(s.SiteID)
	label := exportLinkLabel
	siteID := s.SiteID
	if _, _, err := j.store.CreateAndFanoutEvent(ctx, s.OrganizationID, notifications.AccountDataDeletionNotice, body, &link, &label,
		messaging.ProduceOpts{DedupKey: DedupKey(s.SiteID), SiteID: &siteID, Recipients: recipients}); err != nil {
		return err
	}
	metrics.DataDeletionNoticeOutcomes.WithLabelValues("produced").Inc()
	return nil
}

// DedupKey keys a site's notice: once per site, ever.
func DedupKey(siteID string) string { return "account_data_deletion_notice:" + siteID }

// ExportLink is the button's destination: the site's Data settings, where the export is (the per-site settings entry
// routes ?tab=integrations there; ?tab=data is the Privacy page). Iris makes it absolute.
func ExportLink(siteID string) string { return "/sites/" + siteID + "/settings?tab=integrations" }

// siteLocation is the site's timezone, the calendar its dashboard shows the days in; UTC when it has none or it does
// not load.
func siteLocation(tz string) *time.Location {
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}
