package database

import (
	"context"
	"errors"
	"sync"
	"time"
)

// The path-cardinality census (PULSE-236 D4): internal/pathcardinality learns which grouped
// parents hold identifier-like children from one site's distinct source paths over the trailing
// 30 days. It read them from the Postgres primary every hour, up to a million recent pageview
// rows per site — the largest site reaches that cap on every pass. PathCensus routes the read
// under the read router's "path_cardinality" surface (CH_READ_PATH_CARDINALITY): ClickHouse when
// the surface is on, the unchanged Postgres statement otherwise or on any ClickHouse failure.
// The caller only ever builds a set from the rows, so the two engines need agree on the set, not
// on an order.

// CHPathCardinalitySurface is the CH_READ_<SURFACE> name the census registers.
const CHPathCardinalitySurface = "path_cardinality"

// PathCensusCHArm reads one site's distinct source paths on ClickHouse (PathCensusCHSQL).
type PathCensusCHArm func(ctx context.Context, siteID string, since time.Time, sampleLimit, distinctLimit int) ([]string, error)

var (
	pathCensusCHArmMu sync.RWMutex
	pathCensusCHArm   PathCensusCHArm
)

// SetPathCensusCHArm installs the ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetPathCensusCHArm(a PathCensusCHArm) {
	pathCensusCHArmMu.Lock()
	pathCensusCHArm = a
	pathCensusCHArmMu.Unlock()
}

func currentPathCensusCHArm() PathCensusCHArm {
	pathCensusCHArmMu.RLock()
	defer pathCensusCHArmMu.RUnlock()
	return pathCensusCHArm
}

var errPathCensusCHUnconfigured = errors.New("path census: no ClickHouse arm installed")

// PathCensusSQL is the census on Postgres, unchanged from internal/pathcardinality: the newest
// sampleLimit visible pageviews since the cutoff (a backward scan of idx_events_visible that can
// stop early — a bare DISTINCT … LIMIT cannot), then their distinct source paths, capped.
// COALESCE(raw_path, path) is the effective source path pagerules.Reprocessor.Run uses: raw_path
// holds the pre-grouping path whenever a rule already grouped it.
func PathCensusSQL() string {
	return `
		-- cerberus-visibility-exempt: a cardinality census over PATH SHAPES for a grouping
		-- decision, never a traffic count — excluded/convicted rows are dropped because their
		-- paths are not a customer-visible page and must not steer what gets grouped.
		SELECT DISTINCT source_path FROM (
			SELECT COALESCE(raw_path, path) AS source_path
			FROM events
			WHERE site_id = $1 AND event_name = 'pageview' AND excluded = false AND cerberus_verdict_id IS NULL` + HeldSessionsExcludedPG("events.") + `
			  AND timestamp >= $2
			ORDER BY timestamp DESC
			LIMIT $3
		) sampled
		LIMIT $4
	`
}

// PathCensusCHSQL is PathCensusSQL on the ClickHouse mirror: the same visible-pageview scope
// (plus the mirror's tombstone filter), the same newest-first sample, the same distinct cap.
func PathCensusCHSQL() string {
	return `
	SELECT DISTINCT source_path FROM (
		SELECT coalesce(raw_path, path) AS source_path
		FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND event_name = 'pageview'
			AND excluded = false` + MarkedRowsExcludedCH("") + HeldSessionsExcludedCH("", HoldsScopeSite) + `
			AND timestamp >= {since:DateTime64(6)}
		ORDER BY timestamp DESC
		LIMIT {sample_n:UInt32}
	)
	LIMIT {distinct_n:UInt32}
	SETTINGS do_not_merge_across_partitions_select_final = 1`
}

// PathCensus returns one site's distinct source paths over its newest sampleLimit visible
// pageviews since `since`, at most distinctLimit of them. Routed: tag ctx with
// CHPathCardinalitySurface (analytics.WithSurface) for the read router to consider ClickHouse.
func (c *Client) PathCensus(ctx context.Context, siteID string, since time.Time, sampleLimit, distinctLimit int) ([]string, error) {
	return routeRead(ctx,
		func(ctx context.Context) ([]string, error) {
			return c.pathCensusPG(ctx, siteID, since, sampleLimit, distinctLimit)
		},
		func(ctx context.Context) ([]string, error) {
			arm := currentPathCensusCHArm()
			if arm == nil {
				return nil, errPathCensusCHUnconfigured
			}
			return arm(ctx, siteID, since, sampleLimit, distinctLimit)
		})
}

func (c *Client) pathCensusPG(ctx context.Context, siteID string, since time.Time, sampleLimit, distinctLimit int) ([]string, error) {
	rows, err := c.GetDB().QueryContext(ctx, PathCensusSQL(), siteID, since, sampleLimit, distinctLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
