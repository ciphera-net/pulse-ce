package database

import (
	"context"
	"fmt"
	"time"
)

// The Postgres half of the Bots widget (Cerberus v2 ask 15, an internal note): page
// views the bot filter turned away as they arrived, and the page views the previous filter still keeps out, by
// site-local day over a range. The visits it filtered once they were over are read from ClickHouse
// (chdash.Client.BotFilterHeldDays).
//
// 🔑 The site-local day is cut in Postgres (AT TIME ZONE, then date_trunc), as GetSiteIngestDrops does, so a day is
// the site's own midnight to midnight across a DST change. site_ingest_drops keeps hourly UTC buckets for 90 days
// (INGEST_DROP_RETENTION_DAYS): a range that starts earlier counts only what the buckets still hold, and the caller
// says so.

// BotFilterTurnedAwayDay is the page views one drop reason (bot_<rule>) turned away in one site-local bucket.
type BotFilterTurnedAwayDay struct {
	Reason string
	// Bucket is the site-local day, YYYY-MM-DD, or with hourly buckets the hour, YYYY-MM-DDTHH.
	Bucket    string
	PageViews int64
}

// BotFilterHeldBucket is the visits one verdict held whose first event fell in one site-local bucket, and the page
// views those visits had (chdash.Client.BotFilterHeldDays reads it).
type BotFilterHeldBucket struct {
	// Verdict is a verdict id from the caller's list (the bot filter's rules and its manual holds), or "" for every
	// other hold (the previous filter's).
	Verdict string
	// Bucket is the site-local day, YYYY-MM-DD, or with hourly buckets the hour, YYYY-MM-DDTHH.
	Bucket    string
	Visits    int64
	PageViews int64
}

// botFilterBucketPG is the Postgres format of a site-local bucket: the day, or the hour on a one-day range.
func botFilterBucketPG(hourly bool) (unit, format string) {
	if hourly {
		return "hour", `YYYY-MM-DD"T"HH24`
	}
	return "day", "YYYY-MM-DD"
}

// BotFilterTurnedAwayDays reads one site's page views turned away by the bot filter's request rules in [start, end),
// by reason and site-local day, or hour when hourly (tz, an IANA name; an unknown name is an error, never a silent
// UTC).
func (c *Client) BotFilterTurnedAwayDays(ctx context.Context, siteID, tz string, start, end time.Time, hourly bool) ([]BotFilterTurnedAwayDay, error) {
	out := []BotFilterTurnedAwayDay{}
	if !end.After(start) {
		return out, nil
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("bot filter turned away days: unknown time zone %q: %w", tz, err)
	}
	ctx, cancel := context.WithTimeout(ctx, botFilterSummaryTimeout)
	defer cancel()
	unit, format := botFilterBucketPG(hourly)
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT reason,
		       to_char(date_trunc($5, bucket_hour AT TIME ZONE $2), $6) AS local_bucket,
		       SUM(drops)::bigint
		FROM site_ingest_drops
		WHERE site_id = $1 AND reason LIKE 'bot\_%' AND bucket_hour >= $3 AND bucket_hour < $4
		GROUP BY reason, local_bucket`, siteID, tz, start.UTC(), end.UTC(), unit, format)
	if err != nil {
		return nil, fmt.Errorf("bot filter turned away days: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r BotFilterTurnedAwayDay
		if err := rows.Scan(&r.Reason, &r.Bucket, &r.PageViews); err != nil {
			return nil, fmt.Errorf("bot filter turned away days: scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bot filter turned away days: %w", err)
	}
	return out, nil
}

// BotFilterEarlierPageviewDays reads the page views the previous filter still keeps out of one site's numbers
// (quarantined_events not restored, by when they were quarantined) in [start, end), by site-local day, or hour when
// hourly. It stops adding any once the bot filter judges ingest; the table goes with PR 3 of Cerberus v2 (PUL-100), and
// this read with it.
func (c *Client) BotFilterEarlierPageviewDays(ctx context.Context, siteID, tz string, start, end time.Time, hourly bool) (map[string]int64, error) {
	out := map[string]int64{}
	if !end.After(start) {
		return out, nil
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("bot filter earlier page view days: unknown time zone %q: %w", tz, err)
	}
	ctx, cancel := context.WithTimeout(ctx, botFilterSummaryTimeout)
	defer cancel()
	unit, format := botFilterBucketPG(hourly)
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT to_char(date_trunc($5, quarantined_at AT TIME ZONE $2), $6) AS local_bucket, count(*)::bigint
		FROM quarantined_events
		WHERE site_id = $1 AND restored_at IS NULL AND event_name = 'pageview'
		  AND quarantined_at >= $3 AND quarantined_at < $4
		GROUP BY local_bucket`, siteID, tz, start.UTC(), end.UTC(), unit, format)
	if err != nil {
		return nil, fmt.Errorf("bot filter earlier page view days: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var n int64
		if err := rows.Scan(&day, &n); err != nil {
			return nil, fmt.Errorf("bot filter earlier page view days: scan: %w", err)
		}
		out[day] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bot filter earlier page view days: %w", err)
	}
	return out, nil
}
