//go:build !community

package jobs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/dittofeed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The Dittofeed path's background work (plan an internal note,
// "Phase 5 step 2 and Waves 2–3: the build"):
//   - the drainer, every second on BOTH replicas: claims due outbox rows (a lease, never a lock held across the
//     call), sends one batch, deletes on 204, backs off on a failure that can pass, dead-letters a 4xx;
//   - the probe, once every 2 minutes across both replicas (a lease, not a lock: RunLeased): a latency_probe event for
//     the probe user, sent hidden so its runs stay out of Dittofeed's Deliveries;
//   - the safety net, every minute on one replica: a routed message still undelivered after
//     dittofeedFallbackAfter is produced directly (a missing or paused journey, Dittofeed down);
//   - the gauges, every 15 seconds on every replica, and the purge of messages delivered 30 days ago.

const (
	dittofeedDrainInterval  = time.Second
	dittofeedProbeInterval  = 2 * time.Minute
	dittofeedSafetyInterval = time.Minute
	dittofeedGaugeInterval  = 15 * time.Second
	// dittofeedFallbackAfter bounds how long a routed message may wait for its journey: every moved type's journey
	// asks at once, so a quarter of an hour is far past any healthy path (the budget is 30 s).
	dittofeedFallbackAfter = 15 * time.Minute
	// dittofeedProbeLeaseMargin keeps the probe's lease a little shorter than its interval, so the replica that sends it
	// finds the lease expired at its own next tick and the other replica's tick, inside the lease, skips.
	dittofeedProbeLeaseMargin = 10 * time.Second
	dittofeedPurgeAfter       = 30 * 24 * time.Hour
	dittofeedSafetyBatch      = 50

	dittofeedProbeLock  = "dittofeed-probe"
	dittofeedSafetyLock = "dittofeed-safety-net"
)

type dittofeedTracker interface {
	Track(ctx context.Context, msgs []dittofeed.Track) error
}

type dittofeedPathStore interface {
	ClaimDittofeedOutbox(ctx context.Context, limit int) ([]database.DittofeedOutboxRow, error)
	DeleteDittofeedOutboxRows(ctx context.Context, ids []int64) error
	DeferDittofeedOutboxRows(ctx context.Context, ids []int64, lastError string) error
	DeadLetterDittofeedOutboxRows(ctx context.Context, ids []int64, lastError string) error
	DittofeedOutboxStats(ctx context.Context) (depth int, oldestAgeSeconds float64, deadLetters int, err error)
	EnqueueDittofeedTrack(ctx context.Context, t database.DittofeedTrack) (bool, error)
	ListUndeliveredDittofeedMessages(ctx context.Context, cutoff time.Time, limit int) ([]database.DittofeedMessage, error)
	DittofeedMessagesStats(ctx context.Context) (undelivered int, oldestAgeSeconds float64, err error)
	PurgeDittofeedMessages(ctx context.Context, cutoff time.Time) (int64, error)
	routedStore
}

// DittofeedPathJob runs the path's background work.
type DittofeedPathJob struct {
	store  dittofeedPathStore
	sender dittofeedTracker
	lock   *distributed.Lock
	flags  features.Flags
	now    func() time.Time
}

// StartDittofeedPath starts the drainer, the probe, the safety net and the gauges, and wires the chokepoint's
// router. Nothing starts without Dittofeed (staging, CI, a laptop): every message then takes today's path.
func StartDittofeedPath(ctx context.Context, db *database.Client, sender *dittofeed.Client, lock *distributed.Lock, flags features.Flags) *DittofeedPathJob {
	if sender == nil {
		slog.Warn("dittofeed path NOT started: Dittofeed is not configured; every message goes straight to Iris")
		return nil
	}
	if flags == nil {
		panic("jobs: StartDittofeedPath needs the feature flags that carry " + features.DittofeedBypass)
	}
	j := &DittofeedPathJob{store: db, sender: sender, lock: lock, flags: flags, now: time.Now}
	db.SetDittofeedRouter(DittofeedRouting{Flags: flags})
	go j.every(ctx, dittofeedDrainInterval, func(c context.Context) { j.drain(c) })
	go j.every(ctx, dittofeedGaugeInterval, func(c context.Context) { j.refreshGauges(c) })
	go j.every(ctx, dittofeedProbeInterval, j.probeTick)
	go j.every(ctx, dittofeedSafetyInterval, func(c context.Context) {
		if _, err := j.lock.RunExclusive(c, dittofeedSafetyLock, 2*dittofeedSafetyInterval, j.safetyNet); err != nil {
			slog.Warn("dittofeed safety net: lock error", "error", err)
		}
	})
	slog.Info("dittofeed path started", "drain", dittofeedDrainInterval.String(), "probe", dittofeedProbeInterval.String(),
		"fallback_after", dittofeedFallbackAfter.String())
	return j
}

func (j *DittofeedPathJob) every(ctx context.Context, d time.Duration, fn func(context.Context)) {
	ticker := time.NewTicker(d)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn(ctx)
		}
	}
}

// drain sends due outbox rows until none is left or a batch fails, so a backlog goes out at once, not a batch a
// second.
func (j *DittofeedPathJob) drain(ctx context.Context) {
	for ctx.Err() == nil {
		rows, err := j.store.ClaimDittofeedOutbox(ctx, dittofeed.MaxBatch)
		if err != nil {
			slog.Error("dittofeed outbox: claim failed", "error", err)
			return
		}
		if len(rows) == 0 {
			return
		}
		if !j.send(ctx, rows) || len(rows) < dittofeed.MaxBatch {
			return
		}
	}
}

// send delivers one claimed batch and settles every row; it reports whether the whole batch was accepted. A 4xx on a
// batch of several is retried row by row, so one bad row is dead-lettered alone.
func (j *DittofeedPathJob) send(ctx context.Context, rows []database.DittofeedOutboxRow) bool {
	err := j.sender.Track(ctx, tracksOf(rows))
	switch {
	case err == nil:
		metrics.DittofeedOutboxSends.WithLabelValues("ok").Inc()
		if delErr := j.store.DeleteDittofeedOutboxRows(ctx, idsOf(rows)); delErr != nil {
			// * Accepted and not deleted: the lease runs out and the rows are sent again; Dittofeed's messageId
			// * makes that a no-op.
			slog.Error("dittofeed outbox: sent but not deleted", "rows", len(rows), "error", delErr)
		}
		return true
	case refusedForGood(err) && len(rows) > 1:
		for _, r := range rows {
			j.send(ctx, []database.DittofeedOutboxRow{r})
		}
		return false
	case refusedForGood(err):
		metrics.DittofeedOutboxSends.WithLabelValues("dead_lettered").Inc()
		slog.Error("dittofeed outbox: refused for good, dead-lettered", "message_id", rows[0].MessageID,
			"event", rows[0].Event, "error", err)
		if dlErr := j.store.DeadLetterDittofeedOutboxRows(ctx, idsOf(rows), err.Error()); dlErr != nil {
			slog.Error("dittofeed outbox: dead-letter failed", "message_id", rows[0].MessageID, "error", dlErr)
		}
		return false
	default:
		metrics.DittofeedOutboxSends.WithLabelValues("deferred").Inc()
		slog.Warn("dittofeed outbox: send failed, deferred", "rows", len(rows), "error", err)
		if defErr := j.store.DeferDittofeedOutboxRows(ctx, idsOf(rows), err.Error()); defErr != nil {
			slog.Error("dittofeed outbox: defer failed", "rows", len(rows), "error", defErr)
		}
		return false
	}
}

// refusedForGood is a 4xx other than 408 and 429: Dittofeed read the request and will refuse it again.
func refusedForGood(err error) bool {
	var se *dittofeed.StatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.Status >= 400 && se.Status < 500 && se.Status != http.StatusRequestTimeout && se.Status != http.StatusTooManyRequests
}

func tracksOf(rows []database.DittofeedOutboxRow) []dittofeed.Track {
	out := make([]dittofeed.Track, 0, len(rows))
	for _, r := range rows {
		t := dittofeed.Track{UserID: r.UserID, MessageID: r.MessageID, Event: r.Event,
			Properties: r.Properties, Timestamp: r.OccurredAt}
		if r.Event == database.LatencyProbeEvent {
			// * Hidden: the probe's runs still call the message path, and stay out of Dittofeed's Deliveries.
			t.Context = map[string]any{"hidden": true}
		}
		out = append(out, t)
	}
	return out
}

func idsOf(rows []database.DittofeedOutboxRow) []int64 {
	out := make([]int64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// probe writes one latency probe to the outbox.
// probeTick sends the probe unless a replica sent it within the lease: one probe per interval across replicas.
func (j *DittofeedPathJob) probeTick(ctx context.Context) {
	if _, err := j.lock.RunLeased(ctx, dittofeedProbeLock, dittofeedProbeInterval-dittofeedProbeLeaseMargin, j.probe); err != nil {
		slog.Warn("dittofeed probe: lock error", "error", err)
	}
}

func (j *DittofeedPathJob) probe(ctx context.Context) {
	now := j.now()
	if _, err := j.store.EnqueueDittofeedTrack(ctx, database.DittofeedTrack{
		MessageID: probeMessageID(now), UserID: ProbeUserID, Event: string(MessageTypeProbe), OccurredAt: now,
	}); err != nil {
		slog.Error("dittofeed probe: enqueue failed", "error", err)
		return
	}
	metrics.MessagesProbesSent.Inc()
}

// safetyNet produces routed messages still undelivered after dittofeedFallbackAfter, and purges old delivered ones.
func (j *DittofeedPathJob) safetyNet(ctx context.Context) {
	now := j.now()
	msgs, err := j.store.ListUndeliveredDittofeedMessages(ctx, now.Add(-dittofeedFallbackAfter), dittofeedSafetyBatch)
	if err != nil {
		slog.Error("dittofeed safety net: list failed", "error", err)
		return
	}
	for i := range msgs {
		m := &msgs[i]
		d, err := deliverStored(ctx, j.store, j.flags, m, notifications.NotificationType(m.TypeKey), database.DittofeedMessageFallback, now)
		if err != nil {
			slog.Error("dittofeed safety net: delivery failed", "type", m.TypeKey, "message_id", m.MessageID, "error", err)
			continue
		}
		if d.Produced {
			slog.Warn("routed message delivered by the safety net: Dittofeed did not hand it back in time",
				"type", m.TypeKey, "message_id", m.MessageID, "waited", now.Sub(m.CreatedAt).Round(time.Second).String())
		}
	}
	if n, err := j.store.PurgeDittofeedMessages(ctx, now.Add(-dittofeedPurgeAfter)); err != nil {
		slog.Warn("dittofeed messages: purge failed", "error", err)
	} else if n > 0 {
		slog.Info("dittofeed messages: purged", "rows", n)
	}
}

func (j *DittofeedPathJob) refreshGauges(ctx context.Context) {
	if depth, age, dead, err := j.store.DittofeedOutboxStats(ctx); err != nil {
		slog.Warn("dittofeed outbox gauges: stats failed", "error", err)
	} else {
		metrics.DittofeedOutboxDepth.Set(float64(depth))
		metrics.DittofeedOutboxOldestAge.Set(age)
		metrics.DittofeedOutboxDeadLetters.Set(float64(dead))
	}
	if undelivered, age, err := j.store.DittofeedMessagesStats(ctx); err != nil {
		slog.Warn("dittofeed messages gauges: stats failed", "error", err)
	} else {
		metrics.MessagesUndelivered.Set(float64(undelivered))
		metrics.MessagesUndeliveredOldestAge.Set(age)
	}
}
