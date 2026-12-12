package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// ─── Scheduled growth reports (PULSE-134, migration 204) ─────────────────────
//
// A schedule freezes a report_snapshots row for each site-local month or quarter that ends, and
// its recipients are told through Iris. This file is the schedules' data layer; the run's
// idempotency lives in report_snapshots (CreateReportSnapshot) and Iris's dedup key.

// ErrReportScheduleNotFound is a schedule that does not exist on this site or is already stopped.
var ErrReportScheduleNotFound = errors.New("report schedule not found")

// ReportSchedule is one row of report_schedules.
type ReportSchedule struct {
	ID               string
	SiteID           string
	OrganizationID   string
	CreatedBy        *string
	Name             string
	Every            string
	Compare          string
	Sections         []string
	PDFTheme         string
	ExpiresInDays    *int
	RecipientUserIDs []string
	NextRunAt        time.Time
	LastRunAt        *time.Time
	StoppedAt        *time.Time
	CreatedAt        time.Time
}

// reportScheduleCols is the schedule column list, qualified by alias like reportSnapshotCols.
func reportScheduleCols(a string) string {
	return a + `id, ` + a + `site_id, ` + a + `organization_id, ` + a + `created_by, ` + a + `name, ` +
		a + `every, ` + a + `compare, ` + a + `sections, ` + a + `pdf_theme, ` + a + `expires_in_days, ` +
		a + `recipient_user_ids::text[], ` + a + `next_run_at, ` + a + `last_run_at, ` + a + `stopped_at, ` + a + `created_at`
}

var reportScheduleColumns = reportScheduleCols("")

func scanReportSchedule(row interface{ Scan(...any) error }, s *ReportSchedule) error {
	var createdBy sql.NullString
	var expiresIn sql.NullInt64
	var lastRun, stopped sql.NullTime
	var sections, recipients pq.StringArray
	if err := row.Scan(&s.ID, &s.SiteID, &s.OrganizationID, &createdBy, &s.Name, &s.Every, &s.Compare,
		&sections, &s.PDFTheme, &expiresIn, &recipients, &s.NextRunAt, &lastRun, &stopped, &s.CreatedAt); err != nil {
		return err
	}
	s.Sections = []string(sections)
	s.RecipientUserIDs = []string(recipients)
	if createdBy.Valid {
		s.CreatedBy = &createdBy.String
	}
	if expiresIn.Valid {
		n := int(expiresIn.Int64)
		s.ExpiresInDays = &n
	}
	if lastRun.Valid {
		t := lastRun.Time
		s.LastRunAt = &t
	}
	if stopped.Valid {
		t := stopped.Time
		s.StoppedAt = &t
	}
	return nil
}

// CreateReportSchedule inserts a schedule; s.NextRunAt must be set.
func (c *Client) CreateReportSchedule(ctx context.Context, s *ReportSchedule) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var expiresIn any
	if s.ExpiresInDays != nil {
		expiresIn = *s.ExpiresInDays
	}
	err := c.getDB().QueryRowContext(ctx, `
		INSERT INTO report_schedules
			(site_id, organization_id, created_by, name, every, compare, sections, pdf_theme,
			 expires_in_days, recipient_user_ids, next_run_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::uuid[], $11)
		RETURNING id, created_at`,
		s.SiteID, s.OrganizationID, nullableString(s.CreatedBy), s.Name, s.Every, s.Compare,
		pq.Array(s.Sections), s.PDFTheme, expiresIn, pq.Array(s.RecipientUserIDs), s.NextRunAt,
	).Scan(&s.ID, &s.CreatedAt)
	if err != nil {
		return fmt.Errorf("create report schedule: %w", err)
	}
	return nil
}

// ListReportSchedules returns a site's live (not stopped) schedules, newest first.
func (c *Client) ListReportSchedules(ctx context.Context, siteID string) ([]*ReportSchedule, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+reportScheduleColumns+`
		  FROM report_schedules
		 WHERE site_id = $1 AND stopped_at IS NULL
		 ORDER BY created_at DESC, id`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list report schedules: %w", err)
	}
	defer rows.Close()
	out := []*ReportSchedule{}
	for rows.Next() {
		s := &ReportSchedule{}
		if err := scanReportSchedule(rows, s); err != nil {
			return nil, fmt.Errorf("list report schedules: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// CountLiveReportSchedules returns how many live (not stopped) schedules the given sites hold together: what
// ListReportSchedules lists for each of them, added up. No site is 0.
func (c *Client) CountLiveReportSchedules(ctx context.Context, siteIDs []string) (int, error) {
	if len(siteIDs) == 0 {
		return 0, nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var n int
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT count(*) FROM report_schedules
		 WHERE site_id = ANY($1::uuid[]) AND stopped_at IS NULL`, pq.Array(siteIDs)).Scan(&n); err != nil {
		return 0, fmt.Errorf("count live report schedules: %w", err)
	}
	return n, nil
}

// StopReportSchedule stops a live schedule of this site. ErrReportScheduleNotFound when it is not
// this site's or is already stopped.
func (c *Client) StopReportSchedule(ctx context.Context, siteID, scheduleID string) (*ReportSchedule, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	s := &ReportSchedule{}
	err := scanReportSchedule(c.getDB().QueryRowContext(ctx, `
		UPDATE report_schedules SET stopped_at = NOW()
		 WHERE id = $1 AND site_id = $2 AND stopped_at IS NULL
		RETURNING `+reportScheduleColumns, scheduleID, siteID), s)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrReportScheduleNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("stop report schedule: %w", err)
	}
	return s, nil
}

// ListDueReportSchedules returns live schedules whose next run is at or before now, on sites that
// still exist, oldest first. Level-triggered: a schedule stays due until AdvanceReportSchedule
// moves it, so a pass that fails leaves it for the next one.
func (c *Client) ListDueReportSchedules(ctx context.Context, now time.Time, limit int) ([]*ReportSchedule, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+reportScheduleCols("rs.")+`
		  FROM report_schedules rs
		  JOIN sites s ON s.id = rs.site_id
		 WHERE rs.stopped_at IS NULL
		   AND rs.next_run_at <= $1
		   AND s.deleted_at IS NULL
		 ORDER BY rs.next_run_at, rs.id
		 LIMIT $2`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list due report schedules: %w", err)
	}
	defer rows.Close()
	out := []*ReportSchedule{}
	for rows.Next() {
		s := &ReportSchedule{}
		if err := scanReportSchedule(rows, s); err != nil {
			return nil, fmt.Errorf("list due report schedules: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AdvanceReportSchedule records a completed run and moves the schedule to its next one. It only
// moves a schedule still at the next_run_at the run was computed from (the compare-and-set), so
// two replicas finishing the same run advance it once.
func (c *Client) AdvanceReportSchedule(ctx context.Context, scheduleID string, from, next, ranAt time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE report_schedules SET last_run_at = $4, next_run_at = $3
		 WHERE id = $1 AND next_run_at = $2 AND stopped_at IS NULL`, scheduleID, from, next, ranAt); err != nil {
		return fmt.Errorf("advance report schedule: %w", err)
	}
	return nil
}

// CurrentOrgMembers returns the subset of userIDs that are members of orgID right now, in the
// order given. D7: a scheduled report goes to team members only, checked at creation and again at
// every run — somebody who left the team since stops receiving it.
func (c *Client) CurrentOrgMembers(ctx context.Context, orgID string, userIDs []string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if len(userIDs) == 0 {
		return []string{}, nil
	}
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT user_id::text FROM organization_members
		 WHERE organization_id = $1 AND user_id = ANY($2::uuid[])`, orgID, pq.Array(userIDs))
	if err != nil {
		return nil, fmt.Errorf("current org members: %w", err)
	}
	defer rows.Close()
	members := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("current org members: scan: %w", err)
		}
		members[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("current org members: %w", err)
	}
	out := []string{}
	for _, id := range userIDs {
		if members[id] {
			out = append(out, id)
		}
	}
	return out, nil
}
