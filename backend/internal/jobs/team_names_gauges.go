package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// teamNamesGaugeInterval is how often the team-names gauges are re-read. Each read is one statement of
// five counts over three small tables; every replica runs its own, so a dashboard takes the max.
const teamNamesGaugeInterval = 5 * time.Minute

type teamNamesCounter interface {
	TeamNamesCounts(ctx context.Context) (database.TeamNamesCounts, error)
}

// StartTeamNamesGauges keeps pulse_team_names_keys, _rows and _kept_rows, and pulse_team_emails_rows and
// _kept_rows, current: once at start, then every teamNamesGaugeInterval until ctx ends. The counts are the
// only thing it reads.
func StartTeamNamesGauges(ctx context.Context, store teamNamesCounter) {
	refreshTeamNamesGauges(ctx, store)
	t := time.NewTicker(teamNamesGaugeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			refreshTeamNamesGauges(ctx, store)
		}
	}
}

// refreshTeamNamesGauges sets the five gauges, or keeps the last values when the read fails: a stale
// count is better than a zero that reads as "the tables were emptied".
func refreshTeamNamesGauges(ctx context.Context, store teamNamesCounter) {
	n, err := store.TeamNamesCounts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("team names gauges: count failed; keeping the last values", "error", err)
		}
		return
	}
	metrics.TeamNamesKeys.Set(float64(n.Keys))
	metrics.TeamNamesRows.Set(float64(n.Rows))
	metrics.TeamNamesKeptRows.Set(float64(n.KeptRows))
	metrics.TeamEmailsRows.Set(float64(n.EmailRows))
	metrics.TeamEmailsKeptRows.Set(float64(n.EmailKeptRows))
}
