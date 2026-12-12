package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// ─── Growth reports and their schedules (PULSE-133 / PULSE-134) ──────────────
//
// Design: an internal note §5.3 and §7 P2/P3, migrations
// 203 and 204. A report is a FROZEN snapshot: its payload is computed once, at creation, and this
// file never recomputes it. What this file guarantees:
//
//   - the anonymous lookup answers ONE way for every link that must not open (unknown, revoked,
//     expired, site deleted): ErrReportNotFound. The handler turns that into one identical 404, so
//     the route is not an oracle for which tokens once existed;
//   - revoking deletes the numbers, the recoverable token and the password hash in one statement;
//   - a scheduled run is idempotent on (schedule_id, period_from), across replicas and retries.

// ErrReportNotFound is every reason a report cannot be read: never existed, belongs to another
// site, revoked, expired, or its site is deleted. Deliberately one error.
var ErrReportNotFound = errors.New("report not found")

// ReportSnapshot is one row of report_snapshots.
type ReportSnapshot struct {
	ID             string
	SiteID         string
	OrganizationID string
	CreatedBy      *string
	Name           string
	TokenHash      string
	// TokenEnc is the AES-GCM sealed link token; nil once revoked.
	TokenEnc     []byte
	PeriodFrom   string // YYYY-MM-DD, site-local
	PeriodTo     string // YYYY-MM-DD, site-local
	Compare      string
	Sections     []string
	PDFTheme     string
	PasswordHash *string
	ExpiresAt    *time.Time
	RevokedAt    *time.Time
	// Payload is loaded only by the reads that serve it (GetReportSnapshotByTokenHash); the list
	// and the member reads leave it nil.
	Payload    json.RawMessage
	ScheduleID *string
	ViewCount  int64
	CreatedAt  time.Time
	// SiteDomain is filled by the anonymous lookup only (the PDF's file name).
	SiteDomain string
}

// Readable reports whether the anonymous route may serve the report at instant now.
func (r *ReportSnapshot) Readable(now time.Time) bool {
	if r.RevokedAt != nil {
		return false
	}
	return r.ExpiresAt == nil || now.Before(*r.ExpiresAt)
}

// reportSnapshotCols is the one column list every snapshot read scans, qualified by alias ("" or
// "r.") so a query joining sites cannot make a name ambiguous.
func reportSnapshotCols(a string) string {
	return a + `id, ` + a + `site_id, ` + a + `organization_id, ` + a + `created_by, ` + a + `name, ` +
		a + `token_hash, ` + a + `token_enc, to_char(` + a + `period_from, 'YYYY-MM-DD'), to_char(` + a + `period_to, 'YYYY-MM-DD'), ` +
		a + `compare, ` + a + `sections, ` + a + `pdf_theme, ` + a + `password_hash, ` + a + `expires_at, ` +
		a + `revoked_at, ` + a + `schedule_id, ` + a + `view_count, ` + a + `created_at`
}

var reportSnapshotColumns = reportSnapshotCols("")

func scanReportSnapshot(row interface{ Scan(...any) error }, r *ReportSnapshot, extra ...any) error {
	var createdBy, passwordHash, scheduleID sql.NullString
	var expiresAt, revokedAt sql.NullTime
	var sections pq.StringArray
	dest := []any{
		&r.ID, &r.SiteID, &r.OrganizationID, &createdBy, &r.Name, &r.TokenHash, &r.TokenEnc,
		&r.PeriodFrom, &r.PeriodTo,
		&r.Compare, &sections, &r.PDFTheme, &passwordHash, &expiresAt, &revokedAt, &scheduleID,
		&r.ViewCount, &r.CreatedAt,
	}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return err
	}
	r.Sections = []string(sections)
	if createdBy.Valid {
		r.CreatedBy = &createdBy.String
	}
	if passwordHash.Valid {
		r.PasswordHash = &passwordHash.String
	}
	if scheduleID.Valid {
		r.ScheduleID = &scheduleID.String
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		r.ExpiresAt = &t
	}
	if revokedAt.Valid {
		t := revokedAt.Time
		r.RevokedAt = &t
	}
	return nil
}

func nullableString(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// CreateReportSnapshot inserts a frozen report. r.TokenHash, r.TokenEnc and r.Payload must be set.
//
// For a SCHEDULED report (r.ScheduleID set) the insert is idempotent on (schedule_id,
// period_from): when the period was already frozen — by the other replica, or by an earlier pass
// that failed after the insert — nothing is written and the existing row is returned with
// existed=true. The caller then links to THAT row's token, so every recipient of one period gets
// one report.
func (c *Client) CreateReportSnapshot(ctx context.Context, r *ReportSnapshot) (existed bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if len(r.Payload) == 0 {
		return false, errors.New("create report snapshot: empty payload")
	}
	row := c.getDB().QueryRowContext(ctx, `
		INSERT INTO report_snapshots
			(site_id, organization_id, created_by, name, token_hash, token_enc, period_from, period_to,
			 compare, sections, pdf_theme, password_hash, expires_at, payload, schedule_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7::date, $8::date, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (schedule_id, period_from) WHERE schedule_id IS NOT NULL DO NOTHING
		RETURNING id, view_count, created_at`,
		r.SiteID, r.OrganizationID, nullableString(r.CreatedBy), r.Name, r.TokenHash, r.TokenEnc,
		r.PeriodFrom, r.PeriodTo, r.Compare, pq.Array(r.Sections), r.PDFTheme,
		nullableString(r.PasswordHash), r.ExpiresAt, []byte(r.Payload), nullableString(r.ScheduleID))
	err = row.Scan(&r.ID, &r.ViewCount, &r.CreatedAt)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) || r.ScheduleID == nil {
		return false, fmt.Errorf("create report snapshot: %w", err)
	}
	// The period was already frozen: return the winner.
	existing := &ReportSnapshot{}
	if err := scanReportSnapshot(c.getDB().QueryRowContext(ctx, `
		SELECT `+reportSnapshotColumns+`
		  FROM report_snapshots
		 WHERE schedule_id = $1 AND period_from = $2::date`, *r.ScheduleID, r.PeriodFrom), existing); err != nil {
		return false, fmt.Errorf("create report snapshot: read the existing period: %w", err)
	}
	*r = *existing
	return true, nil
}

// ListReportSnapshots returns a site's reports, newest first, without their payloads.
func (c *Client) ListReportSnapshots(ctx context.Context, siteID string) ([]*ReportSnapshot, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+reportSnapshotColumns+`
		  FROM report_snapshots
		 WHERE site_id = $1
		 ORDER BY created_at DESC, id
		 LIMIT 500`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list report snapshots: %w", err)
	}
	defer rows.Close()
	out := []*ReportSnapshot{}
	for rows.Next() {
		r := &ReportSnapshot{}
		if err := scanReportSnapshot(rows, r); err != nil {
			return nil, fmt.Errorf("list report snapshots: scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetReportSnapshot is a member read: one report of one site, without its payload, whatever its
// state. ErrReportNotFound when the id is not this site's.
func (c *Client) GetReportSnapshot(ctx context.Context, siteID, reportID string) (*ReportSnapshot, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	r := &ReportSnapshot{}
	err := scanReportSnapshot(c.getDB().QueryRowContext(ctx, `
		SELECT `+reportSnapshotColumns+`
		  FROM report_snapshots
		 WHERE id = $1 AND site_id = $2`, reportID, siteID), r)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrReportNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get report snapshot: %w", err)
	}
	return r, nil
}

// GetReportSnapshotByTokenHash is the anonymous route's lookup, with the payload and the site's
// domain. Unknown, revoked, and on a deleted site are all ErrReportNotFound, one error for all of
// them. EXPIRY is the caller's to apply (ReportSnapshot.Readable): a server-minted print key may
// still print an expired report for a member, so the row must come back.
func (c *Client) GetReportSnapshotByTokenHash(ctx context.Context, tokenHash string) (*ReportSnapshot, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	r := &ReportSnapshot{}
	var payload []byte
	err := scanReportSnapshot(c.getDB().QueryRowContext(ctx, `
		SELECT `+reportSnapshotCols("r.")+`, r.payload, s.domain
		  FROM report_snapshots r
		  JOIN sites s ON s.id = r.site_id
		 WHERE r.token_hash = $1
		   AND r.revoked_at IS NULL
		   AND s.deleted_at IS NULL`, tokenHash), r, &payload, &r.SiteDomain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrReportNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get report snapshot by token: %w", err)
	}
	r.Payload = payload
	return r, nil
}

// RevokeReportSnapshot closes a report's link and deletes its numbers in one statement:
// revoked_at = now(), payload = '{}', token_enc and password_hash NULL. ErrReportNotFound when the
// id is not this site's or it is already revoked (the same answer for both, as invite links do).
func (c *Client) RevokeReportSnapshot(ctx context.Context, siteID, reportID string) (*ReportSnapshot, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	r := &ReportSnapshot{}
	err := scanReportSnapshot(c.getDB().QueryRowContext(ctx, `
		UPDATE report_snapshots
		   SET revoked_at = NOW(), payload = '{}'::jsonb, token_enc = NULL, password_hash = NULL
		 WHERE id = $1 AND site_id = $2 AND revoked_at IS NULL
		RETURNING `+reportSnapshotColumns, reportID, siteID), r)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrReportNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("revoke report snapshot: %w", err)
	}
	return r, nil
}

// IncrementReportViewCount adds one to a report's view count. A number only: nothing about the
// viewer is written, and the update never un-revokes or touches anything else.
func (c *Client) IncrementReportViewCount(ctx context.Context, reportID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if _, err := c.getDB().ExecContext(ctx,
		`UPDATE report_snapshots SET view_count = view_count + 1 WHERE id = $1 AND revoked_at IS NULL`, reportID); err != nil {
		return fmt.Errorf("increment report view count: %w", err)
	}
	return nil
}
