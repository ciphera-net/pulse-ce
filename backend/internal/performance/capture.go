package performance

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/safelog"
)

// * The capture sweep keeps site_captures fresh for EVERY active site — the
// * scroll-depth card's imagery is core analytics and must not depend on the
// * Performance instrument's toggle (decision 19-08-2026). It shares the
// * runner (and therefore the SSRF containment: assertPublicTarget + the
// * egress NetworkPolicy) but none of the Performance scheduling: due-ness is
// * level-triggered from site_captures' attempt state, so the sweep self-heals
// * and a replaced database backfills itself.

const (
	// * captureLockName / TTL / budget follow the checker's pattern: the Redis
	// * lease is a guess about duration, so the budget must keep the sweep
	// * comfortably inside the TTL (see lockTTL's comment above).
	captureLockName = "capture-sweep"
	captureLockTTL  = 20 * time.Minute
	captureBudget   = 12 * time.Minute

	// * captureAttemptBudget bounds ONE site's render: the runner's worst-case
	// * run (155s) plus its busy-wait patience (90s) plus slack. A site that
	// * cannot finish inside this writes an honest failure and backs off.
	captureAttemptBudget = 5 * time.Minute

	// * captureFreshFor is the daily cadence with an hour of slack, so a site
	// * captured at 10:00 today is due again at 09:00 tomorrow rather than
	// * drifting one tick later every day.
	captureFreshFor = 23 * time.Hour

	// * captureErrorRetry backs a failing site off to a few attempts per day.
	// * Every tick would hammer dead domains; once a day would leave a
	// * transient failure standing for 24h.
	captureErrorRetry = 6 * time.Hour

	// * captureBatchLimit bounds one sweep's worklist. Leftover sites stay due
	// * and are picked up next tick — truncating is the safe direction.
	captureBatchLimit = 100

	// * captureStaleAfter is when a site's imagery counts as stale for the
	// * freshness gauge: two missed daily cadences. One miss is a transient
	// * (a failed render backs off 6h); two is a condition someone should see.
	captureStaleAfter = 48 * time.Hour

	// * captureNowQueue is how many renders asked for at once (CaptureNow) may wait in one process. A render takes
	// * about 20 s, so the last one in the queue is drawn within three or four minutes; a site that finds the queue
	// * full is left to the sweep's next round, which comes at most 15 minutes later and is as good by then.
	captureNowQueue = 10
)

// * captureStore is what the sweep needs from the database — an interface so
// * tests can drive the sweep without Postgres.
type captureStore interface {
	GetDueCaptureSites(ctx context.Context, freshCutoff, retryCutoff time.Time, limit int) ([]database.DueCaptureSite, error)
	// * Both writes name the address that was rendered and store nothing when the site has another by now
	// * (database.ErrSiteAddressChanged): the list above is read once, and a site's render can end a quarter of an
	// * hour later.
	StoreSiteCaptureOf(ctx context.Context, siteID, host, strategy, screenshot string, width, height int, source string) error
	RecordSiteCaptureFailureOf(ctx context.Context, siteID, host, strategy, errText, source string) error
	CountStaleActiveCaptures(ctx context.Context, cutoff time.Time) (database.StaleCaptureCounts, error)
}

// * CaptureSweep renders a fresh desktop capture for each due site.
type CaptureSweep struct {
	db       captureStore
	runner   *Runner
	interval time.Duration
	lock     *distributed.Lock
	// * now holds the sites whose picture was asked for at once (CaptureNow), drawn one at a time by runNow.
	now chan database.DueCaptureSite
}

// * NewCaptureSweep creates the daily capture sweep.
func NewCaptureSweep(db captureStore, interval time.Duration, runner *Runner) *CaptureSweep {
	return &CaptureSweep{db: db, runner: runner, interval: interval, now: make(chan database.DueCaptureSite, captureNowQueue)}
}

// * NewCaptureSweepWithLock adds distributed locking for multi-replica runs.
func NewCaptureSweepWithLock(db captureStore, interval time.Duration, runner *Runner, lock *distributed.Lock) *CaptureSweep {
	cs := NewCaptureSweep(db, interval, runner)
	cs.lock = lock
	return cs
}

// * Start begins the capture loop, and the drawing of the pictures asked for at once (runNow).
func (cs *CaptureSweep) Start(ctx context.Context) {
	ticker := time.NewTicker(cs.interval)
	defer ticker.Stop()

	go cs.runNow(ctx)
	cs.runWithLock(ctx)

	for {
		select {
		case <-ctx.Done():
			slog.Info("capture sweep stopped")
			return
		case <-ticker.C:
			cs.runWithLock(ctx)
		}
	}
}

func (cs *CaptureSweep) runWithLock(ctx context.Context) {
	if cs.lock == nil {
		cs.sweep(ctx)
		return
	}
	if err := cs.lock.WithLock(ctx, captureLockName, captureLockTTL, func() error {
		cs.sweep(ctx)
		return nil
	}); err != nil {
		slog.Error("capture sweep lock error", "error", err)
	}
}

// * sweep renders due sites ONE AT A TIME (one runner, serialised anyway) and
// * stops when the budget runs out — leftover sites stay due for next tick.
func (cs *CaptureSweep) sweep(ctx context.Context) {
	now := time.Now()
	due, err := cs.db.GetDueCaptureSites(ctx, now.Add(-captureFreshFor), now.Add(-captureErrorRetry), captureBatchLimit)
	if err != nil {
		// * Deliberately NOT recording health here: a sweep that cannot even
		// * read its worklist did not complete, and the freshness gauge aging
		// * out is exactly the signal CaptureSweepStalled fires on.
		slog.Error("capture sweep: due query failed", "error", err)
		return
	}
	if len(due) == 0 {
		cs.recordHealth(ctx)
		return
	}
	slog.Info("capture sweep starting", "due", len(due))

	deadline := now.Add(captureBudget)
	done := 0
	for _, site := range due {
		if time.Now().After(deadline) {
			slog.Info("capture sweep out of budget; remaining sites stay due",
				"done", done, "remaining", len(due)-done)
			// * Out of budget is a LIVE sweep with a backlog — health is
			// * recorded (the stale-sites gauge is what climbs if the backlog
			// * never drains), and the next tick continues.
			cs.recordHealth(ctx)
			return
		}
		if ctx.Err() != nil {
			return
		}
		cs.captureSite(ctx, site)
		done++
	}
	slog.Info("capture sweep complete", "captured", done)
	cs.recordHealth(ctx)
}

// * CaptureNow asks for one site's picture now, for a site that was just added or whose address was just changed
// * (an internal note): the picture the sweep would otherwise draw at
// * its next round, 0 to 15 minutes later. The render is the sweep's own (captureSite): the same runner and its
// * containment, the same quality gate, the same failure record and backoff, the same write that checks the site
// * still has the address it rendered. The site's address is the one the caller just stored or changed it to.
// *
// * It never waits. The site joins this process's queue, which runNow draws ONE AT A TIME, and the answer says
// * whether it did: false when the queue is full, or on a sweep that was never made. A site left out has no
// * attempt recorded, so it stays due and the sweep's next round draws it, as for any new site.
// *
// * 🔴 One at a time on purpose. The runner serves one render at a time and tells a second "busy" (runner/budget.mjs,
// * MAX_QUEUE), and the client waits out a busy runner for 90 s at most (maxBusyWait). Renders started side by side,
// * say for five sites a team added in a row, would wait each other out past that, and each would be recorded as a
// * failure of its site and back off for six hours: later than the sweep would have drawn it.
func (cs *CaptureSweep) CaptureNow(siteID, domain string) bool {
	if cs == nil || cs.now == nil {
		return false
	}
	select {
	case cs.now <- database.DueCaptureSite{SiteID: siteID, Domain: domain}:
		return true
	default:
		return false
	}
}

// * runNow draws the pictures asked for with CaptureNow, one at a time, until ctx ends.
// *
// * 🔴 Each render runs on a context the process's stop does not end (it still ends at captureAttemptBudget, in
// * captureSite). A render cut short by the stop would be recorded as a failure of the site and hold its first
// * picture back for six hours; a render that the process's exit ends writes nothing, and the sweep draws the site.
func (cs *CaptureSweep) runNow(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case site := <-cs.now:
			// * Both can be ready at once, and select then picks either: a stopping process starts no render.
			if ctx.Err() != nil {
				return
			}
			cs.captureSite(context.WithoutCancel(ctx), site)
		}
	}
}

// * recordHealth advances the freshness gauges after a completed pass. The
// * timestamp says "the sweep is alive"; the stale count says "and it is
// * keeping up". Both exist so the sweep cannot fail silently — the class of
// * gap McImageBehindMain closed for MC deploys.
func (cs *CaptureSweep) recordHealth(ctx context.Context) {
	metrics.CaptureSweepLastSuccess.SetToCurrentTime()
	stale, err := cs.db.CountStaleActiveCaptures(context.WithoutCancel(ctx), time.Now().Add(-captureStaleAfter))
	if err != nil {
		slog.Warn("capture sweep: stale count failed", "error", err)
		return
	}
	metrics.CaptureStaleActiveSites.Set(float64(stale.Stale))
	metrics.CaptureStaleSiteCertFaultSites.Set(float64(stale.SiteCertFault))
	metrics.CaptureStaleSiteRefusedSites.Set(float64(stale.SiteRefused))
	metrics.CaptureStaleSitePaintRefusedSites.Set(float64(stale.SitePaintRefused))
	metrics.CaptureStaleSiteNeverResolvedSites.Set(float64(stale.SiteNeverResolved))
}

// * addressChanged reports that a write was refused because the site no longer has the address that was rendered,
// * and says so once. Not a failure of the sweep: the site has no row for its new address, so it is due at the next
// * tick, which renders the address it has then.
func addressChanged(err error, siteID string) bool {
	if !errors.Is(err, database.ErrSiteAddressChanged) {
		return false
	}
	slog.Info("capture dropped: the site's address changed while it was rendered", "siteID", siteID)
	return true
}

func (cs *CaptureSweep) captureSite(ctx context.Context, site database.DueCaptureSite) {
	attemptCtx, cancel := context.WithTimeout(ctx, captureAttemptBudget)
	defer cancel()

	targetURL := "https://" + site.Domain
	res := cs.runner.Capture(attemptCtx, targetURL, "desktop")
	// * A site that answers only on www., or only without it (R90, 10-12-2026): when the address gives no answer at all
	// * (NoAnswer), the picture is taken of its twin, and kept when the twin gave one. It is stored for the site as
	// * always; when the twin fails too, the address's own failure is what the attempt records.
	if NoAnswer(res.Err) {
		if twin := TwinTarget(targetURL); twin != "" {
			if alt := cs.runner.Capture(attemptCtx, twin, "desktop"); alt.Err == nil {
				res = alt
			}
		}
	}
	if res.Err != nil {
		// * The failure is recorded on the ATTEMPT state; an existing good
		// * image survives (RecordSiteCaptureFailure's contract). The log names the site by its id and the failure by
		// * its class (R90): the runner's error text names the address, and the attempt state keeps it for triage.
		slog.Warn("capture failed", "siteID", site.SiteID, "cause", safelog.RequestCause(res.Err))
		if err := cs.db.RecordSiteCaptureFailureOf(context.WithoutCancel(ctx), site.SiteID, site.Domain, "desktop", res.Err.Error(), database.CaptureSourceSweep); err != nil && !addressChanged(err, site.SiteID) {
			slog.Error("capture failure not recorded", "siteID", site.SiteID, "error", err)
		}
		return
	}
	// * A 200 from the runner means Chrome produced an image, NOT that the
	// * image is of the page. On 04-09-2026 a 1350x8703 capture of
	// * One site was stored status='ok' with a 5,738px hole in it —
	// * 66% of the picture the customer sees on their own dashboard — and
	// * nothing in this function looked. Now something looks.
	if reject, reason := ShouldRejectCapture(res.Quality); reject {
		metrics.CaptureRejected.Inc()
		slog.Warn("capture rejected on quality", "siteID", site.SiteID,
			"reason", reason, "gapShare", res.Quality.GapShare,
			"paintGapBands", res.Quality.PaintGapBands, "bandsExpectingInk", res.Quality.BandsExpectingInk)
		// * Recorded as a FAILURE on purpose: that is the path which keeps the
		// * last good image, advances the attempt state so the domain backs off
		// * to a few tries a day, and surfaces the reason. A bad picture is
		// * worse than yesterday's good one.
		if err := cs.db.RecordSiteCaptureFailureOf(context.WithoutCancel(ctx), site.SiteID, site.Domain, "desktop", reason, database.CaptureSourceSweep); err != nil && !addressChanged(err, site.SiteID) {
			slog.Error("capture rejection not recorded", "siteID", site.SiteID, "error", err)
		}
		return
	}
	if !res.Quality.Graded {
		// * Not a failure — but if this climbs, the guard above has quietly
		// * stopped guarding and nobody would otherwise notice.
		metrics.CaptureUngraded.Inc()
	}

	if err := cs.db.StoreSiteCaptureOf(context.WithoutCancel(ctx), site.SiteID, site.Domain, "desktop", res.Screenshot, res.Width, res.Height, database.CaptureSourceSweep); err != nil {
		if !addressChanged(err, site.SiteID) {
			slog.Error("capture not stored", "siteID", site.SiteID, "error", err)
		}
		return
	}
	slog.Info("capture stored", "siteID", site.SiteID,
		"width", res.Width, "height", res.Height, "bytes", len(res.Screenshot),
		"graded", res.Quality.Graded, "paintGapBands", res.Quality.PaintGapBands)
}
