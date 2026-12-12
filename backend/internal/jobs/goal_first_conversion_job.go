package jobs

import (
	"context"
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
)

// The first-conversion sweep (copy round 9, N5; iris type site_goal_first_conversion; migration 262; plan
// an internal note, "Copy round 9: the build"). Every few minutes it reads
// each watched goal's events since its cursor through the dashboard's own goals read, and the first time one counts a
// conversion it records the site-local day and emails the workspace. Level-triggered from the cursor: a pass that
// failed, a kill switch engaged or a pod restart only delays it, and a backlog drains a week of events per pass.
const (
	goalFirstConversionInterval = 10 * time.Minute
	goalFirstConversionLockName = "goal-first-conversion"
	goalFirstConversionLockTTL  = 10 * time.Minute
	// goalFirstConversionMargin is how far behind now a window ends, so an event still on its way into ClickHouse is
	// read by the next pass rather than skipped by this one.
	goalFirstConversionMargin = 2 * time.Minute
	// goalFirstConversionMaxWindow is the most of one goal's events a pass reads.
	goalFirstConversionMaxWindow = 7 * 24 * time.Hour
	// goalFirstConversionGoalsPerPass bounds one pass's reads.
	goalFirstConversionGoalsPerPass = 200
)

// GoalConversionReader counts a goal's conversions on a site in [start, end) (api.SummaryReader.GoalConversions).
type GoalConversionReader interface {
	GoalConversions(ctx context.Context, site *database.Site, eventName string, start, end time.Time) (int64, error)
}

// goalFirstConversionStore is what the sweep uses of *database.Client.
type goalFirstConversionStore interface {
	ListGoalsAwaitingFirstConversion(ctx context.Context, limit int) ([]database.GoalAwaitingFirstConversion, error)
	GetSiteByID(ctx context.Context, id string) (*database.Site, error)
	AdvanceGoalFirstConversionCheck(ctx context.Context, goalID string, from, to time.Time) (bool, error)
	RecordGoalFirstConversion(ctx context.Context, goalID, eventName string, from, to time.Time, day string) (bool, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// GoalFirstConversionJob is the sweep.
type GoalFirstConversionJob struct {
	store  goalFirstConversionStore
	reader GoalConversionReader
	lock   *distributed.Lock
	flags  features.Flags
	now    func() time.Time
}

// StartGoalFirstConversion launches the sweep: once when the kill switches have loaded, then every interval. A nil
// reader (no report service) starts nothing: no goal is watched, which delays every first-conversion email, never sends
// a wrong one.
func StartGoalFirstConversion(ctx context.Context, db *database.Client, reader GoalConversionReader, lock *distributed.Lock, flags features.Flags) *GoalFirstConversionJob {
	if reader == nil || flags == nil {
		slog.Warn("goal first-conversion sweep NOT started: no reader or no feature flags")
		return nil
	}
	j := &GoalFirstConversionJob{store: db, reader: reader, lock: lock, flags: flags, now: time.Now}
	go func() {
		if !flags.WaitReady(ctx) {
			return
		}
		j.tick(ctx)
		ticker := time.NewTicker(goalFirstConversionInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				j.tick(ctx)
			}
		}
	}()
	return j
}

func (j *GoalFirstConversionJob) tick(ctx context.Context) {
	if ok, engaged := features.MaySend(j.flags, features.GoalFirstConversionDisabled); !ok {
		slog.Debug("goal first-conversion sweep skipped: a kill switch is engaged", "switch", engaged)
		return
	}
	if _, err := j.lock.RunExclusive(ctx, goalFirstConversionLockName, goalFirstConversionLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			slog.Error("goal first-conversion sweep finished with errors", "error", err)
		}
	}); err != nil {
		slog.Warn("goal first-conversion sweep: lock error", "error", err)
	}
}

// runOnce reads every watched goal's next window once. A goal whose read failed keeps its cursor and is read again
// next pass; one whose site cannot be loaded is skipped the same way.
func (j *GoalFirstConversionJob) runOnce(ctx context.Context) error {
	now := j.now().UTC()
	goals, err := j.store.ListGoalsAwaitingFirstConversion(ctx, goalFirstConversionGoalsPerPass)
	if err != nil {
		return fmt.Errorf("list watched goals: %w", err)
	}
	sites := map[string]*database.Site{}
	failed := 0
	for _, g := range goals {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped: %w", err)
		}
		from := g.CheckedUntil.UTC()
		to := now.Add(-goalFirstConversionMargin)
		if to.Sub(from) > goalFirstConversionMaxWindow {
			to = from.Add(goalFirstConversionMaxWindow)
		}
		if !to.After(from) {
			continue // created a moment ago: its first window is not due yet
		}
		site, ok := sites[g.SiteID]
		if !ok {
			site, err = j.store.GetSiteByID(ctx, g.SiteID)
			if err != nil || site == nil {
				site = nil
				slog.Warn("goal first-conversion sweep: site not loaded; read again next pass", "siteID", g.SiteID, "error", err)
			}
			sites[g.SiteID] = site
		}
		if site == nil {
			metrics.GoalFirstConversionChecks.WithLabelValues("error").Inc()
			failed++
			continue
		}
		if err := j.check(ctx, site, g, from, to); err != nil {
			metrics.GoalFirstConversionChecks.WithLabelValues("error").Inc()
			slog.Warn("goal first-conversion sweep: a goal's read failed; read again next pass", "goalID", g.GoalID,
				"siteID", g.SiteID, "error", err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d watched goals not read", failed, len(goals))
	}
	return nil
}

// check reads one goal's window and acts on it: no conversion moves the cursor on, a conversion is recorded with its
// day and emailed.
func (j *GoalFirstConversionJob) check(ctx context.Context, site *database.Site, g database.GoalAwaitingFirstConversion, from, to time.Time) error {
	n, err := j.reader.GoalConversions(ctx, site, g.EventName, from, to)
	if err != nil {
		return err
	}
	day := ""
	if n > 0 {
		if day, err = j.firstDay(ctx, site, g.EventName, from, to); err != nil {
			return err
		}
	}
	if day == "" {
		if _, err := j.store.AdvanceGoalFirstConversionCheck(ctx, g.GoalID, from, to); err != nil {
			return err
		}
		metrics.GoalFirstConversionChecks.WithLabelValues("none").Inc()
		return nil
	}
	recorded, err := j.store.RecordGoalFirstConversion(ctx, g.GoalID, g.EventName, from, to, day)
	if err != nil {
		return err
	}
	if !recorded {
		metrics.GoalFirstConversionChecks.WithLabelValues("replaced").Inc()
		return nil // the goal changed under the read (re-pointed or recorded elsewhere): its next read decides
	}
	metrics.GoalFirstConversionChecks.WithLabelValues("converted").Inc()
	produceGoalFirstConversion(ctx, j.store, site, g, day)
	return nil
}

// firstDay is the site-local day of the window's first conversion: the window itself when it lies in one day, else
// the first of its day slices that counts one. "" when no slice does (a conversion hidden between the two reads, a
// conviction say), which reads as no conversion.
func (j *GoalFirstConversionJob) firstDay(ctx context.Context, site *database.Site, eventName string, from, to time.Time) (string, error) {
	loc := database.SiteLocation(site)
	for start := from; start.Before(to); {
		local := start.In(loc)
		next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
		end := to
		if next.Before(to) {
			end = next
		}
		if start.Equal(from) && end.Equal(to) {
			return local.Format(time.DateOnly), nil // one day: the whole window's count already said yes
		}
		n, err := j.reader.GoalConversions(ctx, site, eventName, start, end)
		if err != nil {
			return "", err
		}
		if n > 0 {
			return local.Format(time.DateOnly), nil
		}
		start = end
	}
	return "", nil
}

// produceGoalFirstConversion emails the workspace (the site's team, Iris's fan-out) once per goal. Best-effort: the
// conversion is recorded, and a failed produce is spooled by the chokepoint.
func produceGoalFirstConversion(ctx context.Context, db goalFirstConversionStore, site *database.Site, g database.GoalAwaitingFirstConversion, day string) {
	payload, err := json.Marshal(notifications.SiteGoalFirstConversionPayload{
		SiteID:      site.ID,
		Domain:      site.Domain,
		GoalID:      g.GoalID,
		GoalName:    g.Name,
		ConvertedOn: day,
	})
	if err != nil {
		slog.Error("failed to marshal the goal first-conversion notification", "error", err, "goalID", g.GoalID)
		return
	}
	linkURL, linkLabel := "/sites/"+site.ID+"/settings?tab=goals", "view_goals"
	siteID := site.ID
	if _, _, err := db.CreateAndFanoutEvent(ctx, g.OrganizationID, notifications.SiteGoalFirstConversion, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: "site_goal_first_conversion:" + g.GoalID, SiteID: &siteID}); err != nil {
		slog.Error("failed to announce a goal's first conversion", "error", err, "goalID", g.GoalID)
	}
}
