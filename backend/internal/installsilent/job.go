// Package installsilent tells a CUSTOMER that their site's tracking script went
// quiet, and later that it is back. It is the customer-facing sibling of
// internal/installhealth, which pages an OPERATOR about the same fact; the two
// share one fleet query (database.ListStalledSites) and nothing else, and are
// toggled independently on purpose.
//
// Design + rulings: an internal note §11b.
//
// What it produces, and why it can produce it exactly once:
//
//   - site_install_silent     when a site that was sending events has sent none
//     for longer than its own quiet threshold (database.QuietAfterHours: 24
//     hours to 7 days, from the site's rhythm; the rule install_status
//     "stalled" applies). Before 12-11-2026 it was 14 days for every site.
//   - site_install_recovered  when such a site sends an event again.
//
// Each pass first measures every site's quiet threshold from the hours its
// events arrived in (Config.Rhythm, ClickHouse), and stores the ones that
// changed on the site (sites.quiet_after_hours).
//
// Both are keyed on a SILENCE EPISODE (site_install_episodes, migration 183):
// one row from the last event before the quiet to the first event after it.
// The dedup key carries the episode's start, exactly as uptime keys its
// notifications on the incident's start — so two replicas and a thousand hourly
// passes produce one "went quiet" and one "is back" per episode, never one per
// pass. Iris's UNIQUE INDEX on (product, dedup_key) is the guarantee; the
// distributed lock here is a mutex against overlap, not a scheduler.
//
// 🔴 NOT the pagespeed producer's shape. performance/checker.go passes no
// DedupKey, so CreateAndFanoutEvent mints a fresh UUID per call — one
// notification per tick while the condition holds. Copying that here would spam.
//
// Rollout is enable-in-shadow, read the log, then flip. In shadow the ledger IS
// written (episodes open and close — it is a true record either way) and
// nothing is produced. In live mode a NotBefore floor on the episode's
// opened_at stops the flip from announcing every historically silent site at
// once: only episodes observed after the floor are ever spoken about.
package installsilent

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

const (
	lockName = "install-silent-notify"
	lockTTL  = 5 * time.Minute
	// Hourly, like the lifecycle nudge: a daily job that misses its tick during
	// a deploy waits a day; hourly costs two cheap queries and the dedup key
	// makes the extra passes free. Recovery is what benefits — "it's back"
	// should not arrive the next morning.
	interval = time.Hour
	// initialWait lets the pod settle before the first pass, as installhealth does.
	initialWait = 90 * time.Second
	// rhythmTimeout bounds one measurement of the quiet thresholds: a list of the sites, one ClickHouse read of their
	// hours over database.QuietRhythmLookback, one UPDATE.
	rhythmTimeout = 60 * time.Second
)

// ActiveHours is where each site's rhythm is read: chdash.Client.SiteActiveHours in production. It returns, for each
// site with an event in [from, to), the starts of the hours that had one.
type ActiveHours interface {
	SiteActiveHours(ctx context.Context, siteIDs []string, from, to time.Time) (map[string][]time.Time, error)
}

// Config is everything about WHETHER anything is sent and about WHOM.
type Config struct {
	// Flags carries the kill switches (Unleash): the umbrella customer-email-disabled and this
	// job's own, features.InstallSilentNotifyDisabled. Every tick asks them first and skips itself while either is
	// engaged or the rules have not loaded. Required: Start refuses to run without it.
	Flags features.Flags
	// Live sends. False = shadow: episodes are recorded, every decision is
	// logged and counted, nothing is produced.
	Live bool
	// NotBefore: episodes OPENED before this instant are never announced, in
	// either direction. Required in live mode (main.go refuses to start
	// without it) — it is what makes "no backfill blast" a configured fact.
	NotBefore time.Time
	// Rhythm reads the hours each site's events arrived in, which its quiet
	// threshold is measured from. Nil (no ClickHouse reader: staging, local
	// development) measures nothing: the stored thresholds stand, and a site
	// never measured waits database.QuietAfterMaxHours.
	Rhythm ActiveHours
}

// Job is one notifier. Construct with New; run with Start.
type Job struct {
	db   *database.Client
	lock *distributed.Lock
	cfg  Config
	now  func() time.Time
}

// New builds a Job. lock may be nil in single-instance mode.
func New(db *database.Client, lock *distributed.Lock, cfg Config) *Job {
	return &Job{db: db, lock: lock, cfg: cfg, now: time.Now}
}

// Start runs the loop until ctx is cancelled. Both modes are logged loudly with
// the whole configuration — a feature that is silently off is this estate's
// recorded failure shape.
func Start(ctx context.Context, db *database.Client, lock *distributed.Lock, cfg Config) *Job {
	if cfg.Flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("installsilent: Start needs the feature flags that carry " + features.InstallSilentNotifyDisabled)
	}
	j := New(db, lock, cfg)
	mode := "SHADOW — recording episodes and logging decisions, producing nothing"
	if cfg.Live {
		mode = "LIVE — producing real notifications"
	}
	rhythm := "measured hourly from ClickHouse"
	if cfg.Rhythm == nil {
		rhythm = "NOT measured (no ClickHouse reader): the stored thresholds stand"
	}
	slog.Info("install-silent notifier started",
		"mode", mode,
		"quiet_after", fmt.Sprintf("per site, %dh to %dh", database.QuietAfterMinHours, database.QuietAfterMaxHours),
		"rhythm", rhythm,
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
				slog.Info("install-silent notifier stopped")
				return
			case <-ticker.C:
				j.tick(ctx)
			}
		}
	}()
	return j
}

func (j *Job) tick(ctx context.Context) {
	if ok, engaged := features.MaySend(j.cfg.Flags, features.InstallSilentNotifyDisabled); !ok {
		slog.Info("install-silent notifier: pass skipped, a kill switch is engaged or not yet known", "switch", engaged)
		// * Alive and deliberately idle: the heartbeat advances, so its stale alert does not page for
		// * a switch engaged on purpose (pulse_feature_kill_switch_engaged says which one is).
		metrics.InstallSilentLastSuccess.SetToCurrentTime()
		return
	}
	run := func(c context.Context) {
		if err := j.RunOnce(c); err != nil {
			slog.Error("install-silent notifier: pass finished with errors", "error", err)
		}
	}
	if j.lock == nil {
		run(ctx)
		return
	}
	ran, err := j.lock.RunExclusive(ctx, lockName, lockTTL, run)
	if err != nil {
		slog.Warn("install-silent notifier: lock error", "error", err)
		return
	}
	if !ran {
		slog.Debug("install-silent tick skipped: other replica holds the lock")
	}
}

// RunOnce is one pass: recoveries first, then new silences. The order matters
// for a site that came back and went quiet again between passes — its old
// episode closes before a new one opens, so the two never share a key.
func (j *Job) RunOnce(ctx context.Context) error {
	now := j.now()
	var failed int

	// ── 0. Each site's quiet threshold, from its own rhythm ─────────────────
	// Measured before the silences are read, so each site is judged by its
	// newest threshold. A measurement that fails keeps the stored thresholds (a
	// rhythm moves over weeks, not hours) and is counted; it never skips the
	// pass, because the silences still have to be told.
	if j.cfg.Rhythm != nil {
		if err := j.measureQuietThresholds(ctx, now); err != nil {
			metrics.InstallSilentThresholds.WithLabelValues("error").Inc()
			slog.Error("install-silent: could not measure the quiet thresholds; the stored ones stand", "error", err)
		}
	}

	// ── 1. Recoveries: open episodes whose site has a newer event ───────────
	recovered, err := j.db.ListRecoveredInstallSilences(ctx)
	if err != nil {
		return fmt.Errorf("list recoveries: %w", err)
	}
	for _, r := range recovered {
		ep, err := j.db.CloseInstallSilenceEpisode(ctx, r.Episode.SiteID, r.LastEventAt)
		if err != nil {
			metrics.InstallSilentDecisions.WithLabelValues("error").Inc()
			slog.Error("install-silent: could not close episode", "siteID", r.Episode.SiteID, "error", err)
			failed++
			continue
		}
		if ep == nil {
			// Closed by a concurrent pass between the list and the update.
			continue
		}
		silentFor := ep.EndedAt.Sub(ep.StartedAt)
		switch j.decide(*ep) {
		case decisionShadow:
			metrics.InstallSilentDecisions.WithLabelValues("recovered_shadow").Inc()
			slog.Info("install-silent SHADOW: would notify recovered",
				"siteID", ep.SiteID, "silentFor", silentFor.String(),
				"dedupKey", recoveredDedupKey(ep.SiteID, ep.StartedAt))
		case decisionBeforeFloor:
			metrics.InstallSilentDecisions.WithLabelValues("recovered_before_floor").Inc()
		case decisionProduce:
			if err := j.produceRecovered(ctx, *ep, r.Domain, silentFor); err != nil {
				metrics.InstallSilentDecisions.WithLabelValues("error").Inc()
				slog.Error("install-silent: could not produce recovered", "siteID", ep.SiteID, "error", err)
				failed++
				continue
			}
			metrics.InstallSilentDecisions.WithLabelValues("recovered_produced").Inc()
		}
	}

	// ── 2. Silences: sites past their own threshold, one episode each ──────
	stalled, err := j.db.ListStalledSites(ctx, now)
	if err != nil {
		return fmt.Errorf("list stalled sites: %w", err)
	}
	for _, s := range stalled {
		ep, err := j.db.OpenInstallSilenceEpisode(ctx, s.ID, s.LastEventAt)
		if err != nil {
			metrics.InstallSilentDecisions.WithLabelValues("error").Inc()
			slog.Error("install-silent: could not open episode", "siteID", s.ID, "error", err)
			failed++
			continue
		}
		switch j.decide(ep) {
		case decisionShadow:
			metrics.InstallSilentDecisions.WithLabelValues("silent_shadow").Inc()
			slog.Info("install-silent SHADOW: would notify silent",
				"siteID", ep.SiteID,
				"lastEventAt", ep.StartedAt.Format(time.RFC3339),
				"dedupKey", silentDedupKey(ep.SiteID, ep.StartedAt))
		case decisionBeforeFloor:
			metrics.InstallSilentDecisions.WithLabelValues("silent_before_floor").Inc()
		case decisionProduce:
			if err := j.produceSilent(ctx, ep, s.Domain); err != nil {
				metrics.InstallSilentDecisions.WithLabelValues("error").Inc()
				slog.Error("install-silent: could not produce silent", "siteID", ep.SiteID, "error", err)
				failed++
				continue
			}
			metrics.InstallSilentDecisions.WithLabelValues("silent_produced").Inc()
		}
	}

	if len(recovered)+len(stalled) > 0 {
		slog.Info("install-silent pass complete", "recovered", len(recovered), "silent", len(stalled), "failed", failed)
	}
	// The heartbeat advances on a COMPLETED pass, including an idle one.
	metrics.InstallSilentLastSuccess.SetToCurrentTime()
	if failed > 0 {
		return fmt.Errorf("%d of %d candidates could not be handled", failed, len(recovered)+len(stalled))
	}
	return nil
}

// measureQuietThresholds measures every site's quiet threshold from its rhythm (database.QuietAfterHours over
// database.QuietRhythmLookback of hours) and stores the ones that changed. A site with no event in that span keeps what
// is stored: it has been quiet for longer than any threshold.
func (j *Job) measureQuietThresholds(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, rhythmTimeout)
	defer cancel()

	sites, err := j.db.ListQuietRhythmSites(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, len(sites))
	for i, s := range sites {
		ids[i] = s.ID
	}
	active, err := j.cfg.Rhythm.SiteActiveHours(ctx, ids, now.Add(-database.QuietRhythmLookback), now)
	if err != nil {
		return err
	}
	measured := measuredThresholds(sites, active)
	changed, err := j.db.SetSiteQuietAfter(ctx, measured)
	if err != nil {
		return err
	}
	metrics.InstallSilentThresholds.WithLabelValues("changed").Add(float64(changed))
	metrics.InstallSilentThresholds.WithLabelValues("unchanged").Add(float64(len(measured) - changed))
	if changed > 0 {
		slog.Info("install-silent: quiet thresholds measured", "sites", len(measured), "changed", changed)
	}
	return nil
}

// measuredThresholds is each site's quiet threshold from its hours. A site with no hour in the span is left out, so
// its stored threshold stands.
func measuredThresholds(sites []database.QuietRhythmSite, active map[string][]time.Time) map[string]int {
	out := make(map[string]int, len(active))
	for _, s := range sites {
		if hours := active[s.ID]; len(hours) > 0 {
			out[s.ID] = database.QuietAfterHours(s.FirstEventAt, hours)
		}
	}
	return out
}

type decision int

const (
	decisionShadow decision = iota
	decisionBeforeFloor
	decisionProduce
)

// decide is the whole live/shadow/floor policy in one place, so a test can pin
// it without a database. The floor compares the episode's OPENED instant —
// when a pass first saw it — never its started_at: a site that has been quiet
// since before the floor but was first observed after it is genuinely news.
func (j *Job) decide(ep database.InstallSilenceEpisode) decision {
	if !j.cfg.Live {
		return decisionShadow
	}
	if !j.cfg.NotBefore.IsZero() && ep.OpenedAt.Before(j.cfg.NotBefore) {
		return decisionBeforeFloor
	}
	return decisionProduce
}

func (j *Job) produceSilent(ctx context.Context, ep database.InstallSilenceEpisode, domain string) error {
	orgID, err := j.db.GetOrganizationIDBySiteID(ctx, ep.SiteID)
	if err != nil {
		return fmt.Errorf("resolve organisation: %w", err)
	}
	if orgID == nil || *orgID == "" {
		return fmt.Errorf("site %s has no organisation", ep.SiteID)
	}
	payload, err := json.Marshal(notifications.SiteInstallSilentPayload{
		SiteID:      ep.SiteID,
		LastEventAt: ep.StartedAt.UTC().Format(time.RFC3339),
		Domain:      domain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := fmt.Sprintf("/sites/%s", ep.SiteID)
	linkLabel := "view_site"
	// Fanned out to the whole workspace, like uptime_monitor_down (ruling
	// 14-09-2026): a silent script is a site fact, and the category's
	// opt-out class lets any member silence it for themselves.
	_, _, err = j.db.CreateAndFanoutEvent(ctx, *orgID, notifications.SiteInstallSilent, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: silentDedupKey(ep.SiteID, ep.StartedAt), SiteID: &ep.SiteID})
	return err
}

func (j *Job) produceRecovered(ctx context.Context, ep database.InstallSilenceEpisode, domain string, silentFor time.Duration) error {
	orgID, err := j.db.GetOrganizationIDBySiteID(ctx, ep.SiteID)
	if err != nil {
		return fmt.Errorf("resolve organisation: %w", err)
	}
	if orgID == nil || *orgID == "" {
		return fmt.Errorf("site %s has no organisation", ep.SiteID)
	}
	secs := int64(silentFor.Seconds())
	if secs < 0 {
		secs = 0
	}
	payload, err := json.Marshal(notifications.SiteInstallRecoveredPayload{
		SiteID:        ep.SiteID,
		SilentSeconds: secs,
		Domain:        domain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := fmt.Sprintf("/sites/%s", ep.SiteID)
	linkLabel := "view_site"
	_, _, err = j.db.CreateAndFanoutEvent(ctx, *orgID, notifications.SiteInstallRecovered, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: recoveredDedupKey(ep.SiteID, ep.StartedAt), SiteID: &ep.SiteID})
	return err
}

// The dedup keys are the exactly-once guarantee, spelled out. Both carry the
// SAME episode start, so "went quiet" and "is back" are linked to one episode
// and a repeat pass answers duplicate:true. ⚠️ Nothing time-varying beyond the
// episode's own start may appear here — a wall-clock component would mint a
// fresh key every pass.
func silentDedupKey(siteID string, startedAt time.Time) string {
	return fmt.Sprintf("install_silent:%s:%d", siteID, startedAt.Unix())
}

func recoveredDedupKey(siteID string, startedAt time.Time) string {
	return fmt.Sprintf("install_recovered:%s:%d", siteID, startedAt.Unix())
}
