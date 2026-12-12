package retention

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// RetentionMirrorInterval is how often the mirror catches up with plan changes. One small read of
// sites (and a write only for the rows a plan change moved) per replica per minute.
const RetentionMirrorInterval = time.Minute

// * RetentionMirror keeps sites.data_retention_months equal to every site's retention (its team's
// * plan's), for the readers outside this process that cannot read the plan: what the column is now,
// * and who reads it, is on database.SyncSiteRetentionMirror. Every replica runs it, with no lock: the
// * write is idempotent and touches only rows that differ.
type RetentionMirror struct {
	db       *database.Client
	interval time.Duration
}

// * NewRetentionMirror syncs on the interval.
func NewRetentionMirror(db *database.Client, interval time.Duration) *RetentionMirror {
	return &RetentionMirror{db: db, interval: interval}
}

// * Start runs once immediately (so a deploy brings the column to the plans at boot), then on the
// * interval, until ctx ends.
func (m *RetentionMirror) Start(ctx context.Context) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	m.RunOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			slog.Info("retention mirror stopped")
			return
		case <-ticker.C:
			m.RunOnce(ctx)
		}
	}
}

// * RunOnce runs one sync. A failure is counted (PulseRetentionPurgeFailing reads the counter): the
// * readers of the column would go on cutting at retentions a plan change has since moved.
func (m *RetentionMirror) RunOnce(ctx context.Context) {
	n, err := m.db.SyncSiteRetentionMirror(ctx)
	if err != nil {
		slog.Error("retention mirror failed", "error", err, "component", "retention")
		metrics.RetentionPurgeFailures.WithLabelValues("retention_mirror").Inc()
		return
	}
	if n > 0 {
		slog.Info("retention mirror moved sites to their plan's retention", "sites", n, "component", "retention")
	}
}
