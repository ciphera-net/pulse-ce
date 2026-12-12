package chdash

import (
	"context"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// eventSiteIDsSQL lists every site with at least one stored row in pulse.events (in [from, to) when
// bounded): the producers' site discovery (database.DiscoverSites, cut gate 9b), the ClickHouse twin
// of their per-site `SELECT EXISTS (SELECT 1 FROM events WHERE site_id = $1 …)` probes.
//
// No FINAL, on purpose: discovery picks which SITES to process, and the failure it must never have
// is dropping one (a site whose flows are never computed). Without FINAL the answer is a superset of
// FINAL's: a lightweight-deleted row (retention, a whole-site delete, a reset) is masked either way,
// and the only extra site is one whose every row has a newer tombstone version not yet merged over
// it — which costs the producer one empty day, never a missing one. site_id is the sorting key's
// first column, so the scan reads two narrow columns; no watermark wait (a site whose first rows
// have not landed yet is found by the next hourly run).
const eventSiteIDsSQL = `SELECT DISTINCT toString(site_id) FROM pulse.events WHERE _deleted = 0`

// eventSiteIDsWindowSQL bounds it to [from, to).
const eventSiteIDsWindowSQL = eventSiteIDsSQL + ` AND timestamp >= {from:DateTime64(6, 'UTC')} AND timestamp < {to:DateTime64(6, 'UTC')}`

// EventSiteIDsCH returns the ids of every site with at least one stored event in [from, to), or ever
// when both are zero.
func (c *Client) EventSiteIDsCH(ctx context.Context, from, to time.Time) (sites map[string]bool, err error) {
	defer func() { c.recordQueryAvailability(err) }()
	driverCtx, cancel := clampedExecutionCtx(ctx)
	defer cancel()
	settingsCtx := withQuerySettings(driverCtx, c.maxQueryMemoryBytes, c.maxQueryThreads)
	query, args := eventSiteIDsSQL, []any(nil)
	if !from.IsZero() || !to.IsZero() {
		query, args = eventSiteIDsWindowSQL, []any{clickhouse.Named("from", from.UTC()), clickhouse.Named("to", to.UTC())}
	}
	if secs := chMaxExecutionTimeSeconds(ctx); secs > 0 {
		query = appendMaxExecutionTime(query, secs)
	}
	rows, qerr := c.db.QueryContext(settingsCtx, query, args...)
	if qerr != nil {
		err = fmt.Errorf("chdash: event site ids: %w", qerr)
		return nil, err
	}
	defer rows.Close()
	sites = map[string]bool{}
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			err = fmt.Errorf("chdash: event site ids: scan: %w", serr)
			return nil, err
		}
		sites[id] = true
	}
	if rerr := rows.Err(); rerr != nil {
		err = fmt.Errorf("chdash: event site ids: %w", rerr)
		return nil, err
	}
	return sites, nil
}

// EventSitesCHArm adapts EventSiteIDsCH to database.EventSitesCHArm, each call bounded by timeout.
func (c *Client) EventSitesCHArm(timeout time.Duration) database.EventSitesCHArm {
	return func(ctx context.Context, from, to time.Time) (map[string]bool, error) {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.EventSiteIDsCH(cctx, from, to)
	}
}
