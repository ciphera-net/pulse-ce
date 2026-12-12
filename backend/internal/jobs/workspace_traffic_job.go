//go:build !community

package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The workspace traffic pass (the segment facts G10 "size" and G7 "custom events in use"; migration 261; plan
// an internal note, "The last segment facts"): once a day, every live
// site's last 30 days through the dashboard's own reads, summed per workspace and kept in Postgres for the lifecycle
// feed, which reads only Postgres. The same pass reads from Iris which workspaces have members Pulse's email is not
// reaching (G12, iris#128). It sends nothing and rides the feed's kill switch: stopping the feed stops what only the
// feed reads.
const (
	// workspaceTrafficInterval is how often the pass asks which workspaces are due.
	workspaceTrafficInterval = time.Hour
	// workspaceTrafficEvery is how old a workspace's measurement (and Iris's reach answer) is when the next is due.
	workspaceTrafficEvery    = 24 * time.Hour
	workspaceTrafficLockName = "workspace-traffic"
	workspaceTrafficLockTTL  = 15 * time.Minute
	// workspaceTrafficDays is the window: each site's last 30 whole days in its own timezone.
	workspaceTrafficDays = 30
)

// SiteTraffic is one site's pageviews and custom events (every event name but a pageview) over a window.
type SiteTraffic struct {
	Pageviews    int64
	CustomEvents int64
}

// WorkspaceTrafficReader reads one site's last days through the dashboard's reads (api.SummaryReader.SiteTraffic).
type WorkspaceTrafficReader interface {
	SiteTraffic(ctx context.Context, site *database.Site, days int, now time.Time) (SiteTraffic, error)
}

// WorkspaceReachReader is Iris's reach read (iris.Client.UnreachableOrgs).
type WorkspaceReachReader interface {
	UnreachableOrgs(ctx context.Context, product string, days int) ([]iris.UnreachableOrg, error)
}

// workspaceTrafficStore is what the pass reads and writes. ListWeeklySummarySites is the live, non-demo sites of the
// workspaces that exist, ordered by workspace: the weekly summary's own definition of a site to read.
type workspaceTrafficStore interface {
	ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error)
	WorkspaceTrafficMeasured(ctx context.Context) (map[string]time.Time, error)
	RecordWorkspaceTraffic(ctx context.Context, orgID string, pageviews, customEvents int64, measuredAt time.Time) error
	WorkspaceReachMeasuredAt(ctx context.Context) (*time.Time, error)
	RecordWorkspaceReach(ctx context.Context, unreachable map[string]int, measuredAt time.Time) error
}

// WorkspaceTrafficJob measures every workspace's last 30 days once a day.
type WorkspaceTrafficJob struct {
	store  workspaceTrafficStore
	reader WorkspaceTrafficReader
	// reach is nil where Iris is not configured: the reach fact then stays null.
	reach WorkspaceReachReader
	lock  *distributed.Lock
	flags features.Flags
	now   func() time.Time
}

// StartWorkspaceTraffic launches the pass: once when the kill switches have loaded, then every hour (a workspace is
// measured only when its own measurement is a day old, so a restart neither skips nor repeats a day). A nil reader
// (no report service) starts nothing: the facts then stay null, which is what an unmeasured fact is.
func StartWorkspaceTraffic(ctx context.Context, db *database.Client, reader WorkspaceTrafficReader, reach WorkspaceReachReader, lock *distributed.Lock, flags features.Flags) *WorkspaceTrafficJob {
	if reader == nil || flags == nil {
		slog.Warn("workspace traffic pass NOT started: no reader or no feature flags; the size and custom-events facts stay null")
		return nil
	}
	j := &WorkspaceTrafficJob{store: db, reader: reader, reach: reach, lock: lock, flags: flags, now: time.Now}
	go func() {
		if !flags.WaitReady(ctx) {
			return
		}
		j.tick(ctx)
		ticker := time.NewTicker(workspaceTrafficInterval)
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

func (j *WorkspaceTrafficJob) tick(ctx context.Context) {
	if j.flags.Disabled(features.LifecycleFeedDisabled, features.FailClosed) {
		return
	}
	if _, err := j.lock.RunExclusive(ctx, workspaceTrafficLockName, workspaceTrafficLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			slog.Error("workspace traffic pass finished with errors", "error", err)
		}
	}); err != nil {
		slog.Warn("workspace traffic pass: lock error", "error", err)
	}
}

// runOnce measures every workspace whose own measurement is a day old, or that has none, then Iris's reach answer
// when that is a day old. 🔑 A workspace is written only when every one of its sites was read: a partial sum would put
// a big workspace in a smaller band. A workspace this pass could not measure keeps its last measurement and is due
// again at the next hourly tick, not a day later, so one failed read never lets its fact go null.
func (j *WorkspaceTrafficJob) runOnce(ctx context.Context) error {
	now := j.now().UTC()
	measured, err := j.store.WorkspaceTrafficMeasured(ctx)
	if err != nil {
		return fmt.Errorf("read the last measurements: %w", err)
	}
	sites, err := j.store.ListWeeklySummarySites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}
	var order []string
	byOrg := map[string][]*database.Site{}
	for _, s := range sites {
		if s == nil || s.OrganizationID == nil || *s.OrganizationID == "" {
			continue
		}
		org := *s.OrganizationID
		if at, ok := measured[org]; ok && now.Sub(at) < workspaceTrafficEvery {
			continue
		}
		if _, seen := byOrg[org]; !seen {
			order = append(order, org)
		}
		byOrg[org] = append(byOrg[org], s)
	}

	recorded, failed := 0, 0
	for _, org := range order {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped after %d of %d workspaces: %w", recorded+failed, len(order), err)
		}
		var sum SiteTraffic
		ok := true
		for _, s := range byOrg[org] {
			t, err := j.reader.SiteTraffic(ctx, s, workspaceTrafficDays, now)
			if err != nil {
				metrics.WorkspaceTrafficSiteReads.WithLabelValues("error").Inc()
				slog.Warn("workspace traffic pass: a site's read failed; its workspace keeps its last measurement",
					"organizationID", org, "siteID", s.ID, "error", err)
				ok = false
				break
			}
			metrics.WorkspaceTrafficSiteReads.WithLabelValues("ok").Inc()
			sum.Pageviews += t.Pageviews
			sum.CustomEvents += t.CustomEvents
		}
		if !ok {
			failed++
			continue
		}
		if err := j.store.RecordWorkspaceTraffic(ctx, org, sum.Pageviews, sum.CustomEvents, now); err != nil {
			slog.Error("workspace traffic pass: could not record a workspace", "organizationID", org, "error", err)
			failed++
			continue
		}
		recorded++
	}
	reached, reachErr := j.measureReach(ctx, now)
	if len(order) > 0 || reached || reachErr != nil {
		slog.Info("workspace traffic pass complete", "due", len(order), "recorded", recorded, "failed", failed,
			"reach_stored", reached, "reach_error", reachErr != nil)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d due workspaces not measured", failed, len(order))
	}
	return reachErr
}

// workspaceReachProduct is the product Pulse produces to Iris under (database.CreateAndFanoutEvent's "pulse").
const workspaceReachProduct = "pulse"

// measureReach asks Iris, once a day, which workspaces have members Pulse's email is not reaching over the same 30
// days, and stores the answer for every workspace (0 for the rest); it reports whether it stored one. A failed read
// stores nothing and is asked again at the next hourly tick: the fact keeps the last answer until that is two days
// old, never a guessed zero. Its due-ness is its own (the newest answer's age), apart from the workspaces' traffic.
func (j *WorkspaceTrafficJob) measureReach(ctx context.Context, now time.Time) (bool, error) {
	if j.reach == nil {
		return false, nil
	}
	last, err := j.store.WorkspaceReachMeasuredAt(ctx)
	if err != nil {
		metrics.WorkspaceReachReads.WithLabelValues("error").Inc()
		return false, fmt.Errorf("read the last reach answer: %w", err)
	}
	if last != nil && now.Sub(*last) < workspaceTrafficEvery {
		return false, nil
	}
	orgs, err := j.reach.UnreachableOrgs(ctx, workspaceReachProduct, workspaceTrafficDays)
	if err != nil {
		metrics.WorkspaceReachReads.WithLabelValues("error").Inc()
		return false, fmt.Errorf("read reach from Iris: %w", err)
	}
	unreachable := make(map[string]int, len(orgs))
	for _, o := range orgs {
		unreachable[o.OrgID] = o.Members
	}
	if err := j.store.RecordWorkspaceReach(ctx, unreachable, now); err != nil {
		metrics.WorkspaceReachReads.WithLabelValues("error").Inc()
		return false, fmt.Errorf("record reach: %w", err)
	}
	metrics.WorkspaceReachReads.WithLabelValues("ok").Inc()
	return true, nil
}
