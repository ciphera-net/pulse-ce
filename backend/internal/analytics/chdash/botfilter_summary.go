package chdash

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// BotFilterHeld counts one site's held visits whose first event is in each window [starts[i], to), per verdict:
// a verdict id in ruleVerdicts (the bot filter's rules) under its own id, every other hold (the previous filter's)
// under "". The Settings page's "Kept out of your stats" (Cerberus v2, design
// an internal note §5). A hold is written once the visit is over, and the holds
// table is not fed by the event stream, so there is no watermark to wait for. As the dashboard identity, under its
// profile.
func (c *Client) BotFilterHeld(ctx context.Context, siteID string, ruleVerdicts []string, starts []time.Time, to time.Time) (out map[string][]int64, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	out = map[string][]int64{}
	if len(starts) == 0 {
		return out, nil
	}
	earliest := starts[0]
	args := []any{
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("ids", ruleVerdicts),
		clickhouse.Named("window_end", to.UTC()),
	}
	cols := make([]string, len(starts))
	for i, s := range starts {
		if s.Before(earliest) {
			earliest = s
		}
		name := fmt.Sprintf("start_%d", i)
		args = append(args, clickhouse.Named(name, s.UTC()))
		cols[i] = fmt.Sprintf("toInt64(countIf(first_at >= {%s:DateTime64(6, 'UTC')}))", name)
	}
	args = append(args, clickhouse.Named("earliest", earliest.UTC()))

	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := `
		SELECT if(has({ids:Array(String)}, toString(verdict_id)), toString(verdict_id), '') AS verdict, ` + strings.Join(cols, ", ") + `
		FROM pulse.conviction_holds FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0
		  AND first_at >= {earliest:DateTime64(6, 'UTC')} AND first_at < {window_end:DateTime64(6, 'UTC')}
		GROUP BY verdict`
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, err := c.db.QueryContext(settingsCtx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chdash: bot filter held: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var verdict string
		counts := make([]int64, len(starts))
		dest := []any{&verdict}
		for i := range counts {
			dest = append(dest, &counts[i])
		}
		if serr := rows.Scan(dest...); serr != nil {
			err = fmt.Errorf("chdash: bot filter held: scan: %w", serr)
			return nil, err
		}
		out[verdict] = counts
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: bot filter held: %w", rerr)
		return nil, err
	}
	return out, nil
}
