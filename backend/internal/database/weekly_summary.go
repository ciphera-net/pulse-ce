package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The weekly summary's queries (internal/jobs/weekly_summary_job.go, migration 249).

// Weekly summary statuses (weekly_summaries.status).
const (
	WeeklySummaryClaimed = "claimed"
	WeeklySummarySent    = "sent"
	WeeklySummaryQuiet   = "quiet"
	WeeklySummaryMissed  = "missed"
	WeeklySummaryFailed  = "failed"
)

// WeeklySummaryRow is one workspace's week as the job recorded it.
type WeeklySummaryRow struct {
	OrganizationID string
	WeekStart      time.Time // the Monday, a civil date at UTC midnight
	Status         string
	ClaimedAt      time.Time
}

// ListWeeklySummarySites returns every site the weekly summary may report on: in a workspace, not deleted, and not
// the demo site, whose data is generated and whose workspace's one member is a real account (the demo fence, as
// every job that reads a site's data and tells somebody). Ordered by workspace, then oldest first: a workspace's
// first site is its oldest, whose timezone sets the send time (ruling W6).
func (c *Client) ListWeeklySummarySites(ctx context.Context) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+siteColumns+`
		FROM sites
		WHERE organization_id IS NOT NULL AND deleted_at IS NULL AND NOT is_demo
		ORDER BY organization_id, created_at, id
	`)
	if err != nil {
		return nil, fmt.Errorf("list weekly summary sites: %w", err)
	}
	defer rows.Close()
	var sites []*Site
	for rows.Next() {
		s, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list weekly summary sites: scan: %w", err)
		}
		sites = append(sites, s)
	}
	return sites, rows.Err()
}

// ListWeeklySummaries returns the rows for weeks starting on or after from.
func (c *Client) ListWeeklySummaries(ctx context.Context, from time.Time) ([]WeeklySummaryRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, week_start, status, claimed_at
		FROM weekly_summaries
		WHERE week_start >= $1::date
	`, from.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list weekly summaries: %w", err)
	}
	defer rows.Close()
	var out []WeeklySummaryRow
	for rows.Next() {
		var r WeeklySummaryRow
		if err := rows.Scan(&r.OrganizationID, &r.WeekStart, &r.Status, &r.ClaimedAt); err != nil {
			return nil, fmt.Errorf("list weekly summaries: scan: %w", err)
		}
		r.WeekStart = time.Date(r.WeekStart.Year(), r.WeekStart.Month(), r.WeekStart.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimWeeklySummary claims a workspace's week for this pass: true when the row was created, or when it was left
// `claimed` before staleBefore by a pass that never finished. Any other row (finished, or claimed recently by the
// other replica) answers false and the pass leaves the workspace alone.
func (c *Client) ClaimWeeklySummary(ctx context.Context, orgID string, week, now, staleBefore time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var got string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO weekly_summaries (organization_id, week_start, status, claimed_at)
		VALUES ($1, $2::date, 'claimed', $3)
		ON CONFLICT (organization_id, week_start) DO UPDATE SET claimed_at = EXCLUDED.claimed_at
		WHERE weekly_summaries.status = 'claimed' AND weekly_summaries.claimed_at < $4
		RETURNING organization_id
	`, orgID, week.Format("2006-01-02"), now, staleBefore).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim weekly summary: %w", err)
	}
	return true, nil
}

// FinishWeeklySummary records what came of a claimed week: sent, quiet, failed, or missed (the send window closed on
// it), with the number of sites in the email. Only a `claimed` row moves, so a finished week is never rewritten.
func (c *Client) FinishWeeklySummary(ctx context.Context, orgID string, week time.Time, status string, sites int, now time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE weekly_summaries SET status = $3, sites = $4, finished_at = $5
		WHERE organization_id = $1 AND week_start = $2::date AND status = 'claimed'
	`, orgID, week.Format("2006-01-02"), status, sites, now)
	if err != nil {
		return fmt.Errorf("finish weekly summary: %w", err)
	}
	return nil
}
