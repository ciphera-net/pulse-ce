package database

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
)

// ─── Site discovery on ClickHouse (cut gate 9b, and the page_daily aggregator's) ──────────────────
//
// Journeys' producer schedules every site with at least one event, ever; the page_daily aggregator
// and the rollup writer every site with an event in their recompute window. All three read Postgres
// `events`, which receives nothing after the ingest cut: a site created after it would never be
// scheduled, and the aggregator and the writer would find no site at all and stop writing page_daily
// and confirming funnel days. DiscoverSites answers the same question from ClickHouse pulse.events,
// routed under the producer's own surface (CH_READ_JOURNEYS, CH_READ_PAGE_DAILY,
// CH_READ_ROLLUP_DISCOVERY), so it follows that flag before the cut and is ClickHouse's alone after it.

// CHRollupDiscoverySurface routes the rollup writer's site discovery (internal/aggregator
// rollup_writer.go, CH_READ_ROLLUP_DISCOVERY): which sites' today, yesterday and day before the writer
// considers on every pass. It is its own surface rather than the funnels kind's day read
// (CH_READ_FUNNEL_DAILY) because the writer discovers once for every registered kind, and its own flag
// so it can be switched (and watched in shadow) before the ingest cut, which requires it on: after the
// cut the writer keeps running the funnels kind, and a discovery left on Postgres `events` would find
// no site and stop confirming funnel days.
const CHRollupDiscoverySurface = "rollup_discovery"

// EventSitesCHArm returns the ids of every site with at least one stored event row in ClickHouse,
// timestamped in [from, to) — or ever when both are zero (chdash.Client.EventSiteIDsCH). Installed at
// boot (SetEventSitesCHArm) because this package cannot import the ClickHouse client.
type EventSitesCHArm func(ctx context.Context, from, to time.Time) (map[string]bool, error)

var (
	eventSitesCHArmMu sync.RWMutex
	eventSitesCHArm   EventSitesCHArm
)

// SetEventSitesCHArm installs the ClickHouse site discovery (cmd/server at boot). nil uninstalls.
func SetEventSitesCHArm(a EventSitesCHArm) {
	eventSitesCHArmMu.Lock()
	eventSitesCHArm = a
	eventSitesCHArmMu.Unlock()
}

var errEventSitesCHUnconfigured = errors.New("event sites: no ClickHouse arm installed")

// EventSiteIDsCH is the installed ClickHouse arm's answer: every site id with a stored event in
// [from, to) (ever when both are zero).
func EventSiteIDsCH(ctx context.Context, from, to time.Time) (map[string]bool, error) {
	eventSitesCHArmMu.RLock()
	arm := eventSitesCHArm
	eventSitesCHArmMu.RUnlock()
	if arm == nil {
		return nil, errEventSitesCHUnconfigured
	}
	return arm(ctx, from, to)
}

// DiscoverSites is a producer's site discovery, routed under surface: pgLeaf (the producer's own
// Postgres probe) when the surface is off; on, every row of `sites` (unfiltered, in the order Postgres
// returns them, as the probes read them) whose id has a stored event in [from, to) — ever when both
// are zero. A site ClickHouse still holds rows for but `sites` no longer has (its rows wait for the
// deletion worker) is not returned, as the foreign key guarantees on Postgres.
func (c *Client) DiscoverSites(ctx context.Context, surface string, from, to time.Time, pgLeaf func(context.Context) ([]string, error)) ([]string, error) {
	return routeRead(analytics.WithSurface(ctx, surface), pgLeaf, func(ctx context.Context) ([]string, error) {
		withEvents, err := EventSiteIDsCH(ctx, from, to)
		if err != nil {
			return nil, err
		}
		rows, err := c.getDB().QueryContext(ctx, `SELECT id FROM sites`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var active []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			if withEvents[id] {
				active = append(active, id)
			}
		}
		return active, rows.Err()
	})
}
