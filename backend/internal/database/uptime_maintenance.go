package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * Planned work (migration 315, the Uptime module's phase 5; round 8, rulings R4 and R19 to R22): a window's first
// * occurrence and how it repeats, the checks it covers, and the notice the site's own page may show of it. A check of
// * a covered monitor that is not up inside an occurrence is kept as 'maintenance' (EffectiveStatusMaintenance) and
// * counts neither way, opens no incident and sends no email.

// * EffectiveStatusMaintenance is the effective status of a check that was not up inside planned work.
const EffectiveStatusMaintenance = "maintenance"

// * UptimeMaintenanceWindow is one window as kept. StartsAt and EndsAt are its first occurrence; Repeats says how
// * the next ones follow it (once, weekly, monthly), at the same wall-clock times in the site's time zone.
type UptimeMaintenanceWindow struct {
	ID         string    `json:"id"`
	SiteID     string    `json:"site_id"`
	Name       string    `json:"name"`
	StartsAt   time.Time `json:"starts_at"`
	EndsAt     time.Time `json:"ends_at"`
	Repeats    string    `json:"repeats"`
	MonitorIDs []string  `json:"monitor_ids"`
	NoticeOn   bool      `json:"notice_on"`
	NoticeLook string    `json:"notice_look"`
	NoticeText string    `json:"notice_text"`
	NoticeLink bool      `json:"notice_link"`
	// * EndedOccurrence is the start of the occurrence "End the work now" ended, at EndedEarlyAt.
	EndedOccurrence *time.Time `json:"ended_occurrence"`
	EndedEarlyAt    *time.Time `json:"ended_early_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// * UptimeMaintenanceSpec is a window as the popup writes it, its times already resolved in the site's zone.
type UptimeMaintenanceSpec struct {
	Name       string
	StartsAt   time.Time
	EndsAt     time.Time
	Repeats    string
	MonitorIDs []string
	NoticeOn   bool
	NoticeLook string
	NoticeText string
	NoticeLink bool
}

// * UptimeOccurrence is one occurrence of a window: [Start, End), End moved earlier when the work was ended early.
type UptimeOccurrence struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// * ErrUptimeMaintenanceChecks: a window named a check that is not the site's (or none at all).
var ErrUptimeMaintenanceChecks = errors.New("a window covers only the site's own checks")

// * occurrenceFrom is the occurrence of w that starts on the site day (y, m, d), and whether there is one: a monthly
// * window has none on a day of another number, and none in a month without its day; nothing starts before the first.
// * The times are the first occurrence's wall-clock times in loc; an end on the next day stays on the next day.
func (w *UptimeMaintenanceWindow) occurrenceFrom(y int, m time.Month, d int, loc *time.Location) (UptimeOccurrence, bool) {
	first := w.StartsAt.In(loc)
	firstEnd := w.EndsAt.In(loc)
	start := time.Date(y, m, d, first.Hour(), first.Minute(), first.Second(), 0, loc)
	if start.Year() != y || start.Month() != m || start.Day() != d {
		return UptimeOccurrence{}, false // * a day this month does not have (time.Date moved it)
	}
	switch w.Repeats {
	case "once":
		if !start.Equal(w.StartsAt) {
			return UptimeOccurrence{}, false
		}
	case "weekly":
		if start.Weekday() != first.Weekday() {
			return UptimeOccurrence{}, false
		}
	case "monthly":
		if start.Day() != first.Day() {
			return UptimeOccurrence{}, false
		}
	default:
		return UptimeOccurrence{}, false
	}
	if start.Before(w.StartsAt) {
		return UptimeOccurrence{}, false
	}
	days := calendarDays(first, firstEnd)
	end := time.Date(y, m, d+days, firstEnd.Hour(), firstEnd.Minute(), firstEnd.Second(), 0, loc)
	if !end.After(start) {
		return UptimeOccurrence{}, false // * a DST change cannot fold an occurrence to nothing
	}
	occ := UptimeOccurrence{Start: start.UTC(), End: end.UTC()}
	if w.EndedOccurrence != nil && w.EndedEarlyAt != nil && w.EndedOccurrence.Equal(occ.Start) && w.EndedEarlyAt.Before(occ.End) {
		occ.End = w.EndedEarlyAt.UTC()
		if !occ.End.After(occ.Start) {
			return UptimeOccurrence{}, false
		}
	}
	return occ, true
}

// * calendarDays is how many calendar days b is after a, both read in a's zone.
func calendarDays(a, b time.Time) int {
	ay, am, ad := a.Date()
	by, bm, bd := b.In(a.Location()).Date()
	da := time.Date(ay, am, ad, 12, 0, 0, 0, time.UTC)
	db := time.Date(by, bm, bd, 12, 0, 0, 0, time.UTC)
	return int(db.Sub(da).Hours() / 24)
}

// * OccurrenceAt is the occurrence of w going on at t, if any. An occurrence lasts at most a day (the table holds it),
// * so it began on t's site day or the day before it.
func (w *UptimeMaintenanceWindow) OccurrenceAt(t time.Time, loc *time.Location) (UptimeOccurrence, bool) {
	local := t.In(loc)
	for back := 0; back <= 2; back++ {
		day := time.Date(local.Year(), local.Month(), local.Day()-back, 12, 0, 0, 0, loc)
		occ, ok := w.occurrenceFrom(day.Year(), day.Month(), day.Day(), loc)
		if ok && !t.Before(occ.Start) && t.Before(occ.End) {
			return occ, true
		}
	}
	return UptimeOccurrence{}, false
}

// * OccurrencesBetween is every occurrence of w that overlaps [from, to), oldest first, at most limit of them.
func (w *UptimeMaintenanceWindow) OccurrencesBetween(from, to time.Time, loc *time.Location, limit int) []UptimeOccurrence {
	var out []UptimeOccurrence
	day := from.In(loc).AddDate(0, 0, -2)
	day = time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, loc)
	for !day.After(to.In(loc)) && len(out) < limit {
		if occ, ok := w.occurrenceFrom(day.Year(), day.Month(), day.Day(), loc); ok && occ.End.After(from) && occ.Start.Before(to) {
			out = append(out, occ)
		}
		day = time.Date(day.Year(), day.Month(), day.Day()+1, 12, 0, 0, 0, loc)
	}
	return out
}

// * NextOccurrence is the occurrence of w going on at t, else the first one after t (within a year and a month), else
// * nothing.
func (w *UptimeMaintenanceWindow) NextOccurrence(t time.Time, loc *time.Location) (UptimeOccurrence, bool) {
	occ := w.OccurrencesBetween(t, t.AddDate(1, 1, 0), loc, 1)
	if len(occ) == 0 {
		return UptimeOccurrence{}, false
	}
	return occ[0], true
}

const maintenanceColumns = `w.id, w.site_id, w.name, w.starts_at, w.ends_at, w.repeats, w.notice_on, w.notice_look, w.notice_text,
	w.notice_link, w.ended_occurrence, w.ended_early_at, w.created_at, w.updated_at,
	COALESCE(ARRAY(SELECT wm.monitor_id::text FROM uptime_maintenance_window_monitors wm WHERE wm.window_id = w.id ORDER BY wm.monitor_id), '{}')`

func scanMaintenance(row interface{ Scan(dest ...any) error }) (*UptimeMaintenanceWindow, error) {
	var w UptimeMaintenanceWindow
	if err := row.Scan(&w.ID, &w.SiteID, &w.Name, &w.StartsAt, &w.EndsAt, &w.Repeats, &w.NoticeOn, &w.NoticeLook, &w.NoticeText,
		&w.NoticeLink, &w.EndedOccurrence, &w.EndedEarlyAt, &w.CreatedAt, &w.UpdatedAt, pq.Array(&w.MonitorIDs)); err != nil {
		return nil, err
	}
	if w.MonitorIDs == nil {
		w.MonitorIDs = []string{}
	}
	return &w, nil
}

// * ListUptimeMaintenance is every window of the site, the newest first, and the site's time zone (its occurrences are
// * read in it).
func (c *Client) ListUptimeMaintenance(ctx context.Context, siteID string) ([]*UptimeMaintenanceWindow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `SELECT `+maintenanceColumns+` FROM uptime_maintenance_windows w WHERE w.site_id = $1 ORDER BY w.starts_at DESC, w.id`, siteID)
	if err != nil {
		return nil, fmt.Errorf("list uptime maintenance: %w", err)
	}
	defer rows.Close()
	out := []*UptimeMaintenanceWindow{}
	for rows.Next() {
		w, err := scanMaintenance(rows)
		if err != nil {
			return nil, fmt.Errorf("list uptime maintenance: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// * saveMaintenanceMonitors replaces a window's checks with spec's, each the site's own: ErrUptimeMaintenanceChecks
// * when one is not (or none is left).
func saveMaintenanceMonitors(ctx context.Context, tx *sql.Tx, siteID, windowID string, monitorIDs []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_maintenance_window_monitors WHERE window_id = $1`, windowID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO uptime_maintenance_window_monitors (window_id, monitor_id)
		SELECT $1, m.id FROM uptime_monitors m WHERE m.site_id = $2 AND m.id::text = ANY($3)
	`, windowID, siteID, pq.Array(monitorIDs))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 || int(n) != len(uniqueStrings(monitorIDs)) {
		return ErrUptimeMaintenanceChecks
	}
	return nil
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// * CreateUptimeMaintenance keeps a new window of the site.
func (c *Client) CreateUptimeMaintenance(ctx context.Context, siteID string, spec UptimeMaintenanceSpec) (*UptimeMaintenanceWindow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create uptime maintenance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO uptime_maintenance_windows (site_id, name, starts_at, ends_at, repeats, notice_on, notice_look, notice_text, notice_link)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id
	`, siteID, spec.Name, spec.StartsAt, spec.EndsAt, spec.Repeats, spec.NoticeOn, spec.NoticeLook, spec.NoticeText, spec.NoticeLink).Scan(&id); err != nil {
		return nil, fmt.Errorf("create uptime maintenance: %w", err)
	}
	if err := saveMaintenanceMonitors(ctx, tx, siteID, id, spec.MonitorIDs); err != nil {
		if errors.Is(err, ErrUptimeMaintenanceChecks) {
			return nil, err
		}
		return nil, fmt.Errorf("create uptime maintenance: %w", err)
	}
	w, err := scanMaintenance(tx.QueryRowContext(ctx, `SELECT `+maintenanceColumns+` FROM uptime_maintenance_windows w WHERE w.id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("create uptime maintenance: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create uptime maintenance: %w", err)
	}
	return w, nil
}

// * UpdateUptimeMaintenance replaces the site's window windowID with spec (a changed time clears "ended early"):
// * sql.ErrNoRows when it is not the site's.
func (c *Client) UpdateUptimeMaintenance(ctx context.Context, siteID, windowID string, spec UptimeMaintenanceSpec) (*UptimeMaintenanceWindow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("update uptime maintenance: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE uptime_maintenance_windows SET name = $3, starts_at = $4, ends_at = $5, repeats = $6, notice_on = $7,
			notice_look = $8, notice_text = $9, notice_link = $10,
			ended_occurrence = CASE WHEN starts_at = $4 AND ends_at = $5 AND repeats = $6 THEN ended_occurrence END,
			ended_early_at = CASE WHEN starts_at = $4 AND ends_at = $5 AND repeats = $6 THEN ended_early_at END,
			updated_at = NOW()
		WHERE id = $1 AND site_id = $2
	`, windowID, siteID, spec.Name, spec.StartsAt, spec.EndsAt, spec.Repeats, spec.NoticeOn, spec.NoticeLook, spec.NoticeText, spec.NoticeLink)
	if err != nil {
		return nil, fmt.Errorf("update uptime maintenance: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, sql.ErrNoRows
	}
	if err := saveMaintenanceMonitors(ctx, tx, siteID, windowID, spec.MonitorIDs); err != nil {
		if errors.Is(err, ErrUptimeMaintenanceChecks) {
			return nil, err
		}
		return nil, fmt.Errorf("update uptime maintenance: %w", err)
	}
	w, err := scanMaintenance(tx.QueryRowContext(ctx, `SELECT `+maintenanceColumns+` FROM uptime_maintenance_windows w WHERE w.id = $1`, windowID))
	if err != nil {
		return nil, fmt.Errorf("update uptime maintenance: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("update uptime maintenance: %w", err)
	}
	return w, nil
}

// * DeleteUptimeMaintenance deletes the site's window windowID: sql.ErrNoRows when it is not the site's.
func (c *Client) DeleteUptimeMaintenance(ctx context.Context, siteID, windowID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `DELETE FROM uptime_maintenance_windows WHERE id = $1 AND site_id = $2`, windowID, siteID)
	if err != nil {
		return fmt.Errorf("delete uptime maintenance: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// * EndUptimeMaintenanceOccurrence ends the occurrence that started at occurrenceStart at now ("End the work now");
// * sql.ErrNoRows when the window is not the site's.
func (c *Client) EndUptimeMaintenanceOccurrence(ctx context.Context, siteID, windowID string, occurrenceStart, now time.Time) (*UptimeMaintenanceWindow, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	w, err := scanMaintenance(c.getDB().QueryRowContext(ctx, `
		WITH ended AS (
			UPDATE uptime_maintenance_windows SET ended_occurrence = $3, ended_early_at = $4, updated_at = NOW()
			WHERE id = $1 AND site_id = $2 RETURNING id
		)
		SELECT `+maintenanceColumns+` FROM uptime_maintenance_windows w JOIN ended e ON e.id = w.id
	`, windowID, siteID, occurrenceStart, now))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("end uptime maintenance occurrence: %w", err)
	}
	// * The CTE's update is not visible to the same statement's read: give back what was written.
	w.EndedOccurrence, w.EndedEarlyAt = &occurrenceStart, &now
	return w, nil
}

// * UptimeMaintenanceCovers says whether the monitor's check at t falls inside an occurrence of planned work that
// * covers it (the site's time zone read with the windows, in one statement).
func (c *Client) UptimeMaintenanceCovers(ctx context.Context, monitorID string, t time.Time) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+maintenanceColumns+`, COALESCE(s.timezone, '')
		FROM uptime_maintenance_windows w
		JOIN uptime_maintenance_window_monitors wm ON wm.window_id = w.id AND wm.monitor_id = $1
		JOIN sites s ON s.id = w.site_id
	`, monitorID)
	if err != nil {
		return false, fmt.Errorf("uptime maintenance covers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var w UptimeMaintenanceWindow
		var tz string
		if err := rows.Scan(&w.ID, &w.SiteID, &w.Name, &w.StartsAt, &w.EndsAt, &w.Repeats, &w.NoticeOn, &w.NoticeLook, &w.NoticeText,
			&w.NoticeLink, &w.EndedOccurrence, &w.EndedEarlyAt, &w.CreatedAt, &w.UpdatedAt, pq.Array(&w.MonitorIDs), &tz); err != nil {
			return false, fmt.Errorf("uptime maintenance covers: %w", err)
		}
		if _, ok := w.OccurrenceAt(t, zoneLocation(tz)); ok {
			return true, nil
		}
	}
	return false, rows.Err()
}

// * zoneLocation is a time zone by name, UTC when there is none or Go knows none by that name (the rollup's fallback).
func zoneLocation(tz string) *time.Location {
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

// * InsertUptimeMaintenanceCheck keeps a check that was not up inside planned work: its raw result as status,
// * 'maintenance' as its effective status. The monitor's confirmed status stays as it was (only last_checked_at and
// * the last response time move), so the work changes no transition, no incident and no email.
func (c *Client) InsertUptimeMaintenanceCheck(ctx context.Context, monitorID, rawStatus string, responseTimeMs, statusCode *int, errorMessage *string) error {
	return c.InsertUptimeMaintenancePlaceCheck(ctx, monitorID, UptimePlaceGeneva, rawStatus, responseTimeMs, statusCode, errorMessage)
}

// * InsertUptimeMaintenancePlaceCheck keeps a check made from place inside planned work (migration 320), moving the
// * monitor's last check only as InsertUptimePlaceCheck does.
func (c *Client) InsertUptimeMaintenancePlaceCheck(ctx context.Context, monitorID, place, rawStatus string, responseTimeMs, statusCode *int, errorMessage *string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("insert uptime maintenance check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO uptime_checks (monitor_id, status, effective_status, response_time_ms, status_code, error_message, place)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, monitorID, rawStatus, EffectiveStatusMaintenance, responseTimeMs, statusCode, errorMessage, place); err != nil {
		return fmt.Errorf("insert uptime maintenance check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE uptime_monitors SET last_checked_at = NOW(), last_response_time_ms = $2
		WHERE id = $1 AND ($3 = 'gva' OR NOT ('gva' = ANY(places)))
	`, monitorID, responseTimeMs, place); err != nil {
		return fmt.Errorf("insert uptime maintenance check: %w", err)
	}
	return tx.Commit()
}
