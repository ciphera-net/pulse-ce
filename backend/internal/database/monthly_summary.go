package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The monthly summary's queries (internal/jobs/monthly_summary_job.go, migration 266). Its site list is the weekly
// summary's, ListWeeklySummarySites: the same demo fence and the same deleted-site exclusion, so there is one
// definition of a site the summaries may report on.

// Monthly summary statuses (monthly_summaries.status).
const (
	MonthlySummaryClaimed = "claimed"
	MonthlySummarySent    = "sent"
	MonthlySummaryQuiet   = "quiet"
	MonthlySummaryMissed  = "missed"
	MonthlySummaryFailed  = "failed"
)

// MonthlySummaryRow is one workspace's month as the job recorded it.
type MonthlySummaryRow struct {
	OrganizationID string
	MonthStart     time.Time // the month's first day, a civil date at UTC midnight
	Status         string
	ClaimedAt      time.Time
}

// ListMonthlySummaries returns the rows for months starting on or after from.
func (c *Client) ListMonthlySummaries(ctx context.Context, from time.Time) ([]MonthlySummaryRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, month_start, status, claimed_at
		FROM monthly_summaries
		WHERE month_start >= $1::date
	`, from.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list monthly summaries: %w", err)
	}
	defer rows.Close()
	var out []MonthlySummaryRow
	for rows.Next() {
		var r MonthlySummaryRow
		if err := rows.Scan(&r.OrganizationID, &r.MonthStart, &r.Status, &r.ClaimedAt); err != nil {
			return nil, fmt.Errorf("list monthly summaries: scan: %w", err)
		}
		r.MonthStart = time.Date(r.MonthStart.Year(), r.MonthStart.Month(), r.MonthStart.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimMonthlySummary claims a workspace's month for this pass: true when the row was created, or when it was left
// `claimed` before staleBefore by a pass that never finished. Any other row (finished, or claimed recently by the
// other replica) answers false and the pass leaves the workspace alone.
func (c *Client) ClaimMonthlySummary(ctx context.Context, orgID string, month, now, staleBefore time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var got string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO monthly_summaries (organization_id, month_start, status, claimed_at)
		VALUES ($1, $2::date, 'claimed', $3)
		ON CONFLICT (organization_id, month_start) DO UPDATE SET claimed_at = EXCLUDED.claimed_at
		WHERE monthly_summaries.status = 'claimed' AND monthly_summaries.claimed_at < $4
		RETURNING organization_id
	`, orgID, month.Format("2006-01-02"), now, staleBefore).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim monthly summary: %w", err)
	}
	return true, nil
}

// FinishMonthlySummary records what came of a claimed month: sent, quiet, failed, or missed (the send window closed on
// it), with the number of sites in the email. Only a `claimed` row moves, so a finished month is never rewritten.
func (c *Client) FinishMonthlySummary(ctx context.Context, orgID string, month time.Time, status string, sites int, now time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE monthly_summaries SET status = $3, sites = $4, finished_at = $5
		WHERE organization_id = $1 AND month_start = $2::date AND status = 'claimed'
	`, orgID, month.Format("2006-01-02"), status, sites, now)
	if err != nil {
		return fmt.Errorf("finish monthly summary: %w", err)
	}
	return nil
}
