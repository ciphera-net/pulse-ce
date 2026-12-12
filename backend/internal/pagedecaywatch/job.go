// Package pagedecaywatch tells a customer that some of their pages are getting
// noticeably fewer visitors than they used to.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 THIS IS THE SECOND ATTEMPT. THE FIRST WAS WRONG BY CONSTRUCTION.
// ══════════════════════════════════════════════════════════════════════════
// The deleted `decaychecker` divided a 90-day raw COUNT by a 30-day raw COUNT
// with no per-day normalisation, so a PERFECTLY FLAT page scored 66.7% "decay"
// against a <60% threshold — forever, on every page of every site. That is why
// this ships absent rather than merely quiet, why live mode refuses to start
// without a floor, and why its predecessor's type key stays retired forever.
//
// The judgement itself lives in internal/pagedecay and is covered without a
// database. This file owns only the ROLLOUT and the BATCHING.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 ONE MAIL PER SITE, LISTING PAGES — the shape the backtest asked for
// ══════════════════════════════════════════════════════════════════════════
// The ledger dedups per (site, path) so a page that has been sliding for a
// month is announced once. The NOTIFICATION batches every episode that OPENED
// in a pass, because the backtest found FIVE decayed pages on ONE site and five
// cards about "a page is losing traffic" is one piece of news told five times.
// Phase 4 measured the same thing one level down — eight firing days were four
// events, "and the second message is the one that teaches them to ignore the
// first".
//
// THE ROLLOUT, in the order it must happen:
//  1. ABSENT. No env, no goroutine.
//  2. SHADOW. Episodes ARE recorded — a true ledger either way — and nothing is
//     produced. One pass is enough to seed the ledger.
//  3. LIVE, with a NOT_BEFORE floor set to the flip instant, so the pages
//     already sliding on the day it is switched on are ledgered and NOT
//     announced. Only a page that STARTS sliding afterwards is news.
package pagedecaywatch

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/pagedecay"
)

const (
	lockName = "page-decay-watch"
	lockTTL  = 10 * time.Minute
	// interval: hourly, and each site gated on its OWN clock — a forced
	// deviation from a fixed daily run. The fleet spans a 25-hour range of
	// offsets, so no fixed UTC hour is after 06:00 local for every site. The
	// extra passes find the same open episodes and take the duplicate branch.
	interval = time.Hour
	// initialWait lets the pod settle before the first pass, as the siblings do.
	initialWait = 180 * time.Second
	// judgeAfterHour: a day is judged only once the site's own clock is past
	// this hour on the FOLLOWING day.
	judgeAfterHour = 6
	// maxPathsPerSite caps the per-pass evaluation. A CMS with per-item URLs can
	// accumulate thousands of paths, and evaluating every one per pass is how a
	// detector becomes the most expensive thing in the cycle. Ordered by total
	// pageviews DESC, so a truncated list keeps the pages anybody cares about —
	// and the floors would have excluded almost all of the tail anyway
	// (production: 757 of 954 paths are below the baseline floor).
	maxPathsPerSite = 500
	// candidateWindowDays bounds the "which paths are worth looking at" query to
	// the same span the judgement reads.
	candidateWindowDays = 104
)

// Config is everything about WHETHER anything is sent.
type Config struct {
	// Flags carries the kill switches (Unleash): the umbrella customer-email-disabled and this
	// job's own, features.PageDecayWatchDisabled. Every tick asks them first and skips itself while either is
	// engaged or the rules have not loaded. Required: Start refuses to run without it.
	Flags features.Flags
	// Live sends. False = shadow: episodes are recorded, every decision is
	// counted, nothing is produced.
	Live bool
	// NotBefore: episodes OPENED before this instant are never announced.
	// Required in live mode — it is what makes "no backfill blast" a configured
	// fact rather than a hope.
	NotBefore time.Time
}

// Job is one watcher. Construct with New; run with Start.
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

// Start runs the loop until ctx is cancelled.
//
// Both modes are logged loudly with the whole configuration: a feature that is
// silently off is this estate's recorded failure shape, and this one is a
// feature whose predecessor was silently WRONG.
func Start(ctx context.Context, db *database.Client, lock *distributed.Lock, cfg Config) *Job {
	if cfg.Flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("pagedecaywatch: Start needs the feature flags that carry " + features.PageDecayWatchDisabled)
	}
	j := New(db, lock, cfg)
	mode := "SHADOW — recording episodes and logging decisions, producing nothing"
	if cfg.Live {
		mode = "LIVE — producing real notifications"
	}
	slog.Info("page-decay detector started",
		"mode", mode,
		"not_before", cfg.NotBefore.Format(time.RFC3339),
		"judge_after_local_hour", judgeAfterHour,
		"max_paths_per_site", maxPathsPerSite,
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
				slog.Info("page-decay detector stopped")
				return
			case <-ticker.C:
				j.tick(ctx)
			}
		}
	}()
	return j
}

func (j *Job) tick(ctx context.Context) {
	if ok, engaged := features.MaySend(j.cfg.Flags, features.PageDecayWatchDisabled); !ok {
		slog.Info("page-decay detector: pass skipped, a kill switch is engaged or not yet known", "switch", engaged)
		// * Alive and deliberately idle: the heartbeat advances, so its stale alert does not page for
		// * a switch engaged on purpose (pulse_feature_kill_switch_engaged says which one is).
		metrics.PageDecayLastSuccess.SetToCurrentTime()
		return
	}
	run := func(c context.Context) {
		if err := j.RunOnce(c); err != nil {
			slog.Error("page-decay: pass finished with errors", "error", err)
		}
	}
	if j.lock == nil {
		run(ctx)
		return
	}
	ran, err := j.lock.RunExclusive(ctx, lockName, lockTTL, run)
	if err != nil {
		slog.Warn("page-decay: lock error", "error", err)
		return
	}
	if !ran {
		slog.Debug("page-decay tick skipped: other replica holds the lock")
	}
}

// RunOnce is one pass over every site.
func (j *Job) RunOnce(ctx context.Context) error {
	now := j.now()
	sites, err := j.db.ListBaselineSites(ctx)
	if err != nil {
		return fmt.Errorf("list sites: %w", err)
	}

	var judged, unwatched, opened, announced, failed int
	for _, s := range sites {
		day, ok := j.subjectDay(s.Timezone, now)
		if !ok {
			continue // not yet past the gate hour in this site's own day
		}

		// * ONE read per site (PUL-17): the candidates, the site's measured days and every
		// * candidate's series over the whole window, judged from memory below. On ClickHouse with
		// * CH_READ_PAGE_DECAY on (pulse.page_daily), on Postgres otherwise; a ClickHouse failure is
		// * this site's failure for the pass, never a Postgres read (routeRead).
		from := addDays(day, -(candidateWindowDays - 1))
		window, err := j.db.LoadPageDecaySite(analytics.WithSurface(ctx, database.CHPageDecaySurface),
			s.ID, pagedecay.Day(from), pagedecay.Day(day), maxPathsPerSite)
		if err != nil {
			slog.Error("page-decay: could not read the site's page history", "siteID", s.ID, "error", err)
			failed++
			continue
		}
		paths := window.Candidates
		if len(paths) == 0 {
			continue
		}
		// * No fallback: Evaluate asks only sub-ranges of [from, day] for candidates, all in
		// * memory. A question outside it is an error, never a quiet per-call Postgres read.
		hist := window.History(nil)

		tzChanged, err := j.timezoneChangedAt(ctx, s.ID)
		if err != nil {
			slog.Error("page-decay: could not read the timezone audit", "siteID", s.ID, "error", err)
			failed++
			continue
		}
		site := pagedecay.Site{ID: s.ID, Timezone: s.Timezone, TimezoneChangedAt: tzChanged}

		// stillDecayed is every path judged decayed on THIS pass. It is what
		// keeps the ledger honest: anything open and not in this list has
		// recovered (or fallen below the floors, or become unjudgeable) and
		// must be closed, or its dedup key outlives the condition and a
		// genuine later decline on the same page is deduped away.
		var stillDecayed []string
		var fresh []freshEpisode
		for _, path := range paths {
			v, err := pagedecay.Evaluate(hist, site, path, pagedecay.Day(day), now)
			if err != nil {
				slog.Error("page-decay: could not judge a page", "siteID", s.ID, "path", path, "error", err)
				failed++
				continue
			}
			if v.State != pagedecay.Watched {
				unwatched++
				metrics.PageDecayDecisions.WithLabelValues("unwatched").Inc()
				continue
			}
			judged++
			if !v.Fires() {
				metrics.PageDecayDecisions.WithLabelValues("steady").Inc()
				continue
			}
			stillDecayed = append(stillDecayed, path)

			ep, isNew, err := j.db.OpenPageDecayEpisode(ctx, s.ID, path, day, v.Recent, v.Baseline)
			if err != nil {
				metrics.PageDecayDecisions.WithLabelValues("error").Inc()
				slog.Error("page-decay: could not open an episode", "siteID", s.ID, "path", path, "error", err)
				failed++
				continue
			}
			if !isNew {
				// 🔑 THE SAME PAGE ON A LATER DAY IS NOT NEWS. This is the whole
				// reason the ledger exists.
				metrics.PageDecayDecisions.WithLabelValues("duplicate").Inc()
				continue
			}
			opened++
			fresh = append(fresh, freshEpisode{ep: ep})
		}

		// Close what is no longer decayed, ALWAYS — including when nothing is,
		// which is when an empty stillDecayed is the meaningful call.
		if n, err := j.db.ClosePageDecayEpisodesExcept(ctx, s.ID, stillDecayed); err != nil {
			slog.Error("page-decay: could not close episodes", "siteID", s.ID, "error", err)
			failed++
		} else if n > 0 {
			metrics.PageDecayDecisions.WithLabelValues("closed").Add(float64(n))
			slog.Info("page-decay: episodes closed", "siteID", s.ID, "closed", n)
		}

		if len(fresh) == 0 {
			continue
		}

		// ── ONE decision for the whole site's batch ─────────────────────────
		switch {
		case !j.cfg.Live:
			for range fresh {
				metrics.PageDecayDecisions.WithLabelValues("shadow").Inc()
			}
			// 🔴 EVERY ONE OF THESE LINES IS READ AND JUDGED BY HAND before a
			// flip. The line carries the whole batch so it can be judged from
			// the log without re-querying.
			slog.Info("page-decay SHADOW: would notify",
				"siteID", s.ID, "day", day,
				"pages", describe(fresh), "dedupKey", batchKey(s.ID, day, fresh))
		case j.oldestOpenedAt(fresh).Before(j.cfg.NotBefore):
			// 🔴 THE FLOOR COMPARES AGAINST opened_at, NEVER first_day.
			// first_day can be weeks old on the day the feature is enabled —
			// that is what a ledger built in shadow looks like — and comparing
			// against it would announce every historical episode at once.
			for range fresh {
				metrics.PageDecayDecisions.WithLabelValues("before_floor").Inc()
			}
		default:
			if err := j.produce(ctx, s, day, fresh); err != nil {
				metrics.PageDecayDecisions.WithLabelValues("error").Inc()
				slog.Error("page-decay: could not produce", "siteID", s.ID, "error", err)
				failed++
				continue
			}
			for range fresh {
				metrics.PageDecayDecisions.WithLabelValues("produced").Inc()
			}
			announced++
		}
	}

	slog.Info("page-decay pass complete",
		"sites", len(sites), "judged", judged, "unwatched", unwatched,
		"opened", opened, "notifications", announced, "failed", failed)
	// The heartbeat advances on a COMPLETED pass, including an idle one.
	metrics.PageDecayLastSuccess.SetToCurrentTime()
	if failed > 0 {
		return fmt.Errorf("%d failures across %d sites", failed, len(sites))
	}
	return nil
}

// freshEpisode is one episode that THIS pass opened — not merely one that is
// open. The distinction is the whole announce-once guarantee: a page already
// announced stays open for as long as it keeps sliding and must never appear
// here again.
type freshEpisode struct{ ep database.PageDecayEpisode }

func (j *Job) oldestOpenedAt(fresh []freshEpisode) time.Time {
	oldest := fresh[0].ep.OpenedAt
	for _, f := range fresh[1:] {
		if f.ep.OpenedAt.Before(oldest) {
			oldest = f.ep.OpenedAt
		}
	}
	return oldest
}

func describe(fresh []freshEpisode) string {
	out := ""
	for i, f := range fresh {
		if i > 0 {
			out += " "
		}
		out += fmt.Sprintf("%s(%.1f<-%.1f)", f.ep.Path, f.ep.Recent, f.ep.Baseline)
	}
	return out
}

// batchKey is (site, day, the paths in the batch). Iris's UNIQUE INDEX on
// (product, dedup_key) is what enforces "exactly once"; this is the stable
// string that lets it.
//
// 🔑 THE PATHS ARE IN THE KEY, not just the site and day. Two passes on the same
// day that open DIFFERENT pages are two different pieces of news and must both
// be deliverable; a key of site+day alone would silently drop the second.
// ListDecayCandidatePaths orders deterministically, so the same batch always
// produces the same key.
func batchKey(siteID, day string, fresh []freshEpisode) string {
	k := "pagedecay:" + siteID + ":" + day
	for _, f := range fresh {
		k += ":" + f.ep.Path
	}
	return k
}

func (j *Job) produce(ctx context.Context, s database.BaselineSite, day string, fresh []freshEpisode) error {
	pages := make([]notifications.DecayedPage, 0, len(fresh))
	for _, f := range fresh {
		pages = append(pages, notifications.DecayedPage{
			Path: f.ep.Path, Recent: f.ep.Recent, Baseline: f.ep.Baseline,
		})
	}
	payload, err := json.Marshal(notifications.SitePagesDecayedPayload{
		SiteID: s.ID, Day: day, Pages: pages, Domain: s.Domain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	orgID, err := j.db.GetOrganizationIDBySiteID(ctx, s.ID)
	if err != nil {
		return fmt.Errorf("resolve organization: %w", err)
	}
	if orgID == nil || *orgID == "" {
		// A site with no organisation has nobody to tell. A real state for an
		// orphaned row, and not an error — but it must not be produced with an
		// empty org, which Iris rejects as neither selector set.
		slog.Warn("page-decay: site has no organization, nothing to notify", "siteID", s.ID)
		return nil
	}
	linkURL := fmt.Sprintf("/sites/%s", s.ID)
	linkLabel := "view_site"
	_, _, err = j.db.CreateAndFanoutEvent(ctx, *orgID, notifications.SitePagesDecayed, payload,
		&linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: batchKey(s.ID, day, fresh), SiteID: &s.ID})
	return err
}

// subjectDay returns the day to judge for a site — yesterday in the SITE's own
// timezone — and whether the site's clock is past the gate hour.
//
// 🔴 BOTH HALVES ARE RESOLVED IN THE SITE'S CLOCK, which is also what proves the
// day is not the database's or the server's.
func (j *Job) subjectDay(tz string, now time.Time) (string, bool) {
	loc := time.UTC
	if tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			slog.Warn("page-decay: unknown site timezone, skipping", "timezone", tz)
			return "", false
		}
		loc = l
	}
	local := now.In(loc)
	if local.Hour() < judgeAfterHour {
		return "", false
	}
	return local.AddDate(0, 0, -1).Format("2006-01-02"), true
}

func (j *Job) timezoneChangedAt(ctx context.Context, siteID string) (time.Time, error) {
	return database.NewBaselineHistory(j.db).SiteTimezoneChangedAt(ctx, siteID)
}

func addDays(d string, n int) string {
	t, err := time.Parse("2006-01-02", d)
	if err != nil {
		return d
	}
	return t.AddDate(0, 0, n).Format("2006-01-02")
}
