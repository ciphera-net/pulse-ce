package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// botFilterHeldDaysSQL counts one site's held visits by verdict and by the site-local day (or, with hourly set, hour)
// of their first event, with the page views of each visit (its stored pageview events, by session). A held visit's
// events can run past the end of the range it started in, so they are read until events_end, a day and a bit after
// it.
func botFilterHeldDaysSQL() string {
	return `
		SELECT if(has({ids:Array(String)}, toString(h.verdict_id)), toString(h.verdict_id), '') AS verdict,
		       if({hourly:UInt8} = 1, formatDateTime(toStartOfHour(h.first_at, {tz:String}), '%Y-%m-%dT%H', {tz:String}),
		          toString(toDate(h.first_at, {tz:String}))) AS bucket,
		       toInt64(count()) AS visits,
		       toInt64(sum(e.pageviews)) AS pageviews
		FROM (
			SELECT session_id, verdict_id, first_at
			FROM pulse.conviction_holds FINAL
			WHERE site_id = {site_id:UUID} AND _deleted = 0
			  AND first_at >= {start:DateTime64(6, 'UTC')} AND first_at < {end:DateTime64(6, 'UTC')}
		) AS h
		LEFT JOIN (
			-- holds-visibility-exempt: the Bots widget counts the page views of the visits the bot filter held, so it
			-- reads the held sessions on purpose (an attribution reader, as the operator console is)
			SELECT session_id, count() AS pageviews
			FROM pulse.events FINAL
			WHERE site_id = {site_id:UUID} AND _deleted = 0 AND excluded = false AND event_name = 'pageview'
			  AND timestamp >= {start:DateTime64(6, 'UTC')} AND timestamp < {events_end:DateTime64(6, 'UTC')}
			  AND session_id IN (
				SELECT session_id FROM pulse.conviction_holds FINAL
				WHERE site_id = {site_id:UUID} AND _deleted = 0
				  AND first_at >= {start:DateTime64(6, 'UTC')} AND first_at < {end:DateTime64(6, 'UTC')})
			GROUP BY session_id
		) AS e ON e.session_id = h.session_id
		GROUP BY verdict, bucket
		SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// botFilterEventsSpill is how far past a range's end a held visit's events are read: a site-local visit lasts a day
// at most, 25 hours on a DST fall-back day (the funnels' lookahead is the same 26 hours).
const botFilterEventsSpill = 26 * time.Hour

// BotFilterHeldDays reads one site's held visits whose first event is in [start, end), by verdict and site-local day,
// or hour when hourly (tz, an IANA name), with their page views: the Bots widget's visits filtered after they ended
// (Cerberus v2 ask 15, an internal note). ruleVerdicts names the verdicts that keep
// their own id; every other hold is the previous filter's and answers under "". As the dashboard identity, under its
// profile.
func (c *Client) BotFilterHeldDays(ctx context.Context, siteID, tz string, ruleVerdicts []string, start, end time.Time, hourly bool) (out []database.BotFilterHeldBucket, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	out = []database.BotFilterHeldBucket{}
	if !end.After(start) {
		return out, nil
	}
	if _, lerr := time.LoadLocation(tz); lerr != nil {
		return nil, fmt.Errorf("chdash: bot filter held days: unknown time zone %q: %w", tz, lerr)
	}
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query := botFilterHeldDaysSQL()
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, query,
		clickhouse.Named("site_id", siteID),
		clickhouse.Named("ids", ruleVerdicts),
		clickhouse.Named("tz", tz),
		clickhouse.Named("hourly", hourlyFlag(hourly)),
		clickhouse.Named("start", start.UTC()),
		clickhouse.Named("end", end.UTC()),
		clickhouse.Named("events_end", end.UTC().Add(botFilterEventsSpill)),
	)
	if qerr != nil {
		err = fmt.Errorf("chdash: bot filter held days: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r database.BotFilterHeldBucket
		if serr := rows.Scan(&r.Verdict, &r.Bucket, &r.Visits, &r.PageViews); serr != nil {
			err = fmt.Errorf("chdash: bot filter held days: scan: %w", serr)
			return nil, err
		}
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: bot filter held days: %w", rerr)
		return nil, err
	}
	return out, nil
}

// hourlyFlag is the query's {hourly:UInt8}.
func hourlyFlag(hourly bool) uint8 {
	if hourly {
		return 1
	}
	return 0
}
