package journeys

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// chWriteFor is writeDayCH for one computed day, as the database.JourneyDayWrite CommitFlowDay /
// ReplaceFlowDay run under the site's Journeys lock, after taking it and before recording the day
// complete.
func chWriteFor(siteID string, day time.Time, flows []database.SessionFlowRecord, transitions map[database.TransitionKey]int) database.JourneyDayWrite {
	return func(ctx context.Context) error { return writeDayCH(ctx, siteID, day, flows, transitions) }
}

// writeDayCH writes one computed day to the Journeys store on ClickHouse (PUL-17) — the only store
// of a site's Journeys since the Postgres session_flows / path_transitions were retired. Both
// producers run it inside the transaction that then records the day complete in journey_day_state,
// under the site's Journeys lock — processDay through CommitFlowDay, RebuildRange through
// ReplaceFlowDay — and stop on its error: the completion row is not written, so the forward
// aggregator offers the same day again next cycle (and stops that site's queue meanwhile,
// aggregator.go's worker), and a rebuild returns the error to its caller. A ClickHouse outage
// therefore delays Journeys; it never records a day complete that is not stored.
//
// With no writer installed it fails with chjourneys.ErrNoWriter: there is nowhere the day could go,
// and recording it complete would make the forward aggregator skip it for good once a writer is
// installed. (cmd/server starts the forward aggregator only with a writer, and RebuildRange skips
// without one, so production never reaches this error.)
func writeDayCH(ctx context.Context, siteID string, day time.Time, flows []database.SessionFlowRecord, transitions map[database.TransitionKey]int) error {
	w := chjourneys.CurrentWriter()
	if w == nil {
		return fmt.Errorf("journeys: write %s: %w", day.Format("2006-01-02"), chjourneys.ErrNoWriter)
	}
	if err := w.WriteDay(ctx, siteID, day, flows, transitions); err != nil {
		metrics.JourneysCHWriteFailures.Inc()
		return fmt.Errorf("journeys: clickhouse write %s: %w", day.Format("2006-01-02"), err)
	}
	return nil
}
