//go:build !community

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/dittofeed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/gsc"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The lifecycle feed: every workspace's lifecycle facts, told to Dittofeed, the engine that decides when a
// lifecycle message is due (plan an internal note, "Events in:
// the build").
//
// 🔑 LEVEL-TRIGGERED, TRAITS ONLY. Each pass recomputes every workspace's traits from Pulse's own tables (the
// facts the four lifecycle messages are judged on) and sends an `identify` when they changed or were last sent more
// than lifecycleFeedRefresh ago. Nothing is an event that could be lost: a failed send is simply sent again
// by the next pass, and rebuilding Dittofeed's data is the same sweep with lifecycle_feed_state emptied.
//
// 🔴 NO NAME, DOMAIN, ADDRESS OR PERSON ID. The Dittofeed "user" is the workspace id; the traits are ids,
// counts, a plan, a flag and times. Iris renders every name.
//
// Erasure rides the same pass: a lifecycle_feed_state row whose workspace is gone is erased in Dittofeed and
// then forgotten. The row has no foreign key on purpose (migration 248), so a deleted workspace cannot slip
// out of the feed's memory before Dittofeed confirmed.
//
// 🔴 AN ERASED ID CAN COME BACK, so the pass also sweeps strays (eraseStrays). Dittofeed's deleteUsers removes a
// user's events and properties but stops none of the journey runs already sleeping on it, and a run that wakes
// later (a delay of up to 30 days after a trait's date, or until a card notice date) writes its own internal events
// under the erased id: the id is in Dittofeed's user list again, with no properties. Measured 11-11-2026: eight.
// A fixed "erase it again after N days" cannot be bounded, so the sweep is level-triggered like everything here: it
// lists the users Dittofeed holds and erases the ones no workspace explains.
const (
	lifecycleFeedInterval = 15 * time.Minute
	lifecycleFeedLockName = "lifecycle-feed"
	lifecycleFeedLockTTL  = 5 * time.Minute
	// lifecycleFeedRefresh is how often a workspace whose traits did not change is sent again, so Dittofeed
	// converges after anything that lost what it held (a rebuilt ClickHouse, a send it accepted and dropped).
	lifecycleFeedRefresh = 24 * time.Hour
	// lifecycleFeedStrayEvery is how long after a clean stray sweep the next may run. A pass is every 15 minutes, so the
	// sweep lands on the first pass an hour or more after the last one. Each replica counts its own hour.
	lifecycleFeedStrayEvery = time.Hour
	// lifecycleFeedStrayMax is the most stray users one sweep erases. Eight had piled up by 11-11-2026; more than this at
	// once, or more than half of the users Dittofeed holds, is a bad read or a bug until shown otherwise, and erasing on
	// it would wipe live workspaces' traits, which the feed sends again only at its next daily refresh.
	lifecycleFeedStrayMax = 10
)

// lifecycleFeedSender is the slice of *dittofeed.Client the feed uses.
type lifecycleFeedSender interface {
	Identify(ctx context.Context, msgs []dittofeed.Identify) error
	DeleteUsers(ctx context.Context, userIDs []string) error
	// ListUserIDs is the id of every user Dittofeed holds: the stray sweep's input.
	ListUserIDs(ctx context.Context) ([]string, error)
}

// lifecycleFeedStore is the slice of *database.Client the feed uses.
type lifecycleFeedStore interface {
	ListLifecycleFeedWorkspaces(ctx context.Context) ([]database.LifecycleFeedWorkspace, error)
	ListSegmentFacts(ctx context.Context, now time.Time, gscMaxRetries int) (map[string]*database.SegmentFacts, error)
	ListLifecycleFeedState(ctx context.Context) ([]database.LifecycleFeedState, error)
	RecordLifecycleFeedSent(ctx context.Context, orgID, traitsHash string, sentAt time.Time) error
	ForgetLifecycleFeedWorkspace(ctx context.Context, orgID string) error
}

// LifecycleFeedConfig is everything the feed needs.
type LifecycleFeedConfig struct {
	// Dittofeed is the client; nil means Dittofeed is not configured (DITTOFEED_URL and its keys unset), and
	// the feed does not start.
	Dittofeed *dittofeed.Client
	// Flags carries the kill switch features.LifecycleFeedDisabled. The first pass waits until the rules have
	// loaded, and every tick asks it first. Required once Dittofeed is set.
	Flags features.Flags
}

// LifecycleFeedJob tells Dittofeed about every workspace, and erases deleted ones and strays there.
type LifecycleFeedJob struct {
	store    lifecycleFeedStore
	sender   lifecycleFeedSender
	lock     *distributed.Lock
	flags    features.Flags
	interval time.Duration
	// strayMax is the most strays one sweep erases (lifecycleFeedStrayMax; a field so a test can raise it past a batch).
	strayMax int
	// lastStray is the pass time of the last CLEAN stray sweep in this process, zero before the first: the next is due
	// lifecycleFeedStrayEvery later. A sweep that failed or refused leaves it alone, so the next pass tries again. Not
	// guarded: a pass runs on one goroutine, under the lock.
	lastStray time.Time
	// now and newID are injectable so a test controls the clock and the message ids.
	now   func() time.Time
	newID func() string
}

// StartLifecycleFeed launches the feed: once when the kill switch's rules have loaded, then every 15 minutes.
func StartLifecycleFeed(ctx context.Context, db *database.Client, lock *distributed.Lock, cfg LifecycleFeedConfig) *LifecycleFeedJob {
	if cfg.Dittofeed == nil {
		// * Loud, because a feature that is silently off is the recorded failure shape on this estate
		// * (LIGHTHOUSE_RUNNER_URL). Expected wherever Dittofeed does not run: staging, CI, a laptop.
		slog.Warn("lifecycle feed NOT started: Dittofeed is not configured (DITTOFEED_URL, DITTOFEED_WRITE_KEY, DITTOFEED_ADMIN_KEY, DITTOFEED_WORKSPACE_ID)")
		return nil
	}
	if cfg.Flags == nil {
		// * A job that sends and cannot be stopped is worse than a server that does not start.
		panic("jobs: StartLifecycleFeed needs the feature flags that carry " + features.LifecycleFeedDisabled)
	}
	j := newLifecycleFeedJob(db, cfg.Dittofeed, lock, cfg.Flags)
	metrics.LifecycleFeedEnabled.Set(1)
	slog.Info("lifecycle feed started", "interval", j.interval.String(), "refresh", lifecycleFeedRefresh.String(),
		"stray_sweep", lifecycleFeedStrayEvery.String())

	go func() {
		if !cfg.Flags.WaitReady(ctx) {
			return
		}
		j.tick(ctx)
		ticker := time.NewTicker(j.interval)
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

func newLifecycleFeedJob(store lifecycleFeedStore, sender lifecycleFeedSender, lock *distributed.Lock, flags features.Flags) *LifecycleFeedJob {
	return &LifecycleFeedJob{
		store:    store,
		sender:   sender,
		lock:     lock,
		flags:    flags,
		interval: lifecycleFeedInterval,
		strayMax: lifecycleFeedStrayMax,
		now:      time.Now,
		newID:    func() string { return uuid.NewString() },
	}
}

func (j *LifecycleFeedJob) tick(ctx context.Context) {
	if j.flags.Disabled(features.LifecycleFeedDisabled, features.FailClosed) {
		slog.Info("lifecycle feed: pass skipped, its kill switch is engaged or not yet known", "switch", features.LifecycleFeedDisabled)
		// * Alive and deliberately idle: the heartbeat advances, so its stale alert does not page for a switch
		// * engaged on purpose.
		metrics.LifecycleFeedLastSuccess.SetToCurrentTime()
		return
	}
	ran, err := j.lock.RunExclusive(ctx, lifecycleFeedLockName, lifecycleFeedLockTTL, func(c context.Context) {
		if err := j.runOnce(c); err != nil {
			slog.Error("lifecycle feed: pass finished with errors", "error", err)
		}
	})
	if err != nil {
		slog.Warn("lifecycle feed: lock error", "error", err)
		return
	}
	_ = ran // another replica holds the lock: not a failure, and the heartbeat says whether passes happen
}

// runOnce sends what changed, then erases what is gone, then erases the strays. The heartbeat advances only on a pass
// with no error at all, so "stale" means "Dittofeed has not been fully told for that long", whatever the cause.
func (j *LifecycleFeedJob) runOnce(ctx context.Context) error {
	now := j.now().UTC()

	workspaces, err := j.store.ListLifecycleFeedWorkspaces(ctx)
	if err != nil {
		return fmt.Errorf("read workspaces: %w", err)
	}
	// The segment facts or nothing: traits sent without them would move every workspace out of the billing, team and
	// health segments until the next pass, which reads as a change in the customer base that never happened.
	facts, err := j.store.ListSegmentFacts(ctx, now, gsc.MaxRetries)
	if err != nil {
		return fmt.Errorf("read segment facts: %w", err)
	}
	states, err := j.store.ListLifecycleFeedState(ctx)
	if err != nil {
		return fmt.Errorf("read feed state: %w", err)
	}
	held := make(map[string]database.LifecycleFeedState, len(states))
	for _, s := range states {
		held[s.OrganizationID] = s
	}

	type due struct {
		msg  dittofeed.Identify
		hash string
	}
	var dues []due
	unchanged := 0
	summaryOn := weeklySummaryOn(j.flags) // one answer for the whole pass: it no longer depends on the workspace
	for _, w := range workspaces {
		traits := lifecycleFeedTraits(w, now)
		for k, v := range segmentFactTraits(facts[w.OrganizationID], w.OwnerJoinedAt, summaryOn, now) {
			traits[k] = v
		}
		hash, err := lifecycleFeedHash(traits)
		if err != nil {
			return fmt.Errorf("hash traits of %s: %w", w.OrganizationID, err)
		}
		if s, ok := held[w.OrganizationID]; ok && s.TraitsHash == hash && now.Sub(s.SentAt) < lifecycleFeedRefresh {
			unchanged++
			continue
		}
		dues = append(dues, due{dittofeed.Identify{UserID: w.OrganizationID, MessageID: j.newID(), Traits: traits}, hash})
	}
	metrics.LifecycleFeedIdentifies.WithLabelValues("unchanged").Add(float64(unchanged))

	sent, failed := 0, 0
	for start := 0; start < len(dues); start += dittofeed.MaxBatch {
		batch := dues[start:min(start+dittofeed.MaxBatch, len(dues))]
		msgs := make([]dittofeed.Identify, len(batch))
		for i, d := range batch {
			msgs[i] = d.msg
		}
		if err := j.sender.Identify(ctx, msgs); err != nil {
			slog.Error("lifecycle feed: Dittofeed refused a batch; the next pass sends it again", "workspaces", len(batch), "error", err)
			metrics.LifecycleFeedIdentifies.WithLabelValues("error").Add(float64(len(batch)))
			failed += len(batch)
			continue
		}
		for _, d := range batch {
			// * Recorded only after Dittofeed accepted the batch, so the row never claims more than was delivered.
			if err := j.store.RecordLifecycleFeedSent(ctx, d.msg.UserID, d.hash, now); err != nil {
				// * Delivered but not remembered: the next pass sends it again, which is harmless.
				slog.Error("lifecycle feed: could not record a send", "organizationID", d.msg.UserID, "error", err)
				metrics.LifecycleFeedIdentifies.WithLabelValues("error").Inc()
				failed++
				continue
			}
			metrics.LifecycleFeedIdentifies.WithLabelValues("sent").Inc()
			sent++
		}
	}

	erased, pending, eraseErr := j.erase(ctx)
	// * After erase(), so a deleted workspace goes through its own path first and is never judged a stray.
	strays, strayErased, strayErr := j.eraseStrays(ctx, now)

	if sent > 0 || failed > 0 || erased > 0 || pending > 0 || strays > 0 {
		slog.Info("lifecycle feed pass complete",
			"workspaces", len(workspaces), "sent", sent, "unchanged", unchanged, "failed", failed,
			"erased", erased, "erasures_pending", pending, "strays", strays, "strays_erased", strayErased)
	}
	// * A sweep that fails or refuses fails the pass, as a failed erase() does: a stray left in Dittofeed is an erasure
	// * that did not happen, and the stale heartbeat is the alert that exists for it. The sends and the erasures above
	// * are done by then, and the sweep is tried again on the next pass.
	switch {
	case failed > 0:
		return fmt.Errorf("%d of %d due workspaces were not delivered", failed, len(dues))
	case eraseErr != nil:
		return eraseErr
	case strayErr != nil:
		return strayErr
	}
	metrics.LifecycleFeedLastSuccess.SetToCurrentTime()
	return nil
}

// erase erases in Dittofeed every workspace the feed told about and Pulse no longer holds, then forgets it.
// The state is read again here, after the sends, so a workspace deleted during this pass is caught by it.
func (j *LifecycleFeedJob) erase(ctx context.Context) (erased, pending int, err error) {
	states, err := j.store.ListLifecycleFeedState(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("read feed state for erasure: %w", err)
	}
	var gone []string
	for _, s := range states {
		if !s.WorkspaceExists {
			gone = append(gone, s.OrganizationID)
		}
	}
	defer func() { metrics.LifecycleFeedErasuresPending.Set(float64(pending)) }()
	pending = len(gone)

	var firstErr error
	for start := 0; start < len(gone); start += dittofeed.MaxBatch {
		batch := gone[start:min(start+dittofeed.MaxBatch, len(gone))]
		if err := j.sender.DeleteUsers(ctx, batch); err != nil {
			slog.Error("lifecycle feed: Dittofeed did not erase deleted workspaces; the next pass tries again", "workspaces", len(batch), "error", err)
			metrics.LifecycleFeedErasures.WithLabelValues("error").Add(float64(len(batch)))
			if firstErr == nil {
				firstErr = fmt.Errorf("erase %d deleted workspaces: %w", len(batch), err)
			}
			continue
		}
		for _, id := range batch {
			if err := j.store.ForgetLifecycleFeedWorkspace(ctx, id); err != nil {
				// * Erased but not forgotten: the next pass erases it again, which is harmless.
				slog.Error("lifecycle feed: erased a workspace but could not forget it", "organizationID", id, "error", err)
				if firstErr == nil {
					firstErr = fmt.Errorf("forget erased workspace %s: %w", id, err)
				}
				continue
			}
			metrics.LifecycleFeedErasures.WithLabelValues("erased").Inc()
			erased++
			pending--
		}
	}
	return erased, pending, firstErr
}

// eraseStrays erases in Dittofeed every user that is no workspace and that erase() cannot reach (see the header: an
// erased id comes back when a journey run already in flight writes under it). It returns how many strays it found and
// how many it erased. A stray is a listed user that is none of:
//   - a workspace Pulse holds now;
//   - a row of lifecycle_feed_state, which is a live workspace's memory or a deleted one's, and a deleted one is
//     erase()'s to erase and then forget;
//   - the latency probe's user (ProbeUserID), which is deliberately no workspace;
//   - the broadcasts' user (database.SystemBroadcastUserID), which is no workspace either: Warden's broadcasts are
//     routed under it, and erasing it would cut a broadcast in flight off from its journey;
//   - the programme emails' user (database.SystemProgrammeUserID), for the same reason.
//
// 🔴 Dittofeed is listed BEFORE Pulse is read, never after, so an id is only ever judged against a read of Pulse that is
// newer than the list. In the other order a workspace created between the two reads (its user exists in Dittofeed from
// an event Pulse sent for it, its row is not in the older read) would be erased, and its traits with it.
//
// It fails closed: any read that fails ends the sweep with nothing erased, and so does a sweep that finds more than
// strayMax strays, or more than half of the users Dittofeed holds (counted refused). Every such outcome returns an
// error and leaves lastStray alone, so the next pass reads again; only a sweep that found nothing, or erased what it
// found, waits an hour. Within the hour it does nothing at all, not even a read.
func (j *LifecycleFeedJob) eraseStrays(ctx context.Context, now time.Time) (found, erased int, err error) {
	if !j.lastStray.IsZero() && now.Sub(j.lastStray) < lifecycleFeedStrayEvery {
		return 0, 0, nil
	}

	listed, err := j.sender.ListUserIDs(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("list Dittofeed users: %w", err)
	}
	workspaces, err := j.store.ListLifecycleFeedWorkspaces(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("read workspaces for the stray sweep: %w", err)
	}
	states, err := j.store.ListLifecycleFeedState(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("read feed state for the stray sweep: %w", err)
	}
	explained := make(map[string]bool, len(workspaces)+len(states)+1)
	explained[ProbeUserID] = true
	explained[database.SystemBroadcastUserID] = true
	explained[database.SystemProgrammeUserID] = true
	for _, w := range workspaces {
		explained[w.OrganizationID] = true
	}
	for _, s := range states {
		explained[s.OrganizationID] = true
	}

	var strays []string
	users := make(map[string]bool, len(listed))
	for _, id := range listed {
		if users[id] {
			continue // listed twice (a page boundary): still one user
		}
		users[id] = true
		if !explained[id] {
			strays = append(strays, id)
		}
	}
	found = len(strays)
	if found == 0 {
		j.lastStray = now
		return 0, 0, nil
	}
	if found > j.strayMax || found*2 > len(users) {
		metrics.LifecycleFeedStrayUsers.WithLabelValues("refused").Add(float64(found))
		slog.Error("lifecycle feed: refused to erase stray Dittofeed users: more than the sweep erases on its own, so the read may be wrong; nothing erased",
			"strays", found, "listed", len(users), "most", j.strayMax)
		return found, 0, fmt.Errorf("%d of %d Dittofeed users are no workspace, more than the sweep erases on its own (%d, or half)",
			found, len(users), j.strayMax)
	}

	var firstErr error
	for start := 0; start < found; start += dittofeed.MaxBatch {
		batch := strays[start:min(start+dittofeed.MaxBatch, found)]
		if err := j.sender.DeleteUsers(ctx, batch); err != nil {
			slog.Error("lifecycle feed: Dittofeed did not erase stray users; the next pass tries again", "users", len(batch), "error", err)
			metrics.LifecycleFeedStrayUsers.WithLabelValues("error").Add(float64(len(batch)))
			if firstErr == nil {
				firstErr = fmt.Errorf("erase %d stray Dittofeed users: %w", len(batch), err)
			}
			continue
		}
		metrics.LifecycleFeedStrayUsers.WithLabelValues("erased").Add(float64(len(batch)))
		erased += len(batch)
	}
	if firstErr == nil {
		j.lastStray = now
	}
	return found, erased, firstErr
}

// lifecycleFeedTraits is what Dittofeed holds about a workspace. Every key is always present: a fact that does
// not hold is null, never omitted and never a sentinel, so a newer identify always overwrites an older one.
//
// 🔑 days_since_data and pending_site_days are the traits that move with the clock (the second since 25-11-2026, for
// the day-14 install reminder: "a site without data for 14 days or more" is no more expressible in Dittofeed than
// dormancy is). days_since_data exists because dormancy cannot be read
// from last_data_at in Dittofeed: its Within operator has no upper bound and its segments have no negation, so
// "no data for 60 to 67 days" is only expressible as a number. Whole days since last_data_at at the pass, null
// before any data; it changes once a day per quiet workspace, so the feed sends that workspace once a day.
func lifecycleFeedTraits(w database.LifecycleFeedWorkspace, now time.Time) map[string]any {
	plan := w.PlanID
	if plan == "" {
		plan = billing.FreePlanID
	}
	t := map[string]any{
		"plan":                       plan,
		"beta":                       w.Beta,
		"sites":                      w.Sites,
		"sites_without_data":         w.SitesWithoutData,
		"owner_joined_at":            feedTime(w.OwnerJoinedAt),
		"first_data_at":              feedTime(w.FirstDataAt),
		"last_data_at":               feedTime(w.LastDataAt),
		"days_since_data":            daysSince(w.LastDataAt, now),
		"pending_site_id":            nil,
		"pending_site_created_at":    nil,
		"pending_site_traffic":       nil,
		"pending_site_filter_reason": nil,
		"pending_site_days":          nil,
	}
	if p := w.Pending; p != nil {
		traffic, reason := classifyInstallTraffic(*p)
		t["pending_site_id"] = p.SiteID
		t["pending_site_created_at"] = p.CreatedAt.UTC().Format(time.RFC3339)
		created := p.CreatedAt
		t["pending_site_days"] = daysSince(&created, now) // whole days since the newest site without data was added
		t["pending_site_traffic"] = string(traffic)
		if reason != "" {
			t["pending_site_filter_reason"] = reason
		}
	}
	return t
}

// segmentFactTraits are the facts Dittofeed's view segments test (plan "Segment facts", groups G2 to G9;
// ruling 05-11-2026). Every key is always present, as in lifecycleFeedTraits: a fact that does not hold is null or
// zero, never omitted. Counts, instants and closed words only. 🔑 Dittofeed's Within has no upper bound and its
// segments have no negation, so "within the next N days" arrives as a whole number of days (days_until_*), and a
// "days" fact moves once a day, so a workspace is sent at most once a day for it. Monthly usage, pageviews and custom
// events need ClickHouse and come later.
func segmentFactTraits(f *database.SegmentFacts, ownerJoinedAt *time.Time, weeklySummary bool, now time.Time) map[string]any {
	if f == nil {
		f = &database.SegmentFacts{}
	}
	status := f.SubscriptionStatus
	if status == "" {
		status = "none" // never subscribed, or no billing row: a word a segment can test, never ""
	}
	var interval, renewal any
	if f.BillingInterval != "" {
		interval = f.BillingInterval
	}
	if f.BillingInterval == "year" {
		renewal = daysUntil(f.RenewsOn, now)
	}
	return map[string]any{
		"subscription_status":    status,
		"billing_interval":       interval,
		"grant":                  f.Grant,
		"days_until_plan_end":    daysUntil(f.PlanEndsAt, now),
		"days_until_renewal":     renewal,
		"payment_failed_at":      feedTime(f.PaymentFailedAt),
		"card_expiring":          f.CardExpiresBeforeRenewal != nil,
		"card_notice_1_at":       cardNoticeAt(f.CardExpiresBeforeRenewal, cardNoticeFirstDays),
		"card_notice_2_at":       cardNoticeAt(f.CardExpiresBeforeRenewal, cardNoticeSecondDays),
		"offer_open":             f.OpenOfferAcceptBy != nil,
		"offer_notice_1_at":      offerNoticeAt(f.OpenOfferAcceptBy, offerNoticeFirstDays),
		"offer_notice_2_at":      offerNoticeAt(f.OpenOfferAcceptBy, offerNoticeSecondDays),
		"gsc_connections":        f.GSCConnections,
		"gsc_stopped":            f.GSCStopped,
		"gsc_stopped_since":      feedTime(f.GSCStoppedSince),
		"gsc_ready_at":           feedTime(f.GSCReadyAt),
		"bing_connections":       f.BingConnections,
		"bing_stopped":           f.BingStopped,
		"bing_stopped_since":     feedTime(f.BingStoppedSince),
		"bing_ready_at":          feedTime(f.BingReadyAt),
		"bunny_connections":      f.BunnyConnections,
		"bunny_stopped":          f.BunnyStopped,
		"bunny_ready_at":         feedTime(f.BunnyReadyAt),
		"members":                f.Members,
		"members_active_30d":     f.MembersActive30d,
		"days_since_dashboard":   daysSince(f.LastDashboardAt, now),
		"api_keys":               f.APIKeys,
		"ai_assistants":          f.AIAssistants,
		"weekly_summary":         weeklySummary,
		"monitors_down":          f.MonitorsDown,
		"days_until_cert_expiry": daysUntil(f.CertExpiresAt, now),
		"events_rejected_open":   f.EventsRejectedOpen,
		"install_quiet_open":     f.InstallQuietOpen,
		"install_quiet_since":    feedTime(f.InstallQuietSince),
		"imports_failed_7d":      f.ImportsFailed7d,
		"goals":                  f.Goals,
		"funnels":                f.Funnels,
		"uptime_monitors":        f.UptimeMonitors,
		"pagespeed_sites":        f.PageSpeedSites,
		"report_schedules":       f.ReportSchedules,
		"imports_done":           f.ImportsDone,
		"public_dashboards":      f.PublicDashboards,
		"report_links":           f.ReportLinks,
		"days_since_joined":      daysSince(ownerJoinedAt, now),
		"plan_changed_at":        feedTime(f.PlanChangedAt),
		"sites_unverified":       f.SitesUnverified,
		"sites_traffic_no_goals": f.SitesTrafficNoGoals,
		"usage_pct":              intOrNil(f.UsagePct),
		"pageviews_30d":          int64OrNil(f.Pageviews30d),
		"custom_events_30d":      int64OrNil(f.CustomEvents30d),
		"members_unreachable":    intOrNil(f.MembersUnreachable),
	}
}

// intOrNil and int64OrNil send an unmeasured count as null, never as 0 (a measured zero is a fact; no measurement is not).
func intOrNil(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func int64OrNil(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// cardNoticeAt is the instant a card email's window opens, daysBefore the card's last valid day at 00:00 UTC (the
// card journey waits until it: "card_notice_1_at", "card_notice_2_at"); nil when no card expires before a charge. An
// instant, not a days count, because the journey's delay waits until a user property, which needs no daily resend.
func cardNoticeAt(lastDay *time.Time, daysBefore int) any {
	if lastDay == nil {
		return nil
	}
	at := lastDay.UTC().AddDate(0, 0, -daysBefore)
	return feedTime(&at)
}

// offerNoticeAt is the instant an offer reminder's window opens: daysBefore the offer's last day to accept, at 08:00 UTC
// (the offer journey waits until it: "offer_notice_1_at", "offer_notice_2_at"); nil without an open, unexpired offer.
// 08:00 UTC is 09:00 in Brussels in winter and 10:00 in summer, a morning hour for the person who reads it (ruling D19,
// copy round 28). An instant, not a days count, for the card trait's reason: the journey's delay waits until a user
// property, which needs no daily resend.
func offerNoticeAt(lastDay *time.Time, daysBefore int) any {
	if lastDay == nil {
		return nil
	}
	at := offerNoticeTime(*lastDay, daysBefore)
	return feedTime(&at)
}

// offerNoticeTime is offerNoticeAt's instant for a known last day: daysBefore it at 08:00 UTC. The reminders' re-check
// (deliverOfferEnding) reads the same instant, so the feed and the decision never disagree on when a reminder is due.
func offerNoticeTime(lastDay time.Time, daysBefore int) time.Time {
	d := lastDay.UTC()
	return time.Date(d.Year(), d.Month(), d.Day()-daysBefore, 8, 0, 0, 0, time.UTC)
}

// daysUntil is the number of calendar days (UTC) from now's day to t's day: 0 on the day itself, negative once t's
// day has passed (a grant past its end is a fact until grants end on their own); nil when t is nil.
func daysUntil(t *time.Time, now time.Time) any {
	if t == nil {
		return nil
	}
	day := func(x time.Time) time.Time {
		x = x.UTC()
		return time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, time.UTC)
	}
	return int(day(*t).Sub(day(now)).Hours() / 24)
}

// daysSince is whole days from t to now, never negative (a clock a little ahead of the database's is today);
// nil when t is nil.
func daysSince(t *time.Time, now time.Time) any {
	if t == nil {
		return nil
	}
	d := now.Sub(*t)
	if d < 0 {
		return 0
	}
	return int(d / (24 * time.Hour))
}

func feedTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// lifecycleFeedHash is a stable digest of the traits: encoding/json writes map keys sorted.
func lifecycleFeedHash(traits map[string]any) (string, error) {
	b, err := json.Marshal(traits)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
