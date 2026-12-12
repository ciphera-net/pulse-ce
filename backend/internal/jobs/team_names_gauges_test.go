package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

type fakeTeamNamesCounter struct {
	counts database.TeamNamesCounts
	err    error
}

func (f fakeTeamNamesCounter) TeamNamesCounts(context.Context) (database.TeamNamesCounts, error) {
	return f.counts, f.err
}

// The gauges carry the counts, and a failed read keeps the last values: a zero would read as "the tables
// were emptied".
func TestTeamNamesGaugesFollowTheCountsAndSurviveAFailedRead(t *testing.T) {
	refreshTeamNamesGauges(context.Background(), fakeTeamNamesCounter{counts: database.TeamNamesCounts{
		Keys: 3, Rows: 6, KeptRows: 2, EmailRows: 5, EmailKeptRows: 1}})
	refreshTeamNamesGauges(context.Background(), fakeTeamNamesCounter{err: errors.New("database unavailable")})
	for name, c := range map[string]struct{ got, want float64 }{
		"pulse_team_names_keys":       {testutil.ToFloat64(metrics.TeamNamesKeys), 3},
		"pulse_team_names_rows":       {testutil.ToFloat64(metrics.TeamNamesRows), 6},
		"pulse_team_names_kept_rows":  {testutil.ToFloat64(metrics.TeamNamesKeptRows), 2},
		"pulse_team_emails_rows":      {testutil.ToFloat64(metrics.TeamEmailsRows), 5},
		"pulse_team_emails_kept_rows": {testutil.ToFloat64(metrics.TeamEmailsKeptRows), 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}
}
