package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// * UptimeMonitor represents a URL endpoint to check for uptime.
// * TLS fields are observations from the checker's own handshake (migration 135):
// * nil until the first HTTPS check after deploy. TLSExpiryNotifiedFor is
// * internal notification state (which NotAfter we already alerted on) and is
// * not serialized; TLSExpirySoonNotifiedFor and TLSExpiredNotifiedFor are the
// * same for the certificate's next steps (migration 258).
type UptimeMonitor struct {
	ID                   string     `json:"id"`
	SiteID               string     `json:"site_id"`
	Name                 string     `json:"name"`
	URL                  string     `json:"url"`
	CheckIntervalSeconds int        `json:"check_interval_seconds"`
	ExpectedStatusCode   int        `json:"expected_status_code"`
	TimeoutSeconds       int        `json:"timeout_seconds"`
	Enabled              bool       `json:"enabled"`
	LastCheckedAt        *time.Time `json:"last_checked_at"`
	LastStatus           string     `json:"last_status"`
	LastResponseTimeMs   *int       `json:"last_response_time_ms"`
	TLSExpiresAt         *time.Time `json:"tls_expires_at"`
	TLSIssuer            *string    `json:"tls_issuer"`
	TLSCheckedAt         *time.Time `json:"tls_checked_at"`
	TLSExpiryNotifiedFor *time.Time `json:"-"`
	// * The 3-day and the expired emails' watermarks (migration 258).
	TLSExpirySoonNotifiedFor *time.Time `json:"-"`
	TLSExpiredNotifiedFor    *time.Time `json:"-"`
	// * Kind is what the check asks (migration 306): page, keyword, api, port, dns, heartbeat or expiry. Every row
	// * written before 306 is a page check.
	Kind string `json:"kind"`
	// * Config is the kind's own settings, an object the API validated before writing it ({} for a page check).
	Config json.RawMessage `json:"config"`
	// * Places is where the check runs from (gva, fra, iad), within the team's plan (ruling R33).
	Places []string `json:"places"`
	// * HeartbeatToken is a heartbeat's secret, the last part of the address its job calls (migration 313); nil for
	// * every other kind. Members read it; the public side serves the status read for the demo site alone.
	HeartbeatToken *string `json:"heartbeat_token,omitempty"`
	// * LastPingAt is when a heartbeat's job last called.
	LastPingAt *time.Time `json:"last_ping_at,omitempty"`
	// * AlertEmail is who gets the check's outage emails (migration 325, round 6's Alerts part): team, admins, me or off.
	// * AlertEmailUser is the member 'me' names (the one who chose it); never serialized: the alerts read says whether it
	// * is the reader.
	AlertEmail     string    `json:"alert_email"`
	AlertEmailUser *string   `json:"-"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// * UptimeRunnableKinds is every kind the checker can run today: a page, a word on a page, an API's answer, a port and a
// * DNS record (phase 2, 08-12-2026), and a heartbeat (phase 3). A check of another kind can be stored but is never due: the API refuses to create one until its phase
// * teaches the checker (an internal note), and the due query below skips any
// * that a rollback or a hand-written row left behind.
var UptimeRunnableKinds = []string{"page", "keyword", "api", "port", "dns", "heartbeat"}

// * UptimeDNSRecords is every record a DNS check can ask for (round 6's Record field): the API refuses any other, and
// * the checker knows how to ask each (internal/uptime/netchecks.go). Migration 311 holds the same list.
var UptimeDNSRecords = []string{"A", "AAAA", "CNAME", "MX", "TXT"}

// * UptimeOfferedKinds is every kind the API accepts: each kind the checker runs, and a domain's expiry (phase 3,
// * migration 314), which is never due for a check: its registry is read once a day (GetUptimeDomainsDue) and it writes
// * no check and opens no incident.
var UptimeOfferedKinds = append(append([]string{}, UptimeRunnableKinds...), "expiry")

// * IsUptimeOfferedKind says whether the API accepts a check of this kind today.
func IsUptimeOfferedKind(kind string) bool {
	for _, k := range UptimeOfferedKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// * IsUptimeRunnableKind says whether the checker can run a check of this kind today.
func IsUptimeRunnableKind(kind string) bool {
	for _, k := range UptimeRunnableKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// * uptimeMonitorColumns is the ONE column list every uptime_monitors query
// * selects, and scanUptimeMonitor the one scanner — same pattern as
// * siteColumns/scanSiteRow in sites.go, for the same reason: five hand-copied
// * SELECT/scan pairs is how a new column becomes write-only in four of them.
const uptimeMonitorColumns = `id, site_id, name, url, check_interval_seconds, expected_status_code,
	timeout_seconds, enabled, last_checked_at, last_status, last_response_time_ms,
	tls_expires_at, tls_issuer, tls_checked_at, tls_expiry_notified_for,
	tls_expiry_soon_notified_for, tls_expired_notified_for,
	kind, config, places, heartbeat_token, last_ping_at,
	alert_email, alert_email_user,
	created_at, updated_at`

func scanUptimeMonitor(row interface{ Scan(dest ...any) error }) (*UptimeMonitor, error) {
	var m UptimeMonitor
	var config []byte
	err := row.Scan(
		&m.ID, &m.SiteID, &m.Name, &m.URL, &m.CheckIntervalSeconds,
		&m.ExpectedStatusCode, &m.TimeoutSeconds, &m.Enabled, &m.LastCheckedAt,
		&m.LastStatus, &m.LastResponseTimeMs,
		&m.TLSExpiresAt, &m.TLSIssuer, &m.TLSCheckedAt, &m.TLSExpiryNotifiedFor,
		&m.TLSExpirySoonNotifiedFor, &m.TLSExpiredNotifiedFor,
		&m.Kind, &config, pq.Array(&m.Places), &m.HeartbeatToken, &m.LastPingAt,
		&m.AlertEmail, &m.AlertEmailUser,
		&m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	m.Config = json.RawMessage(config)
	return &m, nil
}

// * UptimeCheck represents a single ping result.
// * Status is the raw HTTP result; EffectiveStatus is the retry-adjusted status shown on the monitor (nil for legacy rows).
type UptimeCheck struct {
	ID              string    `json:"id"`
	MonitorID       string    `json:"monitor_id"`
	Status          string    `json:"status"`
	EffectiveStatus *string   `json:"effective_status,omitempty"`
	ResponseTimeMs  *int      `json:"response_time_ms"`
	StatusCode      *int      `json:"status_code"`
	ErrorMessage    *string   `json:"error_message"`
	CheckedAt       time.Time `json:"checked_at"`
}

// * UptimeDailyStat represents aggregated daily uptime data.
// * P50/P95 are nil for days whose raw checks were purged before migration 135
// * backfilled them — the UI renders an em dash, never a fabricated value.
type UptimeDailyStat struct {
	MonitorID        string `json:"monitor_id"`
	Date             string `json:"date"`
	TotalChecks      int    `json:"total_checks"`
	SuccessfulChecks int    `json:"successful_checks"`
	FailedChecks     int    `json:"failed_checks"`
	DegradedChecks   int    `json:"degraded_checks"`
	// * InconclusiveChecks: checks that learned nothing about the site (a bot check, a refusal, a redirect to
	// * another address). They count neither for nor against UptimePercentage (migration 275).
	InconclusiveChecks int     `json:"inconclusive_checks"`
	AvgResponseTimeMs  float64 `json:"avg_response_time_ms"`
	MinResponseTimeMs  *int    `json:"min_response_time_ms"`
	MaxResponseTimeMs  *int    `json:"max_response_time_ms"`
	P50ResponseTimeMs  *int    `json:"p50_response_time_ms"`
	P95ResponseTimeMs  *int    `json:"p95_response_time_ms"`
	UptimePercentage   float64 `json:"uptime_percentage"`
}

// * UptimeIncident is an episode: a run of ONE confirmed status other than up
// * (migrations 135 and 275). Status 'down' is an outage. 'inconclusive' is a
// * stretch the checker could not see the site (a bot check, a refusal): the
// * page shows it as "Couldn't check", and it is never downtime. 'degraded' is
// * the pre-23-11-2026 state and is written no more.
// * EndedAt nil = ongoing. Episodes begin at the first CONFIRMED check of the
// * run (after the checker's confirmation), matching the moment notifications
// * fired — not at the first raw blip.
type UptimeIncident struct {
	ID                string     `json:"id"`
	MonitorID         string     `json:"monitor_id"`
	StartedAt         time.Time  `json:"started_at"`
	EndedAt           *time.Time `json:"ended_at"`
	Status            string     `json:"status"`
	FirstErrorMessage *string    `json:"first_error_message"`
	FirstStatusCode   *int       `json:"first_status_code"`
	FailedChecks      int        `json:"failed_checks"`
}

// * UptimeResponseTimeBucket is one time bucket of the response-time series.
// * Percentiles are nil when the bucket has no timed samples (or, for daily
// * buckets, when the day predates the percentile backfill window).
type UptimeResponseTimeBucket struct {
	BucketStart       time.Time `json:"bucket_start"`
	Samples           int       `json:"samples"`
	AvgResponseTimeMs *float64  `json:"avg_response_time_ms"`
	P50ResponseTimeMs *int      `json:"p50_response_time_ms"`
	P95ResponseTimeMs *int      `json:"p95_response_time_ms"`
	MinResponseTimeMs *int      `json:"min_response_time_ms"`
	MaxResponseTimeMs *int      `json:"max_response_time_ms"`
	FailedChecks      int       `json:"failed_checks"`
	DegradedChecks    int       `json:"degraded_checks"`
	// * InconclusiveChecks are in Samples and in neither side of availability: up = Samples - FailedChecks -
	// * DegradedChecks - InconclusiveChecks, availability = up / (up + FailedChecks).
	InconclusiveChecks int `json:"inconclusive_checks"`
}

// * ListUptimeMonitorsBySiteID returns all uptime monitors for a site
func (c *Client) ListUptimeMonitorsBySiteID(ctx context.Context, siteID string) ([]*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := fmt.Sprintf(`
		SELECT %s
		FROM uptime_monitors
		WHERE site_id = $1
		ORDER BY name ASC
	`, uptimeMonitorColumns)
	rows, err := c.getDB().QueryContext(ctx, query, siteID)
	if err != nil {
		return nil, fmt.Errorf("list uptime monitors by site id: %w", err)
	}
	defer rows.Close()

	var monitors []*UptimeMonitor
	for rows.Next() {
		m, err := scanUptimeMonitor(rows)
		if err != nil {
			return nil, fmt.Errorf("list uptime monitors by site id: %w", err)
		}
		monitors = append(monitors, m)
	}
	return monitors, rows.Err()
}

// * GetUptimeMonitorByID returns a monitor by ID, verifying site ownership
func (c *Client) GetUptimeMonitorByID(ctx context.Context, monitorID, siteID string) (*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := fmt.Sprintf(`
		SELECT %s
		FROM uptime_monitors
		WHERE id = $1 AND site_id = $2
	`, uptimeMonitorColumns)
	m, err := scanUptimeMonitor(c.getDB().QueryRowContext(ctx, query, monitorID, siteID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get uptime monitor by id: %w", err)
	}
	return m, nil
}

// * CreateUptimeMonitor creates a new uptime monitor
func (c *Client) CreateUptimeMonitor(ctx context.Context, siteID, name, url string, intervalSeconds, expectedStatus, timeoutSeconds int) (*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	id := uuid.New().String()
	query := fmt.Sprintf(`
		INSERT INTO uptime_monitors (id, site_id, name, url, check_interval_seconds, expected_status_code, timeout_seconds)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING %s
	`, uptimeMonitorColumns)
	m, err := scanUptimeMonitor(c.getDB().QueryRowContext(ctx, query, id, siteID, name, url, intervalSeconds, expectedStatus, timeoutSeconds))
	if err != nil {
		return nil, fmt.Errorf("create uptime monitor: %w", err)
	}
	return m, nil
}

// * UpdateUptimeMonitor updates an existing uptime monitor
func (c *Client) UpdateUptimeMonitor(ctx context.Context, monitorID, siteID, name, url string, intervalSeconds, expectedStatus, timeoutSeconds int, enabled bool) (*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := fmt.Sprintf(`
		UPDATE uptime_monitors
		SET name = $3, url = $4, check_interval_seconds = $5, expected_status_code = $6,
			timeout_seconds = $7, enabled = $8, updated_at = NOW()
		WHERE id = $1 AND site_id = $2
		RETURNING %s
	`, uptimeMonitorColumns)
	m, err := scanUptimeMonitor(c.getDB().QueryRowContext(ctx, query, monitorID, siteID, name, url, intervalSeconds, expectedStatus, timeoutSeconds, enabled))
	if err != nil {
		return nil, fmt.Errorf("update uptime monitor: %w", err)
	}
	return m, nil
}

// * UptimeCheckSpec is a check as the add check popup and its edit write it (the Uptime module, phase 0). The API has
// * validated every field against the team's plan (ruling R33) and the kind's own rules before it reaches here.
type UptimeCheckSpec struct {
	Name                 string
	Kind                 string
	URL                  string
	Config               json.RawMessage
	Places               []string
	CheckIntervalSeconds int
	ExpectedStatusCode   int
	TimeoutSeconds       int
	// * HeartbeatToken is a heartbeat's token (migration 313), nil for every other kind.
	HeartbeatToken *string
}

// * ErrUptimeCheckLimit is CreateUptimeCheck's refusal at the team's checks-a-site limit.
var ErrUptimeCheckLimit = errors.New("the site has as many uptime checks as its plan allows")

// * ErrHeartbeatTokenTaken: another heartbeat has this token (its unique index, migration 313). The popup makes a new
// * one and sends the check again.
var ErrHeartbeatTokenTaken = errors.New("another heartbeat has this token")

// * heartbeatTokenTaken maps the unique index's violation to ErrHeartbeatTokenTaken.
func heartbeatTokenTaken(err error) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == "uq_uptime_monitors_heartbeat_token" {
		return ErrHeartbeatTokenTaken
	}
	return err
}

// * CreateUptimeCheck adds a check to a site, unless the site already has limit checks. The count and the insert run
// * in one transaction holding the site's row, so two adds at once cannot both pass a limit with one place left.
func (c *Client) CreateUptimeCheck(ctx context.Context, siteID string, spec UptimeCheckSpec, limit int) (*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create uptime check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var locked string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM sites WHERE id = $1 FOR UPDATE`, siteID).Scan(&locked); err != nil {
		return nil, fmt.Errorf("create uptime check: lock the site: %w", err)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM uptime_monitors WHERE site_id = $1`, siteID).Scan(&count); err != nil {
		return nil, fmt.Errorf("create uptime check: count the site's checks: %w", err)
	}
	if count >= limit {
		return nil, ErrUptimeCheckLimit
	}
	config := spec.Config
	if len(config) == 0 {
		config = json.RawMessage(`{}`)
	}
	query := fmt.Sprintf(`
		INSERT INTO uptime_monitors (id, site_id, name, url, check_interval_seconds, expected_status_code, timeout_seconds,
			kind, config, places, heartbeat_token)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING %s
	`, uptimeMonitorColumns)
	m, err := scanUptimeMonitor(tx.QueryRowContext(ctx, query, uuid.New().String(), siteID, spec.Name, spec.URL,
		spec.CheckIntervalSeconds, spec.ExpectedStatusCode, spec.TimeoutSeconds, spec.Kind, []byte(config), pq.Array(spec.Places),
		spec.HeartbeatToken))
	if err != nil {
		if taken := heartbeatTokenTaken(err); errors.Is(taken, ErrHeartbeatTokenTaken) {
			return nil, taken
		}
		return nil, fmt.Errorf("create uptime check: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create uptime check: %w", err)
	}
	return m, nil
}

// * UpdateUptimeCheck changes a site's check: everything the popup edits, and whether it runs. The kind is part of
// * the spec, so a check can be changed into another kind; its history stays with it. nil, sql.ErrNoRows when the
// * check is not the site's.
func (c *Client) UpdateUptimeCheck(ctx context.Context, monitorID, siteID string, spec UptimeCheckSpec, enabled bool) (*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	config := spec.Config
	if len(config) == 0 {
		config = json.RawMessage(`{}`)
	}
	query := fmt.Sprintf(`
		UPDATE uptime_monitors
		SET name = $3, url = $4, check_interval_seconds = $5, expected_status_code = $6, timeout_seconds = $7,
			kind = $8, config = $9, places = $10, enabled = $11, heartbeat_token = $12, updated_at = NOW()
		WHERE id = $1 AND site_id = $2
		RETURNING %s
	`, uptimeMonitorColumns)
	m, err := scanUptimeMonitor(c.getDB().QueryRowContext(ctx, query, monitorID, siteID, spec.Name, spec.URL,
		spec.CheckIntervalSeconds, spec.ExpectedStatusCode, spec.TimeoutSeconds, spec.Kind, []byte(config), pq.Array(spec.Places), enabled,
		spec.HeartbeatToken))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		if taken := heartbeatTokenTaken(err); errors.Is(taken, ErrHeartbeatTokenTaken) {
			return nil, taken
		}
		return nil, fmt.Errorf("update uptime check: %w", err)
	}
	return m, nil
}

// * DeleteUptimeMonitor deletes a site's check, and with it its checks, incidents and daily rollups (ON DELETE
// * CASCADE, migrations 029 and 135). False when the check is not the site's.
func (c *Client) DeleteUptimeMonitor(ctx context.Context, monitorID, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `DELETE FROM uptime_monitors WHERE id = $1 AND site_id = $2`, monitorID, siteID)
	if err != nil {
		return false, fmt.Errorf("delete uptime monitor: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("delete uptime monitor: %w", err)
	}
	return n > 0, nil
}

// * InsertUptimeCheck inserts a check result and updates the monitor's displayed status.
// * checkStatus is the raw HTTP result; monitorStatus is the effective status after retry logic.
// * Returns the row's id (what the checker saw on it is kept under it, InsertUptimeCheckSeen) and its
// * DATABASE-stamped checked_at: the incident writers must use
// * this exact instant as an episode boundary, or the opening check falls outside
// * its own episode's [started_at, ended_at) window (Go clock read after the
// * commit lands later than the row's DEFAULT NOW() — review finding, 13-08-2026).
// ! The monitor update is scoped by site_id for defense-in-depth against cross-site mutations.
func (c *Client) InsertUptimeCheck(ctx context.Context, monitorID, siteID, checkStatus, monitorStatus string, responseTimeMs *int, statusCode *int, errorMessage *string) (string, time.Time, error) {
	return c.InsertUptimePlaceCheck(ctx, monitorID, siteID, UptimePlaceGeneva, checkStatus, monitorStatus, responseTimeMs, statusCode, errorMessage)
}

// * InsertUptimePlaceCheck records one check made from place (migration 320) and the monitor's status after it. The
// * monitor's last check and answer time (Geneva's schedule: GetEnabledMonitorsDueForCheck) move only for Geneva's own
// * checks, or for a check that does not name Geneva, whose last check is then any place's.
func (c *Client) InsertUptimePlaceCheck(ctx context.Context, monitorID, siteID, place, checkStatus, monitorStatus string, responseTimeMs *int, statusCode *int, errorMessage *string) (string, time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("insert uptime check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * Insert the check record: status = raw HTTP result, effective_status = retry-adjusted (for aggregation/UI)
	checkQuery := `
		INSERT INTO uptime_checks (monitor_id, status, effective_status, response_time_ms, status_code, error_message, place)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, checked_at
	`
	var checkID string
	var checkedAt time.Time
	err = tx.QueryRowContext(ctx, checkQuery, monitorID, checkStatus, monitorStatus, responseTimeMs, statusCode, errorMessage, place).Scan(&checkID, &checkedAt)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("insert uptime check: %w", err)
	}

	// * Update monitor's displayed status, scoped by site_id for safety
	updateQuery := `
		UPDATE uptime_monitors
		SET last_status = $2,
			last_checked_at = CASE WHEN $5 = 'gva' OR NOT ('gva' = ANY(places)) THEN NOW() ELSE last_checked_at END,
			last_response_time_ms = CASE WHEN $5 = 'gva' OR NOT ('gva' = ANY(places)) THEN $3 ELSE last_response_time_ms END
		WHERE id = $1 AND site_id = $4
	`
	_, err = tx.ExecContext(ctx, updateQuery, monitorID, monitorStatus, responseTimeMs, siteID, place)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("insert uptime check: %w", err)
	}

	return checkID, checkedAt, tx.Commit()
}

// * GetEnabledMonitorsDueForCheck returns all enabled monitors that need checking.
// * 🔴 The demo site's monitors are never due: it is a synthetic site whose uptime rows the demo
// * generator writes, and its .example domain resolves nowhere, so a real check would record it
// * down within minutes. NOT EXISTS, not a JOIN: uptimeMonitorColumns is unqualified and sites shares
// * id, name, created_at and updated_at with it.
// * (an internal note §5b, E8)
func (c *Client) GetEnabledMonitorsDueForCheck(ctx context.Context) ([]*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := fmt.Sprintf(`
		SELECT %s
		FROM uptime_monitors
		WHERE enabled = true
			AND ((kind <> 'heartbeat' AND (last_checked_at IS NULL
				OR last_checked_at + (check_interval_seconds * interval '1 second') <= NOW()))
			-- A heartbeat (migration 313) is due with a ping to record, or once overdue (no call within its interval
			-- and its grace) and not looked at within its interval: a missed run is one down check an interval.
			OR (kind = 'heartbeat' AND (last_ping_at > COALESCE(last_checked_at, '-infinity'::timestamptz)
				OR (COALESCE(last_ping_at, created_at)
						+ ((check_interval_seconds + COALESCE((config ->> 'grace')::int, 0)) * interval '1 second') <= NOW()
					AND COALESCE(last_checked_at, created_at) + (check_interval_seconds * interval '1 second') <= NOW()))))
			AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = uptime_monitors.site_id AND s.is_demo)
			AND kind = ANY($1)
			-- * Geneva runs the checks that name it (migration 306's places); the workers run the other places (320).
			AND 'gva' = ANY(places)
		ORDER BY last_checked_at ASC NULLS FIRST
	`, uptimeMonitorColumns)
	rows, err := c.getDB().QueryContext(ctx, query, pq.Array(UptimeRunnableKinds))
	if err != nil {
		return nil, fmt.Errorf("get enabled monitors due for check: %w", err)
	}
	defer rows.Close()

	var monitors []*UptimeMonitor
	for rows.Next() {
		m, err := scanUptimeMonitor(rows)
		if err != nil {
			return nil, fmt.Errorf("get enabled monitors due for check: %w", err)
		}
		monitors = append(monitors, m)
	}
	return monitors, rows.Err()
}

// * GetUptimeDailyStats returns aggregated daily stats for a monitor over a date range
func (c *Client) GetUptimeDailyStats(ctx context.Context, monitorID string, startDate, endDate string) ([]*UptimeDailyStat, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT monitor_id, date::text, total_checks, successful_checks, failed_checks,
			degraded_checks, inconclusive_checks, avg_response_time_ms, min_response_time_ms, max_response_time_ms,
			p50_response_time_ms, p95_response_time_ms, uptime_percentage
		FROM uptime_daily_stats
		WHERE monitor_id = $1 AND date >= $2::date AND date <= $3::date
		ORDER BY date ASC
	`
	rows, err := c.getDB().QueryContext(ctx, query, monitorID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get uptime daily stats: %w", err)
	}
	defer rows.Close()

	var stats []*UptimeDailyStat
	for rows.Next() {
		var s UptimeDailyStat
		if err := rows.Scan(
			&s.MonitorID, &s.Date, &s.TotalChecks, &s.SuccessfulChecks,
			&s.FailedChecks, &s.DegradedChecks, &s.InconclusiveChecks, &s.AvgResponseTimeMs,
			&s.MinResponseTimeMs, &s.MaxResponseTimeMs,
			&s.P50ResponseTimeMs, &s.P95ResponseTimeMs, &s.UptimePercentage,
		); err != nil {
			return nil, fmt.Errorf("get uptime daily stats: %w", err)
		}
		stats = append(stats, &s)
	}
	return stats, rows.Err()
}

// * GetUptimeDailyStatsForSite returns daily stats for ALL monitors of a site
func (c *Client) GetUptimeDailyStatsForSite(ctx context.Context, siteID string, startDate, endDate string) ([]*UptimeDailyStat, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT uds.monitor_id, uds.date::text, uds.total_checks, uds.successful_checks,
			uds.failed_checks, uds.degraded_checks, uds.inconclusive_checks, uds.avg_response_time_ms,
			uds.min_response_time_ms, uds.max_response_time_ms,
			uds.p50_response_time_ms, uds.p95_response_time_ms, uds.uptime_percentage
		FROM uptime_daily_stats uds
		JOIN uptime_monitors um ON um.id = uds.monitor_id
		WHERE um.site_id = $1 AND uds.date >= $2::date AND uds.date <= $3::date
		ORDER BY uds.monitor_id, uds.date ASC
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get uptime daily stats for site: %w", err)
	}
	defer rows.Close()

	var stats []*UptimeDailyStat
	for rows.Next() {
		var s UptimeDailyStat
		if err := rows.Scan(
			&s.MonitorID, &s.Date, &s.TotalChecks, &s.SuccessfulChecks,
			&s.FailedChecks, &s.DegradedChecks, &s.InconclusiveChecks, &s.AvgResponseTimeMs,
			&s.MinResponseTimeMs, &s.MaxResponseTimeMs,
			&s.P50ResponseTimeMs, &s.P95ResponseTimeMs, &s.UptimePercentage,
		); err != nil {
			return nil, fmt.Errorf("get uptime daily stats for site: %w", err)
		}
		stats = append(stats, &s)
	}
	return stats, rows.Err()
}

// * AggregateUptimeDailyStats aggregates checks into daily stats using effective_status
// * (retry-confirmed status) so uptime % matches what the monitor displayed. Falls back to status if effective_status is null (legacy rows).
// * Only inserts/updates if there are actual checks for that window (HAVING COUNT(*) > 0).
// *
// * The day KEY ($2) and the check WINDOW ($3, $4) are separate on purpose
// * (22-08-2026 site-timezone alignment, superseding decision D5): the caller
// * computes [start, end) as the SITE's calendar day, so the bucket boundary
// * is the site's midnight, never the server session zone that a bare
// * `$2::date` cast used to imply. Rows written here carry day_basis 'site';
// * a recompute that lands on a legacy 'utc' date key flips it — the row is
// * now a site-day row.
func (c *Client) AggregateUptimeDailyStats(ctx context.Context, monitorID string, date string, start, end time.Time) error {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	// * Availability counts only what a check LEARNED (23-11-2026): up ÷ (up + down). An inconclusive check (a bot
	// * check, a refusal) is in total_checks and in its own column, and on neither side of the percentage; so is a
	// * legacy 'degraded' one. A day with no up and no down check has nothing to divide and stores 100, which no
	// * reader shows: the page works from the counts and draws such a day as not measured.
	// * The response-time figures leave out the checks whose RAW result is inconclusive: a challenge page's
	// * 100 ms is the firewall's own answer, not the site's.
	query := `
		INSERT INTO uptime_daily_stats (monitor_id, date, total_checks, successful_checks,
			failed_checks, degraded_checks, inconclusive_checks, avg_response_time_ms, min_response_time_ms,
			max_response_time_ms, p50_response_time_ms, p95_response_time_ms, uptime_percentage, day_basis)
		SELECT
			$1,
			$2::date,
			COUNT(*),
			COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'up'),
			COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'down'),
			COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'degraded'),
			COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'inconclusive'),
			COALESCE(AVG(response_time_ms) FILTER (WHERE status <> 'inconclusive'), 0),
			MIN(response_time_ms) FILTER (WHERE status <> 'inconclusive'),
			MAX(response_time_ms) FILTER (WHERE status <> 'inconclusive'),
			(percentile_cont(0.5)  WITHIN GROUP (ORDER BY response_time_ms) FILTER (WHERE status <> 'inconclusive'))::int,
			(percentile_cont(0.95) WITHIN GROUP (ORDER BY response_time_ms) FILTER (WHERE status <> 'inconclusive'))::int,
			COALESCE(
				(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'up')::numeric
					/ NULLIF(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) IN ('up', 'down')), 0)) * 100,
				100.00
			),
			'site'
		FROM uptime_checks
		WHERE monitor_id = $1
			AND checked_at >= $3
			AND checked_at < $4
		HAVING COUNT(*) > 0
		ON CONFLICT (monitor_id, date) DO UPDATE SET
			total_checks = EXCLUDED.total_checks,
			successful_checks = EXCLUDED.successful_checks,
			failed_checks = EXCLUDED.failed_checks,
			degraded_checks = EXCLUDED.degraded_checks,
			inconclusive_checks = EXCLUDED.inconclusive_checks,
			avg_response_time_ms = EXCLUDED.avg_response_time_ms,
			min_response_time_ms = EXCLUDED.min_response_time_ms,
			max_response_time_ms = EXCLUDED.max_response_time_ms,
			p50_response_time_ms = EXCLUDED.p50_response_time_ms,
			p95_response_time_ms = EXCLUDED.p95_response_time_ms,
			uptime_percentage = EXCLUDED.uptime_percentage,
			day_basis = EXCLUDED.day_basis
	`
	_, err := c.getDB().ExecContext(ctx, query, monitorID, date, start, end)
	if err != nil {
		return fmt.Errorf("aggregate uptime daily stats: %w", err)
	}
	return nil
}

// * DeleteUptimeUtcBasisRows removes 'utc'-basis rollup rows from a span the
// * recompute has just rewritten under site-day keys. An upsert that lands on
// * the same date key already flipped its basis; what this catches is the
// * orphan whose date key SHIFTED by a day at the site's UTC offset — leaving
// * it would double-count the same checks under two calendars.
func (c *Client) DeleteUptimeUtcBasisRows(ctx context.Context, monitorID string, fromDate string) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		DELETE FROM uptime_daily_stats
		WHERE monitor_id = $1 AND day_basis = 'utc' AND date >= $2::date
	`, monitorID, fromDate)
	if err != nil {
		return 0, fmt.Errorf("delete uptime utc-basis rows: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// * UptimeMonitorTimezone pairs a monitor with its site's timezone — the unit
// * cmd/recompute-uptime-daily iterates.
type UptimeMonitorTimezone struct {
	MonitorID string
	SiteID    string
	Timezone  string
}

// * ListUptimeMonitorTimezones returns every monitor with its site's timezone.
func (c *Client) ListUptimeMonitorTimezones(ctx context.Context) ([]UptimeMonitorTimezone, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.id, m.site_id, COALESCE(s.timezone, 'UTC')
		FROM uptime_monitors m
		JOIN sites s ON s.id = m.site_id
		ORDER BY m.id
	`)
	if err != nil {
		return nil, fmt.Errorf("list uptime monitor timezones: %w", err)
	}
	defer rows.Close()

	var out []UptimeMonitorTimezone
	for rows.Next() {
		var mt UptimeMonitorTimezone
		if err := rows.Scan(&mt.MonitorID, &mt.SiteID, &mt.Timezone); err != nil {
			return nil, fmt.Errorf("list uptime monitor timezones: %w", err)
		}
		out = append(out, mt)
	}
	return out, rows.Err()
}

// * GetOldestUptimeCheckAt returns the oldest surviving raw check instant for
// * a monitor, or nil when none survive — the hard floor of what the
// * recompute can re-bucket (checks purge at the retention window).
func (c *Client) GetOldestUptimeCheckAt(ctx context.Context, monitorID string) (*time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var oldest sql.NullTime
	err := c.getDB().QueryRowContext(ctx,
		`SELECT MIN(checked_at) FROM uptime_checks WHERE monitor_id = $1`,
		monitorID).Scan(&oldest)
	if err != nil {
		return nil, fmt.Errorf("get oldest uptime check: %w", err)
	}
	if !oldest.Valid {
		return nil, nil
	}
	t := oldest.Time
	return &t, nil
}

// * CountUptimeUtcBasisRowsFrom counts 'utc'-basis rollup rows at or after
// * fromDate — the recompute's convergence signal: after -apply it must be 0
// * in the recomputed span.
func (c *Client) CountUptimeUtcBasisRowsFrom(ctx context.Context, monitorID string, fromDate string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var n int
	err := c.getDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM uptime_daily_stats
		WHERE monitor_id = $1 AND day_basis = 'utc' AND date >= $2::date
	`, monitorID, fromDate).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count uptime utc-basis rows: %w", err)
	}
	return n, nil
}

// * GetUptimeUtcBasisBoundary returns the newest 'utc'-basis rollup date within
// * the range for any of the site's monitors, or nil when the whole range is
// * site-day rows. This is what lets the UI say "days before X are UTC days"
// * instead of silently mixing calendars — the 114 monitor-days older than the
// * raw-check retention can never be re-bucketed (measured 22-08-2026).
func (c *Client) GetUptimeUtcBasisBoundary(ctx context.Context, siteID string, startDate, endDate string) (*string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var boundary *string
	err := c.getDB().QueryRowContext(ctx, `
		SELECT to_char(MAX(s.date), 'YYYY-MM-DD')
		FROM uptime_daily_stats s
		JOIN uptime_monitors m ON m.id = s.monitor_id
		WHERE m.site_id = $1 AND s.day_basis = 'utc'
			AND s.date >= $2::date AND s.date <= $3::date
	`, siteID, startDate, endDate).Scan(&boundary)
	if err != nil {
		return nil, fmt.Errorf("get uptime utc-basis boundary: %w", err)
	}
	return boundary, nil
}

// * GetConsecutiveUptimeResults returns how many of a monitor's newest checks, counted back from the latest, had
// * the given RAW result, stopping at the first check that had another one.
// * RAW status, not effective_status: the confirmation question is "have the last N checks all said this?", and
// * during the grace period the effective status still carries what the monitor showed before, so counting by it
// * would never reach N.
// * The SAME result, not "any failure" (23-11-2026): a run of bot checks followed by one timeout is one timeout.
// * Counting every non-up check together confirmed an outage on its first timeout after hours of refusals.
func (c *Client) GetConsecutiveUptimeResults(ctx context.Context, monitorID, result string, maxLookback int) (int, error) {
	return c.GetConsecutiveUptimePlaceResults(ctx, monitorID, UptimePlaceGeneva, result, maxLookback)
}

// * GetConsecutiveUptimePlaceResults counts as GetConsecutiveUptimeResults does, over one place's checks only (migration
// * 320): each place confirms its own results, so another place's checks between them neither break nor extend its run.
func (c *Client) GetConsecutiveUptimePlaceResults(ctx context.Context, monitorID, place, result string, maxLookback int) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * A check kept as planned work ('maintenance') ends the run: failures inside a window confirm nothing after it.
	query := `
		SELECT status, COALESCE(effective_status, status)
		FROM uptime_checks
		WHERE monitor_id = $1 AND place = $3
		ORDER BY checked_at DESC
		LIMIT $2
	`
	rows, err := c.getDB().QueryContext(ctx, query, monitorID, maxLookback, place)
	if err != nil {
		return 0, fmt.Errorf("get consecutive uptime results: %w", err)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var status, effective string
		if err := rows.Scan(&status, &effective); err != nil {
			return count, fmt.Errorf("get consecutive uptime results: %w", err)
		}
		if status != result || effective == EffectiveStatusMaintenance {
			break
		}
		count++
	}
	return count, rows.Err()
}

// * GetRecentUptimeChecks returns the most recent checks for a monitor (status = raw, effective_status = retry-adjusted).
func (c *Client) GetRecentUptimeChecks(ctx context.Context, monitorID string, limit int) ([]*UptimeCheck, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT id, monitor_id, status, effective_status, response_time_ms, status_code, error_message, checked_at
		FROM uptime_checks
		WHERE monitor_id = $1
		ORDER BY checked_at DESC
		LIMIT $2
	`
	rows, err := c.getDB().QueryContext(ctx, query, monitorID, limit)
	if err != nil {
		return nil, fmt.Errorf("get recent uptime checks: %w", err)
	}
	defer rows.Close()

	var checks []*UptimeCheck
	for rows.Next() {
		var ch UptimeCheck
		if err := rows.Scan(
			&ch.ID, &ch.MonitorID, &ch.Status, &ch.EffectiveStatus, &ch.ResponseTimeMs,
			&ch.StatusCode, &ch.ErrorMessage, &ch.CheckedAt,
		); err != nil {
			return nil, fmt.Errorf("get recent uptime checks: %w", err)
		}
		checks = append(checks, &ch)
	}
	return checks, rows.Err()
}

// * GetUptimeChecksBetween returns the checks a monitor made between two instants (both included), OLDEST first, at
// * most limit: an incident's "Checks during it" on the Uptime module's page (beta uptime-module), the first failed
// * checks and then the recovery. Served by idx_uptime_checks_monitor_checked; the raw checks are kept for the
// * retention window, so an older window answers nothing.
func (c *Client) GetUptimeChecksBetween(ctx context.Context, monitorID string, from, to time.Time, limit int) ([]*UptimeCheck, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT id, monitor_id, status, effective_status, response_time_ms, status_code, error_message, checked_at
		FROM uptime_checks
		WHERE monitor_id = $1 AND checked_at >= $2 AND checked_at <= $3
		ORDER BY checked_at ASC
		LIMIT $4
	`
	rows, err := c.getDB().QueryContext(ctx, query, monitorID, from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("get uptime checks between: %w", err)
	}
	defer rows.Close()

	checks := []*UptimeCheck{}
	for rows.Next() {
		var ch UptimeCheck
		if err := rows.Scan(
			&ch.ID, &ch.MonitorID, &ch.Status, &ch.EffectiveStatus, &ch.ResponseTimeMs,
			&ch.StatusCode, &ch.ErrorMessage, &ch.CheckedAt,
		); err != nil {
			return nil, fmt.Errorf("get uptime checks between: %w", err)
		}
		checks = append(checks, &ch)
	}
	return checks, rows.Err()
}

// * GetOverallUptimePercentage returns the overall uptime percentage for a monitor over a date range
func (c *Client) GetOverallUptimePercentage(ctx context.Context, monitorID string, startDate, endDate string) (float64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT COALESCE(
			(SUM(successful_checks)::numeric / NULLIF(SUM(total_checks), 0)) * 100,
			100.00
		)
		FROM uptime_daily_stats
		WHERE monitor_id = $1 AND date >= $2::date AND date <= $3::date
	`
	var pct float64
	err := c.getDB().QueryRowContext(ctx, query, monitorID, startDate, endDate).Scan(&pct)
	if err != nil {
		return 100.0, fmt.Errorf("get overall uptime percentage: %w", err)
	}
	return pct, nil
}

// * UpdateMonitorTLS records a TLS observation from the checker's own handshake.
// * Scoped by site_id like InsertUptimeCheck, for the same defense-in-depth reason.
func (c *Client) UpdateMonitorTLS(ctx context.Context, monitorID, siteID string, expiresAt time.Time, issuer string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE uptime_monitors
		SET tls_expires_at = $3, tls_issuer = $4, tls_checked_at = NOW()
		WHERE id = $1 AND site_id = $2
	`
	if _, err := c.getDB().ExecContext(ctx, query, monitorID, siteID, expiresAt, issuer); err != nil {
		return fmt.Errorf("update monitor tls: %w", err)
	}
	return nil
}

// * UptimeNoticeSite is the site a monitor's email is about: the team that is told and the address the email names.
type UptimeNoticeSite struct {
	// * OrganizationID is empty for a site without a team: nobody is told.
	OrganizationID string
	Domain         string
	// * MonitorURL is what the monitor checks now. A person can change it in place, on the same monitor; a result
	// * that was read at another URL is about that other URL.
	MonitorURL string
	// * What a check's alerts say and who they go to (phase 7), read in the same statement so a check and its settings
	// * are of one moment: the site's time zone (the alerts' times), the check's name, kind and settings (a port
	// * check's port), and who gets its outage emails (team, admins, me or off; AlertEmailUser is the member 'me' names).
	SiteID         string
	Timezone       string
	MonitorName    string
	MonitorKind    string
	MonitorConfig  json.RawMessage
	AlertEmail     string
	AlertEmailUser *string
}

// * UptimeNoticeSiteOf reads who a monitor's email goes to, which address it names and what the monitor checks now,
// * and only while the monitor still exists: nil, and no error, when it does not.
// *
// * 🔴 One statement, on purpose. A check reads its monitor once and may take the monitor's whole timeout; by the
// * time it has something to say, the monitor can be gone or replaced. A site's default monitor is deleted and made
// * anew for the new address, with a new id, in the transaction that changes the site's address
// * (ChangeSiteAddress). Read in one statement, the monitor and the site's address are of one moment: either both
// * from before that change (the email names the address that was checked) or the monitor is gone (no email).
// * Read in two, a change between them made an email name the site's NEW address for a result about the old one.
// *
// * The monitor's id is what that rests on, not its URL: the default monitor is REPLACED, never pointed elsewhere.
// * Whether the URL the result was read at is still the monitor's is the caller's question, and the two kinds of
// * email answer it differently (uptime.recordCheck and uptime.notifyTLSStep say why).
func (c *Client) UptimeNoticeSiteOf(ctx context.Context, monitorID string) (*UptimeNoticeSite, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var site UptimeNoticeSite
	var config []byte
	err := c.getDB().QueryRowContext(ctx, `
		SELECT COALESCE(s.organization_id::text, ''), s.domain, m.url, s.id, COALESCE(NULLIF(s.timezone, ''), 'UTC'),
		       m.name, m.kind, m.config, m.alert_email, m.alert_email_user
		  FROM uptime_monitors m
		  JOIN sites s ON s.id = m.site_id
		 WHERE m.id = $1`, monitorID).Scan(&site.OrganizationID, &site.Domain, &site.MonitorURL, &site.SiteID, &site.Timezone,
		&site.MonitorName, &site.MonitorKind, &config, &site.AlertEmail, &site.AlertEmailUser)
	site.MonitorConfig = config
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the site a monitor's email is about: %w", err)
	}
	return &site, nil
}

// * MarkTLSExpiryNotified stores WHICH NotAfter the expiry notification fired
// * for. The notification re-arms automatically when the certificate is renewed
// * because a new cert carries a different NotAfter.
func (c *Client) MarkTLSExpiryNotified(ctx context.Context, monitorID string, notAfter time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE uptime_monitors SET tls_expiry_notified_for = $2 WHERE id = $1`
	if _, err := c.getDB().ExecContext(ctx, query, monitorID, notAfter); err != nil {
		return fmt.Errorf("mark tls expiry notified: %w", err)
	}
	return nil
}

// * MarkTLSExpirySoonNotified is MarkTLSExpiryNotified for the 3-day email (migration 258).
func (c *Client) MarkTLSExpirySoonNotified(ctx context.Context, monitorID string, notAfter time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE uptime_monitors SET tls_expiry_soon_notified_for = $2 WHERE id = $1`
	if _, err := c.getDB().ExecContext(ctx, query, monitorID, notAfter); err != nil {
		return fmt.Errorf("mark tls expiry soon notified: %w", err)
	}
	return nil
}

// * MarkTLSExpiredNotified is MarkTLSExpiryNotified for the expired email (migration 258).
func (c *Client) MarkTLSExpiredNotified(ctx context.Context, monitorID string, notAfter time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `UPDATE uptime_monitors SET tls_expired_notified_for = $2 WHERE id = $1`
	if _, err := c.getDB().ExecContext(ctx, query, monitorID, notAfter); err != nil {
		return fmt.Errorf("mark tls expired notified: %w", err)
	}
	return nil
}

// * OpenUptimeIncident is a monitor's open downtime episode with what the
// * still-down email needs: the site, its domain and workspace, and the start.
type OpenUptimeIncident struct {
	MonitorID      string
	SiteID         string
	Domain         string
	OrganizationID string
	StartedAt      time.Time
}

// * GetOpenUptimeIncident returns the monitor's open episode that reached
// * DOWN (a degraded-only episode had no down email to follow), on an
// * enabled monitor of a live site; nil when there is none. The partial
// * unique index allows one open episode per monitor.
func (c *Client) GetOpenUptimeIncident(ctx context.Context, monitorID string) (*OpenUptimeIncident, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var inc OpenUptimeIncident
	err := c.getDB().QueryRowContext(ctx, `
		SELECT i.monitor_id, m.site_id, s.domain, COALESCE(s.organization_id::text, ''), i.started_at
		  FROM uptime_incidents i
		  JOIN uptime_monitors m ON m.id = i.monitor_id
		  JOIN sites s ON s.id = m.site_id
		 WHERE i.monitor_id = $1
		   AND i.ended_at IS NULL
		   AND i.status = 'down'
		   AND m.enabled
		   AND s.deleted_at IS NULL`, monitorID).
		Scan(&inc.MonitorID, &inc.SiteID, &inc.Domain, &inc.OrganizationID, &inc.StartedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get open uptime incident: %w", err)
	}
	return &inc, nil
}

// * UpsertOpenUptimeIncident records a monitor's confirmed change to a status other than up, at startedAt (the
// * confirming check's own checked_at).
// *
// * An episode is a run of ONE status (23-11-2026). If the monitor's open episode has ANOTHER status, it is closed
// * at startedAt and a new one opens from the same instant: going from "couldn't check" to down must not date the
// * outage back to when the bot check began, and going from down to "couldn't check" must not let an outage run on
// * through time nobody saw the site. (Before, a degraded episode was upgraded in place to down and kept its
// * start.) If the open episode already has this status, nothing changes: the partial unique index is the arbiter,
// * which also keeps the lockless multi-replica fallback safe.
// * Returns the OPEN EPISODE's started_at, the key of the down notification's dedup (spec §5.3): a second
// * confirmation inside the same open outage answers with the ORIGINAL start, never this call's argument, and so
// * never mints a second notification for one outage.
func (c *Client) UpsertOpenUptimeIncident(ctx context.Context, monitorID string, startedAt time.Time, status string, statusCode *int, errorMessage *string) (time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("upsert open uptime incident: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// * Close an open episode of another status at the instant the new one begins, so the two meet exactly
	// * (GetUptimeOutageEndingAt walks such meetings back). failed_checks as CloseUptimeIncident counts it.
	if _, err := tx.ExecContext(ctx, `
		UPDATE uptime_incidents SET
			ended_at = GREATEST($2::timestamptz, started_at),
			failed_checks = (
				SELECT COUNT(*) FROM uptime_checks c
				WHERE c.monitor_id = $1
					AND c.checked_at >= uptime_incidents.started_at
					AND c.checked_at < $2
					AND COALESCE(c.effective_status, c.status) NOT IN ('up', 'maintenance')
			),
			updated_at = NOW()
		WHERE monitor_id = $1 AND ended_at IS NULL AND status <> $3
	`, monitorID, startedAt, status); err != nil {
		return time.Time{}, fmt.Errorf("upsert open uptime incident (close the previous kind): %w", err)
	}

	var episodeStartedAt time.Time
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO uptime_incidents (monitor_id, started_at, status, first_error_message, first_status_code)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (monitor_id) WHERE ended_at IS NULL DO UPDATE SET
			updated_at = NOW()
		RETURNING started_at
	`, monitorID, startedAt, status, errorMessage, statusCode).Scan(&episodeStartedAt); err != nil {
		return time.Time{}, fmt.Errorf("upsert open uptime incident: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, fmt.Errorf("upsert open uptime incident: %w", err)
	}
	return episodeStartedAt, nil
}

// * UptimeOutageChain is what GetUptimeOutageEndingAt found: whether the chain of episodes held an outage, when
// * its first outage began, the seconds its outages lasted together, and what the check that opened the first outage
// * got (its error and its status code, as the episode keeps them): the cause a recovery's alert names (phase 7).
type UptimeOutageChain struct {
	ReachedDown      bool
	FirstDownAt      time.Time
	DownSeconds      int
	FirstDownMessage *string
	FirstDownCode    *int
}

// * GetUptimeOutageEndingAt reads the unbroken chain of a monitor's episodes that ends at endedAt (each one ending
// * at the instant the next began) and reports the outages in it. It is how a recovery decides whether a "back
// * online" is owed: a site that went down, then sat behind a bot check, then answered again closes a "couldn't
// * check" episode, but the reader received a "down" for the outage before it. DownSeconds counts the outage
// * episodes only: time the checker could not see the site is not claimed as downtime.
// * A zero-length episode cannot join a chain (it would join itself), hence started_at < ended_at below.
func (c *Client) GetUptimeOutageEndingAt(ctx context.Context, monitorID string, endedAt time.Time) (UptimeOutageChain, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var firstDown sql.NullTime
	var seconds int64
	var message sql.NullString
	var code sql.NullInt64
	err := c.getDB().QueryRowContext(ctx, `
		WITH RECURSIVE chain AS (
			SELECT started_at, ended_at, status, first_error_message, first_status_code
			  FROM uptime_incidents
			 WHERE monitor_id = $1 AND ended_at = $2
			UNION ALL
			SELECT i.started_at, i.ended_at, i.status, i.first_error_message, i.first_status_code
			  FROM uptime_incidents i
			  JOIN chain ch ON i.ended_at = ch.started_at
			 WHERE i.monitor_id = $1 AND i.started_at < i.ended_at
		)
		SELECT MIN(started_at) FILTER (WHERE status = 'down'),
		       COALESCE(ROUND(SUM(EXTRACT(EPOCH FROM (ended_at - started_at))) FILTER (WHERE status = 'down')), 0)::bigint,
		       (ARRAY_AGG(first_error_message ORDER BY started_at) FILTER (WHERE status = 'down'))[1],
		       (ARRAY_AGG(first_status_code ORDER BY started_at) FILTER (WHERE status = 'down'))[1]
		  FROM chain
	`, monitorID, endedAt).Scan(&firstDown, &seconds, &message, &code)
	if err != nil {
		return UptimeOutageChain{}, fmt.Errorf("get uptime outage ending at: %w", err)
	}
	if !firstDown.Valid {
		return UptimeOutageChain{}, nil
	}
	out := UptimeOutageChain{ReachedDown: true, FirstDownAt: firstDown.Time, DownSeconds: int(seconds)}
	if message.Valid {
		out.FirstDownMessage = &message.String
	}
	if code.Valid {
		c := int(code.Int64)
		out.FirstDownCode = &c
	}
	return out, nil
}

// * CloseUptimeIncident ends the open episode, of whatever status, at a
// * confirmed recovery and finalizes failed_checks from the raw rows the
// * episode spans (raw retention is 90 days; an episode is always far inside
// * it at close time): the checks whose confirmed status was not up, which
// * for a "couldn't check" episode are the checks that could not see the
// * site. Returns nil without error when no episode was open — e.g. a monitor
// * recovering from a pre-migration state.
func (c *Client) CloseUptimeIncident(ctx context.Context, monitorID string, endedAt time.Time) (*UptimeIncident, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE uptime_incidents SET
			ended_at = $2,
			failed_checks = (
				SELECT COUNT(*) FROM uptime_checks c
				WHERE c.monitor_id = $1
					AND c.checked_at >= uptime_incidents.started_at
					AND c.checked_at < $2
					AND COALESCE(c.effective_status, c.status) NOT IN ('up', 'maintenance')
			),
			updated_at = NOW()
		WHERE monitor_id = $1 AND ended_at IS NULL
		RETURNING id, monitor_id, started_at, ended_at, status, first_error_message, first_status_code, failed_checks
	`
	var i UptimeIncident
	err := c.getDB().QueryRowContext(ctx, query, monitorID, endedAt).Scan(
		&i.ID, &i.MonitorID, &i.StartedAt, &i.EndedAt, &i.Status,
		&i.FirstErrorMessage, &i.FirstStatusCode, &i.FailedChecks,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("close uptime incident: %w", err)
	}
	return &i, nil
}

// * ListUptimeIncidentsForSite returns episodes OVERLAPPING the date range
// * (an incident that started before the range but ended inside it — or is
// * still open — belongs in the list), newest first. failed_checks is stored
// * when an episode closes; for an OPEN one it is counted here, so an ongoing
// * episode never reads "0 checks" (it did until 23-11-2026).
func (c *Client) ListUptimeIncidentsForSite(ctx context.Context, siteID string, startDate, endDate string, limit int) ([]*UptimeIncident, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT i.id, i.monitor_id, i.started_at, i.ended_at, i.status,
			i.first_error_message, i.first_status_code,
			CASE WHEN i.ended_at IS NULL THEN (
				SELECT COUNT(*) FROM uptime_checks c
				 WHERE c.monitor_id = i.monitor_id
				   AND c.checked_at >= i.started_at
				   AND COALESCE(c.effective_status, c.status) NOT IN ('up', 'maintenance'))
			ELSE i.failed_checks END
		FROM uptime_incidents i
		JOIN uptime_monitors um ON um.id = i.monitor_id
		WHERE um.site_id = $1
			AND i.started_at < ($3::date + interval '1 day')
			AND (i.ended_at IS NULL OR i.ended_at >= $2::date)
		ORDER BY i.started_at DESC
		LIMIT $4
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID, startDate, endDate, limit)
	if err != nil {
		return nil, fmt.Errorf("list uptime incidents for site: %w", err)
	}
	defer rows.Close()

	var incidents []*UptimeIncident
	for rows.Next() {
		var i UptimeIncident
		if err := rows.Scan(
			&i.ID, &i.MonitorID, &i.StartedAt, &i.EndedAt, &i.Status,
			&i.FirstErrorMessage, &i.FirstStatusCode, &i.FailedChecks,
		); err != nil {
			return nil, fmt.Errorf("list uptime incidents for site: %w", err)
		}
		incidents = append(incidents, &i)
	}
	return incidents, rows.Err()
}

// * UptimeResponseTimeSummary is the range-wide latency rollup that heads the
// * series. Exact percentiles exist only where raw checks do (the hourly
// * source); the daily source cannot re-derive range-wide percentiles from
// * per-day ones, so there they stay nil and the client falls back to avg —
// * labeled, never fabricated.
type UptimeResponseTimeSummary struct {
	Samples            int      `json:"samples"`
	AvgResponseTimeMs  *float64 `json:"avg_response_time_ms"`
	P50ResponseTimeMs  *int     `json:"p50_response_time_ms"`
	P95ResponseTimeMs  *int     `json:"p95_response_time_ms"`
	FailedChecks       int      `json:"failed_checks"`
	DegradedChecks     int      `json:"degraded_checks"`
	InconclusiveChecks int      `json:"inconclusive_checks"`
}

// * ReconcileUptimeIncidents makes the episode invariant LEVEL-triggered.
// * The checker's transition writes are the fast path, but they are
// * edge-triggered and can be missed: the rolling-deploy window (old pods
// * record recoveries but cannot close), a swallowed open/close error, or a
// * monitor disabled mid-outage would otherwise strand state forever — and a
// * stranded open episode absorbs the NEXT real outage via the partial-index
// * upsert (review finding, 13-08-2026). Run every checker tick; both
// * statements touch only inconsistent rows, which is almost always zero.
// *
// * An episode is a run of ONE confirmed status (23-11-2026), so both rules
// * compare the episode's status with the monitor's.
// * Rule 1 — close: an open episode whose monitor now shows another status
// * (up, or the other kind of trouble), or is no longer monitored, ends at the
// * first check after it started whose confirmed status is not the episode's,
// * falling back to the monitor's last observation (monitoring stopped;
// * what happened beyond it is unknown, and is never fabricated).
// * Rule 2 — open: a monitor confirmed down or inconclusive with NO open
// * episode (a lost upsert) gets one of that status, started at the first
// * check of its current run of that status — the same islands rule as the
// * migration-136 backfill.
// * 🔴 Rule 2 never starts an episode before the monitor's last episode ended.
// * A monitor turned off and on again in the middle of a bad run had its
// * episode closed by rule 1 (no healthy check, so at its last observation),
// * and rule 2 then opened a second one from the first check of the SAME run:
// * two episodes over the same weeks, the downtime charged twice (found in
// * production 23-11-2026). The second now begins where the first ended.
// *
// * 🔴 Neither rule touches the demo site's monitors: a synthetic site whose monitors, checks and
// * episodes the demo generator writes, and owns what they say. The repair must not close an
// * episode the generator left open, nor open one it never wrote.
// * (an internal note §5b, E8)
func (c *Client) ReconcileUptimeIncidents(ctx context.Context) error {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	closeQuery := `
		WITH closing AS (
			SELECT i.id,
				GREATEST(i.started_at, COALESCE(
					(SELECT MIN(c.checked_at) FROM uptime_checks c
					  WHERE c.monitor_id = i.monitor_id
						AND c.checked_at >= i.started_at
						AND COALESCE(c.effective_status, c.status) NOT IN (i.status, 'maintenance')),
					m.last_checked_at,
					NOW())) AS end_at
			FROM uptime_incidents i
			JOIN uptime_monitors m ON m.id = i.monitor_id
			WHERE i.ended_at IS NULL
			  AND (m.last_status <> i.status OR m.enabled = false)
			  AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = m.site_id AND s.is_demo)
		)
		UPDATE uptime_incidents i
		SET ended_at = cl.end_at,
			failed_checks = (SELECT COUNT(*) FROM uptime_checks c
				  WHERE c.monitor_id = i.monitor_id
					AND c.checked_at >= i.started_at
					AND c.checked_at < cl.end_at
					AND COALESCE(c.effective_status, c.status) NOT IN ('up', 'maintenance')),
			updated_at = NOW()
		FROM closing cl
		WHERE cl.id = i.id
	`
	if _, err := c.getDB().ExecContext(ctx, closeQuery); err != nil {
		return fmt.Errorf("reconcile uptime incidents (close): %w", err)
	}

	openQuery := `
		INSERT INTO uptime_incidents (monitor_id, started_at, status, first_error_message, first_status_code)
		SELECT m.id,
			GREATEST(run.started_at, COALESCE(
				(SELECT MAX(p.ended_at) FROM uptime_incidents p WHERE p.monitor_id = m.id),
				'-infinity'::timestamptz)),
			m.last_status,
			run.first_error_message,
			run.first_status_code
		FROM uptime_monitors m
		CROSS JOIN LATERAL (
			SELECT MIN(c.checked_at) AS started_at,
				(ARRAY_AGG(c.error_message ORDER BY c.checked_at))[1] AS first_error_message,
				(ARRAY_AGG(c.status_code ORDER BY c.checked_at))[1] AS first_status_code
			FROM uptime_checks c
			WHERE c.monitor_id = m.id
				AND COALESCE(c.effective_status, c.status) = m.last_status
				AND c.checked_at > COALESCE(
					(SELECT MAX(cu.checked_at) FROM uptime_checks cu
					  WHERE cu.monitor_id = m.id
						AND COALESCE(cu.effective_status, cu.status) NOT IN (m.last_status, 'maintenance')),
					'-infinity'::timestamptz)
		) run
		WHERE m.enabled = true
		  AND m.last_status IN ('down', 'degraded', 'inconclusive')
		  AND run.started_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM uptime_incidents i
				WHERE i.monitor_id = m.id AND i.ended_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = m.site_id AND s.is_demo)
		ON CONFLICT (monitor_id) WHERE ended_at IS NULL DO NOTHING
	`
	if _, err := c.getDB().ExecContext(ctx, openQuery); err != nil {
		return fmt.Errorf("reconcile uptime incidents (open): %w", err)
	}
	return nil
}

// * GetUptimeResponseTimeSummaryFromChecks computes the exact range-wide
// * summary over raw checks (hourly-source ranges only).
func (c *Client) GetUptimeResponseTimeSummaryFromChecks(ctx context.Context, monitorID string, start, end time.Time) (*UptimeResponseTimeSummary, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	query := `
		SELECT
			COUNT(*)::int,
			AVG(response_time_ms) FILTER (WHERE status <> 'inconclusive'),
			(percentile_cont(0.5)  WITHIN GROUP (ORDER BY response_time_ms) FILTER (WHERE status <> 'inconclusive'))::int,
			(percentile_cont(0.95) WITHIN GROUP (ORDER BY response_time_ms) FILTER (WHERE status <> 'inconclusive'))::int,
			(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'down'))::int,
			(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'degraded'))::int,
			(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'inconclusive'))::int
		FROM uptime_checks
		WHERE monitor_id = $1 AND checked_at >= $2 AND checked_at < $3
	`
	var s UptimeResponseTimeSummary
	err := c.getDB().QueryRowContext(ctx, query, monitorID, start, end).Scan(
		&s.Samples, &s.AvgResponseTimeMs, &s.P50ResponseTimeMs, &s.P95ResponseTimeMs,
		&s.FailedChecks, &s.DegradedChecks, &s.InconclusiveChecks,
	)
	if err != nil {
		return nil, fmt.Errorf("get uptime response time summary: %w", err)
	}
	return &s, nil
}

// * GetUptimeResponseTimeBucketsFromChecks serves the short-range latency
// * series: hourly buckets aggregated live from raw uptime_checks. Buckets are
// * the SITE's local hours (22-08-2026 alignment; explicit AT TIME ZONE so the
// * result never depends on the session TimeZone), matching the site-day
// * convention of uptime_daily_stats. The tz string is validated through
// * time.LoadLocation before being embedded — the GetTimeSeriesStats pattern —
// * and BucketStart is rebound to the site's real zone so the JSON carries its
// * true offset instead of a lying Z.
// * percentile_cont skips NULL response times (transport failures) by ordered-set
// * aggregate semantics; failed/degraded counts still include them.
func (c *Client) GetUptimeResponseTimeBucketsFromChecks(ctx context.Context, monitorID string, start, end time.Time, timezone string) ([]*UptimeResponseTimeBucket, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	tz := timezone
	if tz == "" {
		tz = "UTC"
	}
	loc, locErr := time.LoadLocation(tz)
	if locErr != nil {
		tz = "UTC"
		loc = time.UTC
	}

	query := `
		SELECT
			date_trunc('hour', checked_at AT TIME ZONE '` + tz + `') AS bucket,
			COUNT(*)::int,
			AVG(response_time_ms) FILTER (WHERE status <> 'inconclusive'),
			(percentile_cont(0.5)  WITHIN GROUP (ORDER BY response_time_ms) FILTER (WHERE status <> 'inconclusive'))::int,
			(percentile_cont(0.95) WITHIN GROUP (ORDER BY response_time_ms) FILTER (WHERE status <> 'inconclusive'))::int,
			MIN(response_time_ms) FILTER (WHERE status <> 'inconclusive'),
			MAX(response_time_ms) FILTER (WHERE status <> 'inconclusive'),
			(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'down'))::int,
			(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'degraded'))::int,
			(COUNT(*) FILTER (WHERE COALESCE(effective_status, status) = 'inconclusive'))::int
		FROM uptime_checks
		WHERE monitor_id = $1 AND checked_at >= $2 AND checked_at < $3
		GROUP BY 1
		ORDER BY 1 ASC
	`
	rows, err := c.getDB().QueryContext(ctx, query, monitorID, start, end)
	if err != nil {
		return nil, fmt.Errorf("get uptime response time buckets from checks: %w", err)
	}
	defer rows.Close()

	var buckets []*UptimeResponseTimeBucket
	for rows.Next() {
		var b UptimeResponseTimeBucket
		if err := rows.Scan(
			&b.BucketStart, &b.Samples, &b.AvgResponseTimeMs,
			&b.P50ResponseTimeMs, &b.P95ResponseTimeMs,
			&b.MinResponseTimeMs, &b.MaxResponseTimeMs,
			&b.FailedChecks, &b.DegradedChecks, &b.InconclusiveChecks,
		); err != nil {
			return nil, fmt.Errorf("get uptime response time buckets from checks: %w", err)
		}
		// The truncated bucket is a naive wall-clock reading; rebind it to the
		// site's zone so the serialized offset is true (the F10 lesson).
		b.BucketStart = rebindWallClock(b.BucketStart, loc)
		buckets = append(buckets, &b)
	}
	return buckets, rows.Err()
}

// * GetUptimeResponseTimeBucketsFromDaily serves the long-range latency series
// * from the daily rollups (which outlive raw-check retention). One bucket per
// * UTC day; p50/p95 are nil for days that predate the migration-135 backfill
// * window — the wire shape stays honest instead of fabricating.
func (c *Client) GetUptimeResponseTimeBucketsFromDaily(ctx context.Context, monitorID string, startDate, endDate string) ([]*UptimeResponseTimeBucket, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// * avg_response_time_ms is stored as COALESCE(AVG, 0) — a legacy sentinel
	// * this read path undoes: a day with NO timed sample has no average, and
	// * reads NULL here, never a fabricated 0 (which would drag range averages
	// * toward zero exactly on outage days). Such a day holds only transport
	// * failures, only inconclusive results (their times are left out of the
	// * average), or both.
	// * 🔴 The counts cannot tell such a day, because they are by SHOWN status:
	// * the first checks of a run of inconclusive results show as up while the
	// * run is being confirmed, so a monitor that starts behind a redirect or a
	// * bot check has a day of "2 up, the rest inconclusive" and not one timed
	// * sample (two such days in production, found 23-11-2026 by rehearsing
	// * the history repair). The stored minimum can tell it: it is taken over
	// * the same samples as the average, so it is NULL exactly when there is
	// * none.
	query := `
		SELECT date::timestamp, total_checks,
			CASE WHEN avg_response_time_ms = 0 AND min_response_time_ms IS NULL THEN NULL
				 ELSE avg_response_time_ms END,
			p50_response_time_ms, p95_response_time_ms,
			min_response_time_ms, max_response_time_ms,
			failed_checks, degraded_checks, inconclusive_checks
		FROM uptime_daily_stats
		WHERE monitor_id = $1 AND date >= $2::date AND date <= $3::date
		ORDER BY date ASC
	`
	rows, err := c.getDB().QueryContext(ctx, query, monitorID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("get uptime response time buckets from daily: %w", err)
	}
	defer rows.Close()

	var buckets []*UptimeResponseTimeBucket
	for rows.Next() {
		var b UptimeResponseTimeBucket
		if err := rows.Scan(
			&b.BucketStart, &b.Samples, &b.AvgResponseTimeMs,
			&b.P50ResponseTimeMs, &b.P95ResponseTimeMs,
			&b.MinResponseTimeMs, &b.MaxResponseTimeMs,
			&b.FailedChecks, &b.DegradedChecks, &b.InconclusiveChecks,
		); err != nil {
			return nil, fmt.Errorf("get uptime response time buckets from daily: %w", err)
		}
		buckets = append(buckets, &b)
	}
	return buckets, rows.Err()
}

// * DeleteExpiredUptimeChecksBatch removes uptime_checks rows recorded strictly
// * before cutoff, in batches, and returns the total number deleted.
// *
// * This replaces CleanupOldUptimeChecks(retentionDays), which had the same shape
// * but computed its own cutoff inside SQL (`NOW() - ($1 || ' days')::interval`)
// * and had ZERO callers in the entire tree — the function was written and never
// * wired up, so uptime_checks has grown without bound since migration 029. The
// * caller-supplied cutoff matches DeleteExpiredAPIKeyUsageBatch above it, and it
// * is what makes the window testable: a test can insert a row on either side of a
// * known instant instead of trying to steer the database's clock.
// *
// * Batched for the same reason api_key_usage is: one row lands per monitor per
// * check interval (default 300s, migration 029) and the table is not partitioned,
// * so the FIRST run after this ships deletes the entire backlog outside the
// * window in one go. A single unbounded DELETE would hold row locks on a table
// * the uptime checker writes to on every tick. Committing per batch keeps each
// * lock short.
// *
// * The delete is by primary key from a bounded subselect on checked_at, which is
// * covered by idx_uptime_checks_checked_at (migration 029), so it never degenerates
// * into a sequential scan of the whole table.
func (c *Client) DeleteExpiredUptimeChecksBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 1000
	}

	var totalDeleted int64

	for {
		query := `
			DELETE FROM uptime_checks
			WHERE id IN (
				SELECT id FROM uptime_checks
				WHERE checked_at < $1
				LIMIT $2
			)
		`

		// * Timeout per batch, not for the whole loop: a first run on a large table
		// * legitimately takes many batches, and a loop-wide deadline would cancel it
		// * partway every time and never make progress past the same point.
		batchCtx, cancel := withTimeout(ctx, SlowQueryTimeout)
		result, err := c.getDB().ExecContext(batchCtx, query, cutoff, batchSize)
		cancel()
		if err != nil {
			return totalDeleted, fmt.Errorf("delete expired uptime checks: %w", err)
		}

		rowsDeleted, err := result.RowsAffected()
		if err != nil {
			return totalDeleted, fmt.Errorf("delete expired uptime checks: rows affected: %w", err)
		}

		totalDeleted += rowsDeleted

		if rowsDeleted < int64(batchSize) {
			break
		}

		select {
		case <-ctx.Done():
			return totalDeleted, ctx.Err()
		default:
		}
	}

	return totalDeleted, nil
}

// * ---------------------------------------------------------------------------
// * The demo site's uptime writers (PUL-34 PR 3b, an internal note
// * §3.8 and §4). The production writers stamp the DATABASE clock and mint random ids, which is right for a
// * checker that observes the present and wrong for a generator that writes a year of history: every instant
// * below is the caller's, every id is derived from what the row IS, so running the same history twice writes the
// * same rows. Nothing in this block is reachable from an HTTP handler.
// * ---------------------------------------------------------------------------

// * uptimeCheckNamespace is the UUIDv5 namespace of a raw check's id (uptimeCheckID). It never changes: the ids
// * of rows already written are what make a re-run of a day a no-op.
var uptimeCheckNamespace = uuid.MustParse("2891717f-f0a0-4f95-8eab-85eaddfac6dc")

// * uptimeCheckRowsPerStatement bounds one multi-row INSERT: 500 rows x 8 parameters is 4,000 of Postgres's 65,535.
const uptimeCheckRowsPerStatement = 500

// * uptimeCheckID is the id of the raw check of a monitor at an instant: the same (monitor, instant) is always the
// * same row, so ON CONFLICT (id) DO NOTHING is the idempotency key uptime_checks otherwise lacks (it has no unique
// * key besides its primary key).
func uptimeCheckID(monitorID string, at time.Time) string {
	return uuid.NewSHA1(uptimeCheckNamespace, []byte(monitorID+"|"+at.UTC().Format(time.RFC3339Nano))).String()
}

// * validUptimeStatus is a status a check row may carry: the checker's three results (internal/uptime/classify.go:
// * 'up', 'down', 'inconclusive'; the effective status is one of the same three) and 'degraded', which the checker
// * wrote until 23-11-2026 and the demo site's generator still writes for its slow-response incident.
func validUptimeStatus(s string) bool {
	return s == "up" || s == "degraded" || s == "down" || s == "inconclusive"
}

// * InsertUptimeMonitorWithID inserts a monitor with an explicit id, enabled flag, created_at and observed state in
// * ONE statement. CreateUptimeMonitor cannot: it inserts enabled = TRUE with last_checked_at NULL, which is "due"
// * for the checker at once, so creating a monitor and then correcting it leaves a window in which the real checker
// * may probe it (census pg-surfaces T2). A repeat with the same id changes nothing (ON CONFLICT DO NOTHING): the
// * first state written stands, and a live refresh goes through SetUptimeMonitorState.
// *
// * m.ID, m.SiteID and m.CreatedAt are required; an empty LastStatus is 'unknown', the column's default. Nothing here
// * stamps the database clock except updated_at, which the row's own trigger owns.
func (c *Client) InsertUptimeMonitorWithID(ctx context.Context, m *UptimeMonitor) error {
	if m == nil {
		return errors.New("insert uptime monitor with id: no monitor")
	}
	if _, err := uuid.Parse(m.ID); err != nil {
		return fmt.Errorf("insert uptime monitor with id: id %q is not a uuid", m.ID)
	}
	if _, err := uuid.Parse(m.SiteID); err != nil {
		return fmt.Errorf("insert uptime monitor with id: site id %q is not a uuid", m.SiteID)
	}
	if m.CreatedAt.IsZero() {
		return errors.New("insert uptime monitor with id: created_at is required (the row is written in its final state)")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	lastStatus := m.LastStatus
	if lastStatus == "" {
		lastStatus = "unknown"
	}
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_monitors (id, site_id, name, url, check_interval_seconds, expected_status_code, timeout_seconds,
			enabled, last_checked_at, last_status, last_response_time_ms, tls_expires_at, tls_issuer, tls_checked_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (id) DO NOTHING
	`, m.ID, m.SiteID, m.Name, m.URL, m.CheckIntervalSeconds, m.ExpectedStatusCode, m.TimeoutSeconds,
		m.Enabled, m.LastCheckedAt, lastStatus, m.LastResponseTimeMs, m.TLSExpiresAt, m.TLSIssuer, m.TLSCheckedAt, m.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert uptime monitor with id: %w", err)
	}
	return nil
}

// * UptimeMonitorState is what a monitor shows of its latest observation: the fields InsertUptimeCheck and
// * UpdateMonitorTLS write with the database's NOW().
type UptimeMonitorState struct {
	LastCheckedAt      time.Time
	LastStatus         string
	LastResponseTimeMs *int
	TLSExpiresAt       *time.Time
	TLSIssuer          *string
	TLSCheckedAt       *time.Time
	Enabled            bool
}

// * SetUptimeMonitorState writes a monitor's displayed state with the caller's instants (InsertUptimeCheck and
// * UpdateMonitorTLS stamp NOW(), so a catch-up after a stall could not write a past last_checked_at). Scoped by
// * site_id like InsertUptimeCheck. It reports an error when no monitor of that site has that id: a refresh that
// * matched nothing is a bug to surface, not a success.
func (c *Client) SetUptimeMonitorState(ctx context.Context, monitorID, siteID string, st UptimeMonitorState) error {
	if st.LastCheckedAt.IsZero() {
		return errors.New("set uptime monitor state: last_checked_at is required")
	}
	if !validUptimeStatus(st.LastStatus) {
		return fmt.Errorf("set uptime monitor state: status %q is not up, degraded or down", st.LastStatus)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		UPDATE uptime_monitors
		SET last_checked_at = $3, last_status = $4, last_response_time_ms = $5,
			tls_expires_at = $6, tls_issuer = $7, tls_checked_at = $8, enabled = $9
		WHERE id = $1 AND site_id = $2
	`, monitorID, siteID, st.LastCheckedAt, st.LastStatus, st.LastResponseTimeMs,
		st.TLSExpiresAt, st.TLSIssuer, st.TLSCheckedAt, st.Enabled)
	if err != nil {
		return fmt.Errorf("set uptime monitor state: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("set uptime monitor state: no monitor %s on site %s", monitorID, siteID)
	}
	return nil
}

// * UptimeCheckAt is one raw check to write at an explicit instant, in the shapes the checker stores (checker.go):
// * Status is the raw result and EffectiveStatus the retry-confirmed one (NOT NULL, no default: the first two failures
// * of an outage are effective 'up'); a transport failure has a nil StatusCode and keeps its response time (about
// * the timeout), which InsertUptimeCheck copies into last_response_time_ms too.
type UptimeCheckAt struct {
	Status          string
	EffectiveStatus string
	ResponseTimeMs  *int
	StatusCode      *int
	ErrorMessage    *string
	CheckedAt       time.Time
}

// * InsertUptimeChecksAt writes raw checks with explicit instants and deterministic ids, in statements of at most
// * uptimeCheckRowsPerStatement rows, ON CONFLICT (id) DO NOTHING, and returns how many rows were NEW. The id is
// * derived from the monitor and the instant (uptimeCheckID), so writing a check twice writes it once.
// *
// * 🔴 It refuses a check dated after the database caller's own clock: no instant a generator writes may be in the
// * future (a future raw row draws a bucket that has not happened, and nothing zero-fills it). The whole call is
// * validated before the first statement, so a bad row writes nothing.
func (c *Client) InsertUptimeChecksAt(ctx context.Context, monitorID string, rows []UptimeCheckAt) (int64, error) {
	if _, err := uuid.Parse(monitorID); err != nil {
		return 0, fmt.Errorf("insert uptime checks at: monitor id %q is not a uuid", monitorID)
	}
	now := time.Now()
	for i, r := range rows {
		switch {
		case r.CheckedAt.IsZero():
			return 0, fmt.Errorf("insert uptime checks at: row %d has no checked_at", i)
		case r.CheckedAt.After(now):
			return 0, fmt.Errorf("insert uptime checks at: row %d is dated %s, in the future", i, r.CheckedAt.UTC().Format(time.RFC3339))
		case !validUptimeStatus(r.Status) || !validUptimeStatus(r.EffectiveStatus):
			return 0, fmt.Errorf("insert uptime checks at: row %d has status %q / effective %q (each must be up, degraded or down)", i, r.Status, r.EffectiveStatus)
		}
	}

	var inserted int64
	for start := 0; start < len(rows); start += uptimeCheckRowsPerStatement {
		end := min(start+uptimeCheckRowsPerStatement, len(rows))
		chunk := rows[start:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO uptime_checks (id, monitor_id, status, effective_status, response_time_ms, status_code, error_message, checked_at) VALUES `)
		args := make([]any, 0, len(chunk)*8)
		for i, r := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			base := i * 8
			fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8)
			args = append(args, uptimeCheckID(monitorID, r.CheckedAt), monitorID, r.Status, r.EffectiveStatus,
				r.ResponseTimeMs, r.StatusCode, r.ErrorMessage, r.CheckedAt)
		}
		b.WriteString(` ON CONFLICT (id) DO NOTHING`)

		n, err := func() (int64, error) {
			stmtCtx, cancel := withTimeout(ctx, MediumQueryTimeout)
			defer cancel()
			res, err := c.getDB().ExecContext(stmtCtx, b.String(), args...)
			if err != nil {
				return 0, err
			}
			return res.RowsAffected()
		}()
		if err != nil {
			return inserted, fmt.Errorf("insert uptime checks at: %w", err)
		}
		inserted += n
	}
	return inserted, nil
}

// * UptimeIncidentRow is one CLOSED incident to write. EndedAt is a plain time.Time, not a pointer, so an open
// * episode cannot be written through here: ReconcileUptimeIncidents closes any open episode within one tick of
// * a monitor being up, and rewrites its failed_checks (census pg-surfaces T18).
type UptimeIncidentRow struct {
	ID                string
	MonitorID         string
	StartedAt         time.Time
	EndedAt           time.Time
	Status            string
	FirstErrorMessage *string
	FirstStatusCode   *int
	FailedChecks      int
}

// * UpsertClosedUptimeIncident writes one closed incident under the id the caller derived from the episode (the
// * production writers mint random ids and act only on the OPEN episode, so repeating them duplicates a closed one).
// * A repeat with the same id rewrites every field but the id. FailedChecks is the caller's to get right: the number
// * of checks with an effective status other than 'up' in [StartedAt, EndedAt), which for an outage of k raw failures
// * is k-2 (the first two are effective 'up').
func (c *Client) UpsertClosedUptimeIncident(ctx context.Context, r UptimeIncidentRow) error {
	if _, err := uuid.Parse(r.ID); err != nil {
		return fmt.Errorf("upsert closed uptime incident: id %q is not a uuid", r.ID)
	}
	if _, err := uuid.Parse(r.MonitorID); err != nil {
		return fmt.Errorf("upsert closed uptime incident: monitor id %q is not a uuid", r.MonitorID)
	}
	if r.Status != "down" && r.Status != "degraded" {
		return fmt.Errorf("upsert closed uptime incident: status %q is not down or degraded", r.Status)
	}
	if r.StartedAt.IsZero() || r.EndedAt.IsZero() || !r.EndedAt.After(r.StartedAt) {
		return errors.New("upsert closed uptime incident: an incident needs started_at before ended_at (an open episode is not written here)")
	}
	if r.FailedChecks < 0 {
		return errors.New("upsert closed uptime incident: failed_checks is negative")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_incidents (id, monitor_id, started_at, ended_at, status, first_error_message, first_status_code,
			failed_checks, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $3, $4)
		ON CONFLICT (id) DO UPDATE SET
			monitor_id = EXCLUDED.monitor_id, started_at = EXCLUDED.started_at, ended_at = EXCLUDED.ended_at,
			status = EXCLUDED.status, first_error_message = EXCLUDED.first_error_message,
			first_status_code = EXCLUDED.first_status_code, failed_checks = EXCLUDED.failed_checks
	`, r.ID, r.MonitorID, r.StartedAt, r.EndedAt, r.Status, r.FirstErrorMessage, r.FirstStatusCode, r.FailedChecks)
	if err != nil {
		return fmt.Errorf("upsert closed uptime incident: %w", err)
	}
	return nil
}

// * UpsertUptimeDailyStat writes one site-day rollup directly. AggregateUptimeDailyStats writes nothing for a day with
// * no raw rows (HAVING COUNT(*) > 0), and the raw rows of a day older than the 90-day purge no longer exist, so the
// * days before the raw window have no other writer. Use it ONLY for those days: a day whose raw rows exist goes
// * through AggregateUptimeDailyStats, and a day whose raw window is partial must never be recomputed from raw
// * (census pg-surfaces T10).
// *
// * s.Date is the SITE-local calendar day ("2006-01-02"); s.MonitorID is ignored in favour of monitorID. The row is a
// * site-day row (day_basis 'site'), and an existing 'utc' row of the same key is flipped to 'site' like the aggregator
// * does. The counts must add up (successful + failed + degraded = total), the way the aggregator's do.
func (c *Client) UpsertUptimeDailyStat(ctx context.Context, monitorID string, s UptimeDailyStat) error {
	if _, err := uuid.Parse(monitorID); err != nil {
		return fmt.Errorf("upsert uptime daily stat: monitor id %q is not a uuid", monitorID)
	}
	if _, err := time.Parse("2006-01-02", s.Date); err != nil {
		return fmt.Errorf("upsert uptime daily stat: date %q is not YYYY-MM-DD", s.Date)
	}
	if s.TotalChecks < 0 || s.SuccessfulChecks < 0 || s.FailedChecks < 0 || s.DegradedChecks < 0 ||
		s.SuccessfulChecks+s.FailedChecks+s.DegradedChecks != s.TotalChecks {
		return fmt.Errorf("upsert uptime daily stat: %d successful + %d failed + %d degraded is not %d checks",
			s.SuccessfulChecks, s.FailedChecks, s.DegradedChecks, s.TotalChecks)
	}
	if s.UptimePercentage < 0 || s.UptimePercentage > 100 {
		return fmt.Errorf("upsert uptime daily stat: uptime percentage %v is outside 0-100", s.UptimePercentage)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_daily_stats (monitor_id, date, total_checks, successful_checks, failed_checks, degraded_checks,
			avg_response_time_ms, min_response_time_ms, max_response_time_ms, p50_response_time_ms, p95_response_time_ms,
			uptime_percentage, day_basis)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'site')
		ON CONFLICT (monitor_id, date) DO UPDATE SET
			total_checks = EXCLUDED.total_checks, successful_checks = EXCLUDED.successful_checks,
			failed_checks = EXCLUDED.failed_checks, degraded_checks = EXCLUDED.degraded_checks,
			avg_response_time_ms = EXCLUDED.avg_response_time_ms, min_response_time_ms = EXCLUDED.min_response_time_ms,
			max_response_time_ms = EXCLUDED.max_response_time_ms, p50_response_time_ms = EXCLUDED.p50_response_time_ms,
			p95_response_time_ms = EXCLUDED.p95_response_time_ms, uptime_percentage = EXCLUDED.uptime_percentage,
			day_basis = 'site'
	`, monitorID, s.Date, s.TotalChecks, s.SuccessfulChecks, s.FailedChecks, s.DegradedChecks, s.AvgResponseTimeMs,
		s.MinResponseTimeMs, s.MaxResponseTimeMs, s.P50ResponseTimeMs, s.P95ResponseTimeMs, s.UptimePercentage)
	if err != nil {
		return fmt.Errorf("upsert uptime daily stat: %w", err)
	}
	return nil
}

// * SetSiteUptimeEnabled writes sites.uptime_enabled alone. Only the full-parameter UpdateSite wrote it before, and
// * it rewrites every other setting too. It reports an error for a site that does not exist.
func (c *Client) SetSiteUptimeEnabled(ctx context.Context, siteID string, enabled bool) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `UPDATE sites SET uptime_enabled = $2 WHERE id = $1`, siteID, enabled)
	if err != nil {
		return fmt.Errorf("set site uptime enabled: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("set site uptime enabled: no site %s", siteID)
	}
	return nil
}

// * DeleteUptimeHistoryBefore trims a monitor's history to a horizon: the rollups of site-days BEFORE before's calendar
// * date (the date as before is written in its own location, so a site-local midnight names that site-local day) and
// * the incidents that ENDED before the instant before. Nothing else purges uptime_daily_stats or uptime_incidents (the
// * 90-day purger deletes raw checks only), so without this a demo that keeps running grows its "all time" window
// * without bound. Raw checks are left to the global purger. One literal statement per table, in one transaction.
func (c *Client) DeleteUptimeHistoryBefore(ctx context.Context, monitorID string, before time.Time) error {
	if _, err := uuid.Parse(monitorID); err != nil {
		return fmt.Errorf("delete uptime history before: monitor id %q is not a uuid", monitorID)
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete uptime history before: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	day := before.Format("2006-01-02")
	if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_daily_stats WHERE monitor_id = $1 AND date < $2::date`, monitorID, day); err != nil {
		return fmt.Errorf("delete uptime history before: daily stats: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_incidents WHERE monitor_id = $1 AND ended_at < $2`, monitorID, before); err != nil {
		return fmt.Errorf("delete uptime history before: incidents: %w", err)
	}
	return tx.Commit()
}

// * StampHeartbeatPing records that a heartbeat's job called: the last_ping_at of the heartbeat whose token this is (a
// * paused one too; the checker does not look at it while it is paused). False when no heartbeat has the token. The
// * checker, the one writer of checks and incidents, turns the ping into an up check within a tick.
func (c *Client) StampHeartbeatPing(ctx context.Context, token string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	res, err := c.getDB().ExecContext(ctx, `UPDATE uptime_monitors SET last_ping_at = NOW() WHERE heartbeat_token = $1 AND kind = 'heartbeat'`, token)
	if err != nil {
		return false, fmt.Errorf("stamp heartbeat ping: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("stamp heartbeat ping: %w", err)
	}
	return n > 0, nil
}
