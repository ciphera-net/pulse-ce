package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The yearly summary's queries (internal/jobs/yearly_summary_job.go, migration 280). Its site list is the weekly
// summary's, ListWeeklySummarySites: the same demo fence and the same deleted-site exclusion, so there is one
// definition of a site the summaries may report on.

// Yearly summary statuses (yearly_summaries.status).
const (
	YearlySummaryClaimed = "claimed"
	YearlySummarySent    = "sent"
	YearlySummaryQuiet   = "quiet"
	// YearlySummaryDecemberOnly is a year whose visits all fall in December: nothing is sent, as it would repeat
	// December's monthly summary.
	YearlySummaryDecemberOnly = "december_only"
	YearlySummaryMissed       = "missed"
	YearlySummaryFailed       = "failed"
)

// YearlySummaryRow is one workspace's year as the job recorded it.
type YearlySummaryRow struct {
	OrganizationID string
	YearStart      time.Time // the year's first day, a civil date at UTC midnight
	Status         string
	ClaimedAt      time.Time
}

// ListYearlySummaries returns the rows for years starting on or after from.
func (c *Client) ListYearlySummaries(ctx context.Context, from time.Time) ([]YearlySummaryRow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT organization_id, year_start, status, claimed_at
		FROM yearly_summaries
		WHERE year_start >= $1::date
	`, from.Format("2006-01-02"))
	if err != nil {
		return nil, fmt.Errorf("list yearly summaries: %w", err)
	}
	defer rows.Close()
	var out []YearlySummaryRow
	for rows.Next() {
		var r YearlySummaryRow
		if err := rows.Scan(&r.OrganizationID, &r.YearStart, &r.Status, &r.ClaimedAt); err != nil {
			return nil, fmt.Errorf("list yearly summaries: scan: %w", err)
		}
		r.YearStart = time.Date(r.YearStart.Year(), r.YearStart.Month(), r.YearStart.Day(), 0, 0, 0, 0, time.UTC)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ClaimYearlySummary claims a workspace's year for this pass: true when the row was created, or when it was left
// `claimed` before staleBefore by a pass that never finished. Any other row (finished, or claimed recently by the
// other replica) answers false and the pass leaves the workspace alone.
func (c *Client) ClaimYearlySummary(ctx context.Context, orgID string, year, now, staleBefore time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var got string
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO yearly_summaries (organization_id, year_start, status, claimed_at)
		VALUES ($1, $2::date, 'claimed', $3)
		ON CONFLICT (organization_id, year_start) DO UPDATE SET claimed_at = EXCLUDED.claimed_at
		WHERE yearly_summaries.status = 'claimed' AND yearly_summaries.claimed_at < $4
		RETURNING organization_id
	`, orgID, year.Format("2006-01-02"), now, staleBefore).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim yearly summary: %w", err)
	}
	return true, nil
}

// FinishYearlySummary records what came of a claimed year: sent, quiet, december_only, failed, or missed (the send window closed on
// it), with the number of sites in the email. Only a `claimed` row moves, so a finished year is never rewritten.
func (c *Client) FinishYearlySummary(ctx context.Context, orgID string, year time.Time, status string, sites int, now time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx, `
		UPDATE yearly_summaries SET status = $3, sites = $4, finished_at = $5
		WHERE organization_id = $1 AND year_start = $2::date AND status = 'claimed'
	`, orgID, year.Format("2006-01-02"), status, sites, now)
	if err != nil {
		return fmt.Errorf("finish yearly summary: %w", err)
	}
	return nil
}
