// Package rejectedevents tells a CUSTOMER that some of their events were not
// counted, and which of three things to fix. It is the notification leg of the
// same fact GET /sites/:id/ingest-health serves on demand.
//
// Design + rulings: an internal note §11b,
// §13 Q4. Registry: iris migration 028, type `site_events_rejected`.
//
// ══════════════════════════════════════════════════════════════════════════
// ONE DEFINITION, TWO SURFACES — AND THE JOB USES THE ENDPOINT'S, NOT ITS OWN
// ══════════════════════════════════════════════════════════════════════════
// The tab and the card must never disagree: a card saying "your events were
// rejected" beside a tab saying nothing was is the intent-vs-deployment trap
// this estate paid for once in `script_features`. So the decision of WHICH
// causes apply is made in exactly one place, ingestdrops.CustomerCauses, over
// exactly one query, database.GetSiteIngestDrops — the same call the customer
// endpoint makes, with the same seven site-local days.
//
// The fleet query here is a NARROWING step only: one cheap 8-day UTC sweep to
// find candidates, then the precise per-site call decides. A superset can add a
// candidate the precise check rejects; it can never hide one.
//
// ══════════════════════════════════════════════════════════════════════════
// WHAT IT PRODUCES, AND WHY EXACTLY ONCE
// ══════════════════════════════════════════════════════════════════════════
// `site_events_rejected`, once per EPISODE — a run of alarming rejections,
// recorded in site_rejection_episodes (migration 184). The dedup key carries
// the episode's start:
//
//	events_rejected:<site_id>:<episode_started_at_unix>
//
// Iris's UNIQUE INDEX on (product, dedup_key) is the guarantee; the distributed
// lock here is a mutex against overlap, not a scheduler.
//
// ⚠️ THE EPISODE'S START IS AN OBSERVATION, NOT AN EVENT. Unlike an install
// silence — whose start is the real instant of the last event — a rejection is
// a fact about a rolling seven-day window, and the earliest alarming day inside
// it moves as the window rolls. `started_at` is therefore when a pass first saw
// the condition, and it is immutable. It must never be rendered as "rejecting
// since": the payload carries causes, never a duration.
//
// ⚠️ THERE IS NO RECOVERY LEG, deliberately. The install watcher ships as a
// pair because silence is a state a site sits in until something changes; a
// rejection clears itself as the window rolls, with nothing to announce. If a
// "counted again" message is ever wanted it is a NEW type key and a new
// migration — never a widening of this one. Recorded as an open question in the
// design doc rather than settled in code.
//
// Rollout is enable-in-shadow, read the log, then flip, with a NotBefore floor
// on the episode's start — the shape internal/installsilent used on 14-09.
package rejectedevents

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

const (
	lockName = "rejected-events-notify"
	lockTTL  = 5 * time.Minute
	// Hourly, like the install watcher and the lifecycle nudge. The window this
	// reports on is seven days wide, so the cadence is not about resolution —
	// it is about opening the episode within an hour of the condition starting,
	// so the card arrives while the customer still remembers deploying.
	interval = time.Hour
	// initialWait lets the pod settle before the first pass.
	initialWait = 90 * time.Second
	// windowDays is the customer-facing window, and it MUST equal the endpoint's
	// ingestHealthWindowDays. A test pins the two together, because the tab and
	// the card disagreeing is the one failure this job can cause that nobody
	// would notice.
	windowDays = 7
)

// Config is everything about WHETHER anything is sent.
type Config struct {
	// Flags carries the kill switches (Unleash): the umbrella customer-email-disabled and this
	// job's own, features.RejectedEventsNotifyDisabled. Every tick asks them first and skips itself while either is
	// engaged or the rules have not loaded. Required: Start refuses to run without it.
	Flags features.Flags
	// Live sends. False = shadow: episodes are recorded, every decision is
	// logged and counted, nothing is produced.
	Live bool
	// NotBefore: episodes STARTED before this instant are never announced.
	// Required in live mode — main.go refuses to start the job without it.
	NotBefore time.Time
}

type Job struct {
	db   *database.Client
	lock *distributed.Lock
	cfg  Config
	now  func() time.Time
}

func New(db *database.Client, lock *distributed.Lock, cfg Config) *Job {
	return &Job{db: db, lock: lock, cfg: cfg, now: time.Now}
}

// Start runs the loop until ctx is cancelled. Both modes log the whole
// configuration loudly — a feature that is silently off is this estate's
// recorded failure shape.
func Start(ctx context.Context, db *database.Client, lock *distributed.Lock, cfg Config) *Job {
	if cfg.Flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("rejectedevents: Start needs the feature flags that carry " + features.RejectedEventsNotifyDisabled)
	}
	j := New(db, lock, cfg)
	mode := "SHADOW — recording episodes and logging decisions, producing nothing"
	if cfg.Live {
		mode = "LIVE — producing real notifications"
	}
	slog.Info("rejected-events notifier started",
		"mode", mode,
		"window_days", windowDays,
		"causes", ingestdrops.AlarmingReasonSlugs(),
		"not_before", cfg.NotBefore.Format(time.RFC3339),
		"interval", interval.String())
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
				slog.Info("rejected-events notifier stopped")
				return
			case <-ticker.C:
				j.tick(ctx)
			}
		}
	}()
	return j
}

func (j *Job) tick(ctx context.Context) {
	if ok, engaged := features.MaySend(j.cfg.Flags, features.RejectedEventsNotifyDisabled); !ok {
		slog.Info("rejected-events notifier: pass skipped, a kill switch is engaged or not yet known", "switch", engaged)
		// * Alive and deliberately idle: the heartbeat advances, so its stale alert does not page for
		// * a switch engaged on purpose (pulse_feature_kill_switch_engaged says which one is).
		metrics.RejectedEventsLastSuccess.SetToCurrentTime()
		return
	}
	run := func(c context.Context) {
		if err := j.RunOnce(c); err != nil {
			slog.Error("rejected-events notifier: pass finished with errors", "error", err)
		}
	}
	if j.lock == nil {
		run(ctx)
		return
	}
	ran, err := j.lock.RunExclusive(ctx, lockName, lockTTL, run)
	if err != nil {
		slog.Warn("rejected-events notifier: lock error", "error", err)
		return
	}
	if !ran {
		slog.Debug("rejected-events tick skipped: other replica holds the lock")
	}
}

// RunOnce is one pass: close what has cleared, then open what is new.
//
// The order matters for a site that cleared and re-offended between passes: its
// old episode closes before a new one opens, so the two never share a key and
// the second run of trouble is announced as its own.
func (j *Job) RunOnce(ctx context.Context) error {
	var failed, closed, opened int

	// ── 1. Close: every open episode whose site now has no alarming causes ──
	//
	// Level-triggered. The close is decided by RE-READING the world, never by
	// remembering a transition, so a pass that dies mid-way leaves work the
	// next pass still finishes. (ReconcileUptimeIncidents is the precedent.)
	open, err := j.db.ListOpenRejectionEpisodes(ctx)
	if err != nil {
		return fmt.Errorf("list open episodes: %w", err)
	}
	for _, p := range open {
		causes, err := j.causesFor(ctx, p.Site)
		if err != nil {
			metrics.RejectedEventsDecisions.WithLabelValues("error").Inc()
			slog.Error("rejected-events: could not re-read causes", "siteID", p.Site.ID, "error", err)
			failed++
			continue
		}
		if len(causes) > 0 {
			continue // still in trouble; the episode stays open and stays announced once
		}
		ep, err := j.db.CloseRejectionEpisode(ctx, p.Site.ID)
		if err != nil {
			metrics.RejectedEventsDecisions.WithLabelValues("error").Inc()
			slog.Error("rejected-events: could not close episode", "siteID", p.Site.ID, "error", err)
			failed++
			continue
		}
		if ep == nil {
			continue // a concurrent pass closed it first
		}
		closed++
		metrics.RejectedEventsDecisions.WithLabelValues("cleared").Inc()
		slog.Info("rejected-events: episode cleared",
			"siteID", p.Site.ID, "wasCauses", ep.Causes)
	}

	// ── 2. Open: candidates from the fleet sweep, confirmed one at a time ────
	candidates, err := j.db.ListSitesWithRecentAlarmingDrops(ctx, ingestdrops.AlarmingReasonSlugs())
	if err != nil {
		return fmt.Errorf("list candidates: %w", err)
	}
	for _, site := range candidates {
		causes, err := j.causesFor(ctx, site)
		if err != nil {
			metrics.RejectedEventsDecisions.WithLabelValues("error").Inc()
			slog.Error("rejected-events: could not read causes", "siteID", site.ID, "error", err)
			failed++
			continue
		}
		if len(causes) == 0 {
			// The cheap sweep's window is wider than the real one; this is the
			// precise check doing its job, not a fault.
			continue
		}
		ep, err := j.db.OpenRejectionEpisode(ctx, site.ID, causes)
		if err != nil {
			metrics.RejectedEventsDecisions.WithLabelValues("error").Inc()
			slog.Error("rejected-events: could not open episode", "siteID", site.ID, "error", err)
			failed++
			continue
		}
		opened++
		switch j.decide(ep) {
		case decisionShadow:
			metrics.RejectedEventsDecisions.WithLabelValues("shadow").Inc()
			slog.Info("rejected-events SHADOW: would notify rejected",
				"siteID", ep.SiteID, "causes", ep.Causes,
				"dedupKey", dedupKey(ep.SiteID, ep.StartedAt))
		case decisionBeforeFloor:
			metrics.RejectedEventsDecisions.WithLabelValues("before_floor").Inc()
		case decisionProduce:
			if err := j.produce(ctx, ep, site.Domain); err != nil {
				metrics.RejectedEventsDecisions.WithLabelValues("error").Inc()
				slog.Error("rejected-events: could not produce", "siteID", ep.SiteID, "error", err)
				failed++
				continue
			}
			metrics.RejectedEventsDecisions.WithLabelValues("produced").Inc()
		}
	}

	if closed+opened > 0 {
		slog.Info("rejected-events pass complete",
			"candidates", len(candidates), "opened", opened, "cleared", closed, "failed", failed)
	}
	// The heartbeat advances on a COMPLETED pass, including an idle one.
	metrics.RejectedEventsLastSuccess.SetToCurrentTime()
	if failed > 0 {
		return fmt.Errorf("%d site(s) could not be handled", failed)
	}
	return nil
}

// causesFor is the PRECISE check, and it is deliberately the customer
// endpoint's own call: the same seven site-local days, the same collapse into
// three words. Anything else here would let the tab and the card disagree.
func (j *Job) causesFor(ctx context.Context, site database.SiteWithRejections) ([]string, error) {
	tz := site.Timezone
	if tz == "" {
		// The same fallback as EffectiveSiteTimezone: an empty column reads as
		// UTC everywhere else, so it must read as UTC here too.
		tz = "UTC"
	}
	days, err := j.db.GetSiteIngestDrops(ctx, site.ID, tz, windowDays)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, c := range ingestdrops.CustomerCauses(days) {
		out = append(out, string(c))
	}
	return out, nil
}

type decision int

const (
	decisionShadow decision = iota
	decisionBeforeFloor
	decisionProduce
)

// decide is the whole live/shadow/floor policy in one place, so a test can pin
// it without a database.
func (j *Job) decide(ep database.SiteRejectionEpisode) decision {
	if !j.cfg.Live {
		return decisionShadow
	}
	if !j.cfg.NotBefore.IsZero() && ep.StartedAt.Before(j.cfg.NotBefore) {
		return decisionBeforeFloor
	}
	return decisionProduce
}

func (j *Job) produce(ctx context.Context, ep database.SiteRejectionEpisode, domain string) error {
	orgID, err := j.db.GetOrganizationIDBySiteID(ctx, ep.SiteID)
	if err != nil {
		return fmt.Errorf("resolve organisation: %w", err)
	}
	if orgID == nil || *orgID == "" {
		return fmt.Errorf("site %s has no organisation", ep.SiteID)
	}
	payload, err := json.Marshal(notifications.SiteEventsRejectedPayload{
		SiteID: ep.SiteID,
		Causes: ep.Causes,
		Domain: domain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	// * `siteId` is the one query key the settings pages adopt as the active
	// * site (pulse-frontend components/settings/active-site.tsx). With `site=`
	// * the link opened the Monitoring tab of whichever site was already active.
	linkURL := fmt.Sprintf("/settings/site/monitoring?siteId=%s", ep.SiteID)
	linkLabel := "view_site"
	// Fanned out to the whole workspace, like the install watchers and uptime:
	// a refused event is a site fact, and the Monitoring category's opt-out
	// class lets any member silence it for themselves.
	_, _, err = j.db.CreateAndFanoutEvent(ctx, *orgID, notifications.SiteEventsRejected, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedupKey(ep.SiteID, ep.StartedAt), SiteID: &ep.SiteID})
	return err
}

// dedupKey is the exactly-once guarantee, spelled out. ⚠️ Nothing time-varying
// beyond the episode's own start may appear here — a wall-clock component would
// mint a fresh key every pass, which is the pagespeed producer's shape and the
// reason it sends one notification per tick.
func dedupKey(siteID string, startedAt time.Time) string {
	return fmt.Sprintf("events_rejected:%s:%d", siteID, startedAt.Unix())
}
