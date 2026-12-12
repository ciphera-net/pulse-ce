package database

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"
)

// * Places (migration 320, the Uptime module's phase 4): a check runs from the places it names, Geneva being this
// * cluster's checker and Frankfurt and Virginia workers outside it. A worker takes its place's due checks
// * (ClaimUptimePlaceWork), runs them and hands its results back (StageUptimePlaceResults); the cluster's checker records
// * them in its next tick (ClaimUptimePlaceResults), with the same code as Geneva's own checks, so every decision is
// * made in one place under one lock. internal/uptime/places.go holds the rule.

// * UptimePlaceGeneva is the place of the cluster's own checker (internal/plans.UptimePlaceGeneva, which the API's plan
// * limits name).
const UptimePlaceGeneva = "gva"

// * UptimeRemotePlaces are the places a worker runs from, and UptimeRemoteKinds the kinds a worker can run (a heartbeat
// * comes to Pulse and a domain's expiry is read from its registry: neither is checked from a place).
var (
	UptimeRemotePlaces = []string{"fra", "iad"}
	UptimeRemoteKinds  = []string{"page", "keyword", "api", "port", "dns"}
)

// * uptimePlaceResultMaxAge is how old a staged result may be when the checker comes to record it: one held longer (the
// * checker was down) is dropped, not recorded as if it were new.
const uptimePlaceResultMaxAge = 10 * time.Minute

// * UptimePlaceState is one place's state for a check: when it last answered and its own confirmed status.
type UptimePlaceState struct {
	Place      string
	AnsweredAt *time.Time
	Settled    string
}

// * GetUptimePlaceStates is every place's state for the check monitorID.
func (c *Client) GetUptimePlaceStates(ctx context.Context, monitorID string) ([]UptimePlaceState, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT place, answered_at, COALESCE(settled, '') FROM uptime_monitor_places WHERE monitor_id = $1`, monitorID)
	if err != nil {
		return nil, fmt.Errorf("get uptime place states: %w", err)
	}
	defer rows.Close()
	var states []UptimePlaceState
	for rows.Next() {
		var s UptimePlaceState
		if err := rows.Scan(&s.Place, &s.AnsweredAt, &s.Settled); err != nil {
			return nil, fmt.Errorf("get uptime place states: %w", err)
		}
		states = append(states, s)
	}
	return states, rows.Err()
}

// * SetUptimePlaceSettled keeps a place's own confirmed status after one of its checks was recorded. answeredNow moves
// * its last answer to now: Geneva answers as it records; a worker's answer was moved when its result was staged.
func (c *Client) SetUptimePlaceSettled(ctx context.Context, monitorID, place, settled string, answeredNow bool) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_monitor_places (monitor_id, place, answered_at, settled)
		VALUES ($1, $2, CASE WHEN $4 THEN NOW() END, $3)
		ON CONFLICT (monitor_id, place) DO UPDATE SET settled = EXCLUDED.settled,
			answered_at = CASE WHEN $4 THEN NOW() ELSE uptime_monitor_places.answered_at END
	`, monitorID, place, settled, answeredNow); err != nil {
		return domainSaveErr(err)
	}
	return nil
}

// * ClaimUptimePlaceWork hands a place's worker up to limit checks that name the place and are due there: never run
// * from it, or not since their interval. Taking them moves the place's schedule (claimed_at) at once, so the worker's
// * next poll does not get them again while they run; a worker that dies with them loses one check each. Paused checks,
// * the demo's sites' and the kinds a worker cannot run are never handed out.
func (c *Client) ClaimUptimePlaceWork(ctx context.Context, place string, limit int) ([]*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := fmt.Sprintf(`
		WITH due AS (
			SELECT m.id
			FROM uptime_monitors m
			LEFT JOIN uptime_monitor_places p ON p.monitor_id = m.id AND p.place = $1
			WHERE m.enabled = true
				AND m.kind = ANY($2)
				AND $1 = ANY(m.places)
				AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = m.site_id AND s.is_demo)
				AND (p.claimed_at IS NULL OR p.claimed_at + (m.check_interval_seconds * interval '1 second') <= NOW())
			ORDER BY p.claimed_at ASC NULLS FIRST
			LIMIT $3
		), claimed AS (
			INSERT INTO uptime_monitor_places (monitor_id, place, claimed_at)
			SELECT id, $1, NOW() FROM due
			ON CONFLICT (monitor_id, place) DO UPDATE SET claimed_at = NOW()
			RETURNING monitor_id
		)
		SELECT %s FROM uptime_monitors WHERE id IN (SELECT monitor_id FROM claimed)
	`, uptimeMonitorColumns)
	rows, err := c.getDB().QueryContext(ctx, query, place, pq.Array(UptimeRemoteKinds), limit)
	if err != nil {
		return nil, fmt.Errorf("claim uptime place work: %w", err)
	}
	defer rows.Close()
	var work []*UptimeMonitor
	for rows.Next() {
		m, err := scanUptimeMonitor(rows)
		if err != nil {
			return nil, fmt.Errorf("claim uptime place work: %w", err)
		}
		work = append(work, m)
	}
	return work, rows.Err()
}

// * UptimePlaceResult is one check a worker ran, as it reported it.
type UptimePlaceResult struct {
	ID             int64
	MonitorID      string
	Place          string
	CheckedAt      time.Time
	Status         string
	ResponseTimeMs *int
	StatusCode     *int
	ErrorMessage   *string
	Seen           *UptimeCheckSeen
}

// * StageUptimePlaceResults holds a worker's results until the checker records them, and moves the place's last answer
// * to each one's time. A result for a check that no longer names the place (deleted, edited, paused meanwhile) is
// * dropped, and its count left out of the answer. checked_at is the worker's clock, held to the last ten minutes and
// * never later than now.
func (c *Client) StageUptimePlaceResults(ctx context.Context, place string, results []UptimePlaceResult) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("stage uptime place results: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	kept := 0
	for _, r := range results {
		var seen []byte
		if r.Seen != nil {
			if seen, err = json.Marshal(r.Seen); err != nil {
				return 0, fmt.Errorf("stage uptime place results: seen: %w", err)
			}
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO uptime_place_results (monitor_id, place, checked_at, status, response_time_ms, status_code, error_message, seen)
			SELECT m.id, $2, LEAST(GREATEST($3::timestamptz, NOW() - $9::interval), NOW()), $4, $5, $6, $7, $8::jsonb
			FROM uptime_monitors m
			WHERE m.id = $1 AND m.enabled = true AND $2 = ANY(m.places) AND m.kind = ANY($10)
		`, r.MonitorID, place, r.CheckedAt, r.Status, r.ResponseTimeMs, r.StatusCode, truncatePtr(r.ErrorMessage, 1000), nullJSON(seen),
			pgInterval(uptimePlaceResultMaxAge), pq.Array(UptimeRemoteKinds))
		if err != nil {
			return 0, fmt.Errorf("stage uptime place results: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		kept++
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO uptime_monitor_places (monitor_id, place, answered_at)
			VALUES ($1, $2, LEAST($3::timestamptz, NOW()))
			ON CONFLICT (monitor_id, place) DO UPDATE
				SET answered_at = GREATEST(COALESCE(uptime_monitor_places.answered_at, '-infinity'), EXCLUDED.answered_at)
		`, r.MonitorID, place, r.CheckedAt); err != nil {
			return 0, fmt.Errorf("stage uptime place results: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("stage uptime place results: %w", err)
	}
	return kept, nil
}

// * ClaimUptimePlaceResults takes up to limit staged results for the checker to record, oldest first, deleting them
// * as it takes them: a crash after this loses those checks (each a missed check, never a doubled one). Results held
// * past uptimePlaceResultMaxAge are deleted and not returned.
func (c *Client) ClaimUptimePlaceResults(ctx context.Context, limit int) ([]UptimePlaceResult, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM uptime_place_results WHERE staged_at < NOW() - $1::interval`,
		pgInterval(uptimePlaceResultMaxAge)); err != nil {
		return nil, fmt.Errorf("claim uptime place results: %w", err)
	}
	rows, err := c.getDB().QueryContext(ctx, `
		DELETE FROM uptime_place_results
		WHERE id IN (SELECT id FROM uptime_place_results ORDER BY checked_at, id LIMIT $1 FOR UPDATE SKIP LOCKED)
		RETURNING id, monitor_id, place, checked_at, status, response_time_ms, status_code, error_message, seen
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("claim uptime place results: %w", err)
	}
	defer rows.Close()
	var out []UptimePlaceResult
	for rows.Next() {
		var r UptimePlaceResult
		var seen []byte
		if err := rows.Scan(&r.ID, &r.MonitorID, &r.Place, &r.CheckedAt, &r.Status, &r.ResponseTimeMs, &r.StatusCode,
			&r.ErrorMessage, &seen); err != nil {
			return nil, fmt.Errorf("claim uptime place results: %w", err)
		}
		if len(seen) > 0 {
			var s UptimeCheckSeen
			if json.Unmarshal(seen, &s) == nil {
				r.Seen = &s
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim uptime place results: %w", err)
	}
	// * RETURNING keeps no order: the checker records them in the order they were made.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CheckedAt.Equal(out[j].CheckedAt) {
			return out[i].CheckedAt.Before(out[j].CheckedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// * GetUptimeMonitorsByIDs reads the checks ids names, as the checker reads them (whatever their site).
func (c *Client) GetUptimeMonitorsByIDs(ctx context.Context, ids []string) (map[string]*UptimeMonitor, error) {
	out := make(map[string]*UptimeMonitor, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, fmt.Sprintf(`SELECT %s FROM uptime_monitors WHERE id = ANY($1::uuid[])`,
		uptimeMonitorColumns), pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("get uptime monitors by ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanUptimeMonitor(rows)
		if err != nil {
			return nil, fmt.Errorf("get uptime monitors by ids: %w", err)
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

// * truncatePtr cuts a message to at most n characters, nil kept.
func truncatePtr(s *string, n int) *string {
	if s == nil {
		return nil
	}
	t := truncateRunes(*s, n)
	return &t
}

// * nullJSON is nil for no document, so the column stays NULL.
func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// * UptimePlaceSummary is one place's own view of a check over a range, from its raw checks (migration 320): how many
// * it made, how many saw the site up or down (its own results, not the check's agreed status; "couldn't check" on
// * neither side, as the day rollups count), and its average answer time.
type UptimePlaceSummary struct {
	Place         string   `json:"place"`
	Checks        int      `json:"checks"`
	Up            int      `json:"up"`
	Failed        int      `json:"failed"`
	AvgResponseMs *float64 `json:"avg_response_ms"`
}

// * GetUptimePlaceSummaries is each place's summary of the check monitorID over [start, end), from raw checks: only
// * where raw checks are kept (the caller's hourly path). Checks kept as planned work are left out.
func (c *Client) GetUptimePlaceSummaries(ctx context.Context, monitorID string, start, end time.Time) ([]UptimePlaceSummary, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT place, COUNT(*),
			COUNT(*) FILTER (WHERE status = 'up'),
			COUNT(*) FILTER (WHERE status = 'down'),
			AVG(response_time_ms) FILTER (WHERE response_time_ms IS NOT NULL)
		FROM uptime_checks
		WHERE monitor_id = $1 AND checked_at >= $2 AND checked_at < $3
			AND COALESCE(effective_status, status) <> $4
		GROUP BY place
		ORDER BY place
	`, monitorID, start, end, EffectiveStatusMaintenance)
	if err != nil {
		return nil, fmt.Errorf("get uptime place summaries: %w", err)
	}
	defer rows.Close()
	out := []UptimePlaceSummary{}
	for rows.Next() {
		var s UptimePlaceSummary
		if err := rows.Scan(&s.Place, &s.Checks, &s.Up, &s.Failed, &s.AvgResponseMs); err != nil {
			return nil, fmt.Errorf("get uptime place summaries: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
