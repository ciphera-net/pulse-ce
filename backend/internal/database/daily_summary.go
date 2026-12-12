package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The daily summary's queries (internal/jobs/daily_summary_job.go, migration 282). Its site list is the weekly
// summary's, ListWeeklySummarySites: the same demo fence and the same deleted-site exclusion, so there is one
// definition of a site the summaries may report on.

// Daily summary statuses (daily_summaries.status).
const (
	DailySummaryClaimed = "claimed"
	DailySummarySent    = "sent"
	DailySummaryQuiet   = "quiet"
	DailySummaryMissed  = "missed"
	DailySummaryFailed  = "failed"
)

// DailySummaryRow is one workspace's day as the job recorded it.
type DailySummaryRow struct {
	OrganizationID string
	Day            time.Time // the day summarised, a civil date at UTC midnight
	Status         string
	ClaimedAt      time.Time
}

// ListDailySummaries returns the rows for days on or after from.
func (c *Client) ListDailySummaries(ctx context.Context, from time.Time) ([]DailySummaryRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, day, status, claimed_at
		FROM daily_summaries
		WHERE day >= $1::date
	`, from.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list daily summaries: %w", err)
	}
	defer rows.Close()
	var out []DailySummaryRow
	for rows.Next() {
		var r DailySummaryRow
		if err := rows.Scan(&r.OrganizationID, &r.Day, &r.Status, &r.ClaimedAt); err != nil {
			return nil, fmt.Errorf("list daily summaries: scan: %w", err)
		}
		r.Day = time.Date(r.Day.Year(), r.Day.Month(), r.Day.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimDailySummary claims a workspace's day for this pass: true when the row was created, or when it was left
// `claimed` before staleBefore by a pass that never finished. Any other row (finished, or claimed recently by the other
// replica) answers false and the pass leaves the workspace alone.
func (c *Client) ClaimDailySummary(ctx context.Context, orgID string, day, now, staleBefore time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var got string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO daily_summaries (organization_id, day, status, claimed_at)
		VALUES ($1, $2::date, 'claimed', $3)
		ON CONFLICT (organization_id, day) DO UPDATE SET claimed_at = EXCLUDED.claimed_at
		WHERE daily_summaries.status = 'claimed' AND daily_summaries.claimed_at < $4
		RETURNING organization_id
	`, orgID, day.Format("2006-01-02"), now, staleBefore).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim daily summary: %w", err)
	}
	return true, nil
}

// FinishDailySummary records what came of a claimed day: sent, quiet, failed, or missed (the send window closed on it),
// with the number of sites in the email and of the people it was addressed to. Only a `claimed` row moves, so a
// finished day is never rewritten.
func (c *Client) FinishDailySummary(ctx context.Context, orgID string, day time.Time, status string, sites, recipients int, now time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE daily_summaries SET status = $3, sites = $4, recipients = $5, finished_at = $6
		WHERE organization_id = $1 AND day = $2::date AND status = 'claimed'
	`, orgID, day.Format("2006-01-02"), status, sites, recipients, now)
	if err != nil {
		return fmt.Errorf("finish daily summary: %w", err)
	}
	return nil
}
