package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The iris_outbox drainer (Phase 2 spec §4.3): a 30s ticker under pulse's
// existing distLock — the unlocked-purge defect (§11) is not getting a
// sibling. Retryable rows retry forever with per-row exponential backoff
// (LEAST(2^attempts × 30s, 15m), applied in SQL); staleness is the
// PulseIrisOutboxStuck alert's job, never a silent give-up tier.
const (
	irisOutboxInterval  = 30 * time.Second
	irisOutboxBatch     = 50
	irisOutboxLockName  = "iris-outbox-drain"
	irisOutboxLockTTL   = 2 * time.Minute
	irisOutboxDrainStep = 30 * time.Second
)

// StartOutboxDrainer launches the drain loop and keeps the depth/age
// gauges fresh — including at boot and on EMPTY passes, so "the outbox is
// clear" is a measured zero. The producer is Iris's client in Cloud
// (StartIrisOutboxDrainer) and the Community Edition's own sender there
// (internal/cemail): a notification spooled while either could not take it
// is produced again here, under its own dedup key.
func StartOutboxDrainer(ctx context.Context, db *database.Client, client messaging.Producer, lock *distributed.Lock) {
	go func() {
		refreshIrisOutboxGauges(ctx, db)
		ticker := time.NewTicker(irisOutboxInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, err := lock.RunExclusive(ctx, irisOutboxLockName, irisOutboxLockTTL, func(c context.Context) {
					drainIrisOutboxOnce(c, db, client)
				})
				if err != nil {
					slog.Warn("iris outbox drain: lock error", "error", err)
				}
				// Gauges refresh on EVERY replica, unlocked and read-only —
				// like every census-shaped instrument: the number must not
				// freeze because the lock landed elsewhere.
				refreshIrisOutboxGauges(ctx, db)
			}
		}
	}()
	slog.Info("iris outbox drainer started", "interval", irisOutboxInterval.String())
}

// enabler is a producer that can be present but not configured (Iris's client without IRIS_URL): a pass skips it.
type enabler interface{ Enabled() bool }

func drainIrisOutboxOnce(ctx context.Context, db *database.Client, client messaging.Producer) {
	if e, ok := client.(enabler); ok && !e.Enabled() {
		return
	}
	rows, err := db.ListDueIrisOutbox(ctx, irisOutboxBatch)
	if err != nil {
		slog.Error("iris outbox drain: list failed", "error", err)
		return
	}
	for _, row := range rows {
		var req messaging.CreateEventRequest
		if err := json.Unmarshal(row.Request, &req); err != nil {
			// An unreadable spooled request can never be produced — park it
			// where a human looks, never retry-loop it.
			slog.Error("iris outbox drain: row does not decode; dead-lettering",
				"id", row.ID, "dedup_key", row.DedupKey, "error", err)
			_ = db.DeadLetterIrisOutboxRow(ctx, row.ID, "spool_undecodable", err.Error())
			continue
		}
		_, err := client.Produce(ctx, &req)
		switch {
		case err == nil:
			// ok or duplicate:true — the dedup key makes them the same thing.
			// Counted as its own outcome (S12): the chokepoint's `transient`
			// already counted the spool, so a drain success under `ok` would
			// double-count the event; under `drained` the counter partitions
			// every produce attempt into exactly one cell.
			metrics.IrisProduceTotal.WithLabelValues("drained").Inc()
			if delErr := db.DeleteIrisOutboxRow(ctx, row.ID); delErr != nil {
				slog.Error("iris outbox drain: produced but row not deleted (dedup will absorb the replay)",
					"id", row.ID, "error", delErr)
			}
		default:
			var apiErr *messaging.APIError
			if errors.As(err, &apiErr) && apiErr.Terminal() {
				metrics.IrisProduceTotal.WithLabelValues("terminal").Inc()
				slog.Error("iris outbox drain: terminal refusal — producer bug parked for a human",
					"id", row.ID, "dedup_key", row.DedupKey, "code", apiErr.Code(), "error", err)
				_ = db.DeadLetterIrisOutboxRow(ctx, row.ID, apiErr.Code(), err.Error())
				continue
			}
			if defErr := db.DeferIrisOutboxRow(ctx, row.ID, err.Error()); defErr != nil {
				slog.Error("iris outbox drain: defer failed", "id", row.ID, "error", defErr)
			}
		}
	}
}

func refreshIrisOutboxGauges(ctx context.Context, db *database.Client) {
	depth, age, err := db.IrisOutboxStats(ctx)
	if err != nil {
		slog.Warn("iris outbox gauges: stats query failed", "error", err)
		return
	}
	metrics.IrisOutboxDepth.Set(float64(depth))
	metrics.IrisOutboxOldestAge.Set(age)
}
