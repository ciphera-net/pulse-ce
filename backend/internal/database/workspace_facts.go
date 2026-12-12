package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// The numbers behind the last segment facts (migration 261; plan
// an internal note, "The last segment facts"): each is measured by the
// component that already owns it and kept here so the lifecycle feed, a Postgres-only pass, can read it
// (ListSegmentFacts). Caches, not records: the next pass rebuilds a row, and a workspace that no longer exists cannot
// get one (the writes insert only for an existing workspace; the foreign key removes its rows with it).

// RecordWorkspaceUsage stores the usage checker's measurement of a workspace: its billing window, the pageviews in
// it and the plan limit. Nothing is written for a workspace that does not exist (a billing row can outlive its
// workspace), and nothing for a limit that is not positive (no percentage exists then).
func (c *Client) RecordWorkspaceUsage(ctx context.Context, orgID string, windowStart, windowEnd time.Time, pageviews, planLimit int64, measuredAt time.Time) error {
	if planLimit <= 0 || pageviews < 0 {
		return nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO workspace_usage (organization_id, window_start, window_end, pageviews, plan_limit, measured_at)
		SELECT o.id, $2, $3, $4, $5, $6 FROM organizations o WHERE o.id = $1
		ON CONFLICT (organization_id) DO UPDATE
		   SET window_start = EXCLUDED.window_start, window_end = EXCLUDED.window_end, pageviews = EXCLUDED.pageviews,
		       plan_limit = EXCLUDED.plan_limit, measured_at = EXCLUDED.measured_at`,
		orgID, windowStart, windowEnd, pageviews, planLimit, measuredAt); err != nil {
		return fmt.Errorf("record workspace usage: %w", err)
	}
	return nil
}

// WorkspaceUsage is the usage checker's last measurement of a workspace, as RecordWorkspaceUsage stored it.
type WorkspaceUsage struct {
	WindowStart time.Time
	WindowEnd   time.Time
	Pageviews   int64
	PlanLimit   int64
	MeasuredAt  time.Time
}

// ListWorkspaceUsage reads the usage checker's last measurement of each listed workspace, in one query. A workspace
// with no row is absent from the map: never measured, because it was created since the last pass or it holds the demo
// site (the checker measures every other team since 28-11-2026, a team with no site included). The rows are a cache
// the next pass rebuilds; which window a row describes is the caller's to compare with the workspace's current one.
func (c *Client) ListWorkspaceUsage(ctx context.Context, orgIDs []string) (map[string]WorkspaceUsage, error) {
	out := make(map[string]WorkspaceUsage, len(orgIDs))
	if len(orgIDs) == 0 {
		return out, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, window_start, window_end, pageviews, plan_limit, measured_at
		  FROM workspace_usage
		 WHERE organization_id = ANY($1::uuid[])`, pq.Array(orgIDs))
	if err != nil {
		return nil, fmt.Errorf("list workspace usage: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var u WorkspaceUsage
		if err := rows.Scan(&id, &u.WindowStart, &u.WindowEnd, &u.Pageviews, &u.PlanLimit, &u.MeasuredAt); err != nil {
			return nil, fmt.Errorf("list workspace usage: scan: %w", err)
		}
		out[id] = u
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workspace usage: %w", err)
	}
	return out, nil
}

// RecordWorkspaceTraffic stores a workspace's pageviews and custom events over its live sites' last 30 days.
// Nothing is written for a workspace that does not exist.
func (c *Client) RecordWorkspaceTraffic(ctx context.Context, orgID string, pageviews, customEvents int64, measuredAt time.Time) error {
	if pageviews < 0 || customEvents < 0 {
		return fmt.Errorf("record workspace traffic: negative count (%d pageviews, %d custom events)", pageviews, customEvents)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO workspace_traffic (organization_id, pageviews_30d, custom_events_30d, measured_at)
		SELECT o.id, $2, $3, $4 FROM organizations o WHERE o.id = $1
		ON CONFLICT (organization_id) DO UPDATE
		   SET pageviews_30d = EXCLUDED.pageviews_30d, custom_events_30d = EXCLUDED.custom_events_30d,
		       measured_at = EXCLUDED.measured_at`,
		orgID, pageviews, customEvents, measuredAt); err != nil {
		return fmt.Errorf("record workspace traffic: %w", err)
	}
	return nil
}

// RecordWorkspaceReach stores Iris's answer to "whose members does Pulse's email not reach": unreachable maps a
// workspace id to its count, and EVERY existing workspace gets a row in the same statement (0 when it is not in the
// answer), so a measured zero and no measurement stay different. Ids Iris names that are not workspaces are ignored.
func (c *Client) RecordWorkspaceReach(ctx context.Context, unreachable map[string]int, measuredAt time.Time) error {
	ids := make([]string, 0, len(unreachable))
	counts := make([]int64, 0, len(unreachable))
	for id, n := range unreachable {
		if n < 0 {
			return fmt.Errorf("record workspace reach: negative count %d for %s", n, id)
		}
		ids = append(ids, id)
		counts = append(counts, int64(n))
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO workspace_reach (organization_id, members_unreachable, measured_at)
		SELECT o.id, COALESCE(u.n, 0), $3
		  FROM organizations o
		  LEFT JOIN unnest($1::text[], $2::bigint[]) AS u(id, n) ON u.id = o.id::text
		ON CONFLICT (organization_id) DO UPDATE
		   SET members_unreachable = EXCLUDED.members_unreachable, measured_at = EXCLUDED.measured_at`,
		pq.Array(ids), pq.Array(counts), measuredAt); err != nil {
		return fmt.Errorf("record workspace reach: %w", err)
	}
	return nil
}

// WorkspaceTrafficMeasured is when each workspace's traffic was last measured, keyed by workspace id; a workspace
// never measured is absent. The daily pass decides per workspace (level-triggered from the table, so a restart neither
// skips nor repeats a day, and a workspace a pass could not measure is due again an hour later, not a day later).
func (c *Client) WorkspaceTrafficMeasured(ctx context.Context) (map[string]time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `SELECT organization_id, measured_at FROM workspace_traffic`)
	if err != nil {
		return nil, fmt.Errorf("workspace traffic measured: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var org string
		var at time.Time
		if err := rows.Scan(&org, &at); err != nil {
			return nil, fmt.Errorf("workspace traffic measured: scan: %w", err)
		}
		out[org] = at
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("workspace traffic measured: %w", err)
	}
	return out, nil
}

// WorkspaceReachMeasuredAt is when Iris's reach answer was last stored, nil before the first. One read answers for
// every workspace (RecordWorkspaceReach writes them all at once), so its newest row is the whole answer's age.
func (c *Client) WorkspaceReachMeasuredAt(ctx context.Context) (*time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var at sql.NullTime
	if err := c.getDB().QueryRowContext(ctx, `SELECT max(measured_at) FROM workspace_reach`).Scan(&at); err != nil {
		return nil, fmt.Errorf("workspace reach measured at: %w", err)
	}
	return nullTimePtr(at), nil
}
