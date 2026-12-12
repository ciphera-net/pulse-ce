package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ─── Monitoring on by default (the monitoring-on-by-default beta; internal/jobs/monitoring_default_job.go) ─────────
//
// A site's uptime monitoring and its weekly performance checks switch on by themselves once the site has sent its first
// event, unless somebody already decided either way. "Decided" is a ROW: an uptime_monitors row (enabled or disabled)
// or a performance_config row (enabled or disabled), which the uptime toggle and the performance settings write. No
// row means nobody touched the feature, and only then does the job switch it on.
//
// 🔑 ONE RULE, COMPOSED EVERYWHERE IT IS APPLIED. uptimeUnsetSQL and performanceUnsetSQL are the "no row yet"
// predicates. The job's selection (ListMonitoringDefaultCandidates) and the dashboard's read (GetSiteMonitoringDefault,
// GET /sites/:id/monitoring-default) both select through monitoringDefaultSelect, which is built from them, and both
// switch-on writes re-check the same predicate inside their own statement or transaction, so a row written between
// the selection and the write is never overridden. The screen, the selection and the writes cannot disagree.

// The monitor a site's uptime monitoring is switched on with: its homepage over https, checked every 5 minutes, up on a
// 200, given 30 seconds. SwitchOnSiteUptime is the one place they are written, for the uptime toggle (UpdateSite) and
// for the job alike, and the job probes the homepage with the same URL, status and timeout before it switches anything
// on.
const (
	DefaultUptimeIntervalSeconds = 300
	DefaultUptimeExpectedStatus  = 200
	DefaultUptimeTimeoutSeconds  = 30
)

// DefaultUptimeURL is the URL a site's default monitor checks: its homepage over https.
func DefaultUptimeURL(domain string) string { return "https://" + domain }

// DefaultPerformanceFrequency is how often performance checks run when nobody chose: what the settings page shows for
// a site with no performance_config row, and what the job writes.
const DefaultPerformanceFrequency = "weekly"

// uptimeUnsetSQL is true when the site whose id is siteIDExpr has no uptime monitor at all. A disabled monitor is a
// person's decision (the toggle switched off), so it is not "unset".
func uptimeUnsetSQL(siteIDExpr string) string {
	return `NOT EXISTS (SELECT 1 FROM uptime_monitors WHERE uptime_monitors.site_id = ` + siteIDExpr + `)`
}

// performanceUnsetSQL is true when the site whose id is siteIDExpr has no performance_config row. A row with checks
// switched off is a person's decision, so it is not "unset".
func performanceUnsetSQL(siteIDExpr string) string {
	return `NOT EXISTS (SELECT 1 FROM performance_config WHERE performance_config.site_id = ` + siteIDExpr + `)`
}

// monitoringDefaultSelect reads every site the rule may act on: not deleted, not the demo site (its monitor and its
// performance checks are the demo generator's), with its first event and whether each feature is still unset.
var monitoringDefaultSelect = `
	SELECT s.id, s.organization_id, s.domain, s.first_event_at,
		` + uptimeUnsetSQL("s.id") + ` AS uptime_unset,
		` + performanceUnsetSQL("s.id") + ` AS performance_unset
	FROM sites s
	WHERE s.deleted_at IS NULL AND NOT s.is_demo`

// MonitoringDefaultSite is one site as the monitoring-on-by-default rule reads it.
type MonitoringDefaultSite struct {
	ID             string
	OrganizationID string // "" when the site has no organization
	Domain         string
	// FirstEventAt is nil until the site has sent its first event.
	FirstEventAt *time.Time
	// UptimeUnset: the site has no uptime monitor at all. PerformanceUnset: it has no performance_config row.
	UptimeUnset      bool
	PerformanceUnset bool
}

// TurnsOnByItself answers GET /sites/:id/monitoring-default: which features will switch on by themselves. A feature
// does when nobody has set it up and the site has not sent its first event yet (the job switches it on once the site
// has), and only while the job is live: in shadow mode it switches nothing on, so the answer is false for both.
func (s MonitoringDefaultSite) TurnsOnByItself(live bool) (uptime, performance bool) {
	if !live || s.FirstEventAt != nil {
		return false, false
	}
	return s.UptimeUnset, s.PerformanceUnset
}

func scanMonitoringDefaultSite(row interface{ Scan(dest ...any) error }) (MonitoringDefaultSite, error) {
	var s MonitoringDefaultSite
	var org sql.NullString
	if err := row.Scan(&s.ID, &org, &s.Domain, &s.FirstEventAt, &s.UptimeUnset, &s.PerformanceUnset); err != nil {
		return MonitoringDefaultSite{}, err
	}
	s.OrganizationID = org.String
	return s, nil
}

// ListMonitoringDefaultCandidates returns the sites the job may switch something on for: every site of
// monitoringDefaultSelect that has an organization (the beta is evaluated per team), has sent its first event, and has
// at least one feature still unset. Newest first event first.
func (c *Client) ListMonitoringDefaultCandidates(ctx context.Context) ([]MonitoringDefaultSite, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, organization_id, domain, first_event_at, uptime_unset, performance_unset
		FROM (`+monitoringDefaultSelect+`) d
		WHERE organization_id IS NOT NULL AND first_event_at IS NOT NULL AND (uptime_unset OR performance_unset)
		ORDER BY first_event_at DESC, id
	`)
	if err != nil {
		return nil, fmt.Errorf("list monitoring default candidates: %w", err)
	}
	defer rows.Close()
	var out []MonitoringDefaultSite
	for rows.Next() {
		s, err := scanMonitoringDefaultSite(rows)
		if err != nil {
			return nil, fmt.Errorf("list monitoring default candidates: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSiteMonitoringDefault returns one site as the rule reads it, or nil when the site does not exist, is deleted, or
// is the demo site (the rule never acts on those).
func (c *Client) GetSiteMonitoringDefault(ctx context.Context, siteID string) (*MonitoringDefaultSite, error) {
	if _, err := uuid.Parse(siteID); err != nil {
		return nil, fmt.Errorf("get site monitoring default: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	s, err := scanMonitoringDefaultSite(c.getDB().QueryRowContext(ctx, monitoringDefaultSelect+` AND s.id = $1`, siteID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get site monitoring default: %w", err)
	}
	return &s, nil
}

// UptimeSwitchedOnBy is who switches a site's uptime monitoring on, which decides what happens to a monitor the site
// already has.
type UptimeSwitchedOnBy int

const (
	// UptimeByPerson is the uptime toggle (UpdateSite, uptime_enabled true): the site's first monitor is enabled again
	// when it was disabled, as the toggle always did.
	UptimeByPerson UptimeSwitchedOnBy = iota + 1
	// UptimeByDefault is the monitoring-on-by-default job: a monitor of any kind, enabled or disabled, is somebody's
	// decision, and nothing is changed. A deleted site and the demo site are left alone too.
	UptimeByDefault
)

// UptimeSwitchOn is what SwitchOnSiteUptime did.
type UptimeSwitchOn string

const (
	// UptimeSwitchCreated: the site had no monitor, and the default one was created.
	UptimeSwitchCreated UptimeSwitchOn = "created"
	// UptimeSwitchReenabled: a person switched uptime on, and the site's disabled monitor is enabled again.
	UptimeSwitchReenabled UptimeSwitchOn = "reenabled"
	// UptimeSwitchKept: the site's monitor stays as it was (already enabled for a person; any monitor for the job).
	UptimeSwitchKept UptimeSwitchOn = "kept"
	// UptimeSwitchNoSite: the job's site is deleted, the demo site, or gone.
	UptimeSwitchNoSite UptimeSwitchOn = "no_site"
)

// SwitchOnSiteUptime switches a site's uptime monitoring on: a site with no monitor gets the default one
// (DefaultUptimeURL and the DefaultUptime* values), and sites.uptime_enabled is set. What happens to a monitor the site
// already has depends on by (UptimeSwitchedOnBy); for the job, the "no row yet" rule (uptimeUnsetSQL) is re-checked
// here and anything else is left exactly as it is, sites.uptime_enabled included.
//
// One transaction, opened by locking the site's row (FOR NO KEY UPDATE: it waits for nothing but another switch of the
// same site and the site's own updates), so the toggle and the job, which both switch through here, never both find
// "no monitor" and create two.
func (c *Client) SwitchOnSiteUptime(ctx context.Context, siteID string, by UptimeSwitchedOnBy) (UptimeSwitchOn, error) {
	if by != UptimeByPerson && by != UptimeByDefault {
		return "", fmt.Errorf("switch on site uptime: unknown switcher %d", by)
	}
	if _, err := uuid.Parse(siteID); err != nil {
		return "", fmt.Errorf("switch on site uptime: site id %q is not a uuid", siteID)
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("switch on site uptime: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var domain string
	var actsOn bool
	err = tx.QueryRowContext(ctx, `
		SELECT domain, deleted_at IS NULL AND NOT is_demo FROM sites WHERE id = $1 FOR NO KEY UPDATE`, siteID).Scan(&domain, &actsOn)
	if errors.Is(err, sql.ErrNoRows) {
		if by == UptimeByDefault {
			return UptimeSwitchNoSite, nil
		}
		return "", fmt.Errorf("switch on site uptime: no site %s", siteID)
	}
	if err != nil {
		return "", fmt.Errorf("switch on site uptime: lock the site: %w", err)
	}

	var result UptimeSwitchOn
	switch by {
	case UptimeByDefault:
		if !actsOn {
			return UptimeSwitchNoSite, nil
		}
		var unset bool
		if err := tx.QueryRowContext(ctx, `SELECT `+uptimeUnsetSQL("$1"), siteID).Scan(&unset); err != nil {
			return "", fmt.Errorf("switch on site uptime: read its monitors: %w", err)
		}
		if !unset {
			return UptimeSwitchKept, nil
		}
		if err := insertDefaultUptimeMonitorTx(ctx, tx, siteID, domain); err != nil {
			return "", err
		}
		result = UptimeSwitchCreated
	case UptimeByPerson:
		// * The toggle's rule, unchanged: the site's first monitor by name is enabled again when it was disabled, and a
		// * site with none gets the default monitor.
		var monitorID string
		var enabled bool
		err := tx.QueryRowContext(ctx, `
			SELECT id, enabled FROM uptime_monitors WHERE site_id = $1 ORDER BY name ASC LIMIT 1`, siteID).Scan(&monitorID, &enabled)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := insertDefaultUptimeMonitorTx(ctx, tx, siteID, domain); err != nil {
				return "", err
			}
			result = UptimeSwitchCreated
		case err != nil:
			return "", fmt.Errorf("switch on site uptime: read its monitors: %w", err)
		case !enabled:
			if _, err := tx.ExecContext(ctx, `
				UPDATE uptime_monitors SET enabled = true, updated_at = NOW() WHERE id = $1 AND site_id = $2`, monitorID, siteID); err != nil {
				return "", fmt.Errorf("switch on site uptime: enable the monitor: %w", err)
			}
			result = UptimeSwitchReenabled
		default:
			result = UptimeSwitchKept
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE sites SET uptime_enabled = true WHERE id = $1`, siteID); err != nil {
		return "", fmt.Errorf("switch on site uptime: set uptime_enabled: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("switch on site uptime: commit: %w", err)
	}
	return result, nil
}

// insertDefaultUptimeMonitorTx creates the site's default monitor (named after its domain, as the toggle always named
// it), enabled and due at once.
func insertDefaultUptimeMonitorTx(ctx context.Context, tx *sql.Tx, siteID, domain string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO uptime_monitors (id, site_id, name, url, check_interval_seconds, expected_status_code, timeout_seconds)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		uuid.New().String(), siteID, domain, DefaultUptimeURL(domain),
		DefaultUptimeIntervalSeconds, DefaultUptimeExpectedStatus, DefaultUptimeTimeoutSeconds); err != nil {
		return fmt.Errorf("switch on site uptime: create the default monitor: %w", err)
	}
	return nil
}

// SwitchOnSitePerformanceByDefault is the job's switch for performance checks: a site with no performance_config row
// (performanceUnsetSQL) gets one, enabled, DefaultPerformanceFrequency, first check at nextCheckAt. The job passes the
// pass's own instant, so the check is due at the performance checker's next tick, as the dashboard says ("results
// appear within a few minutes"); the job's per-pass slots, not a later time here, keep the checker from being handed a
// crowd. It reports false and writes nothing for a site that has a row, enabled or disabled (somebody decided), and for a
// deleted site or the demo site. One statement: the table's primary key makes "insert only when there is no row" atomic,
// so a person's settings write that lands first is kept, and one that lands after overwrites this row as it would any
// other.
func (c *Client) SwitchOnSitePerformanceByDefault(ctx context.Context, siteID string, nextCheckAt time.Time) (bool, error) {
	if _, err := uuid.Parse(siteID); err != nil {
		return false, fmt.Errorf("switch on site performance: site id %q is not a uuid", siteID)
	}
	if nextCheckAt.IsZero() {
		return false, errors.New("switch on site performance: next_check_at is required")
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `
		INSERT INTO performance_config (site_id, enabled, frequency, next_check_at)
		SELECT s.id, true, $2, $3
		FROM sites s
		WHERE s.id = $1 AND s.deleted_at IS NULL AND NOT s.is_demo AND `+performanceUnsetSQL("s.id")+`
		ON CONFLICT (site_id) DO NOTHING`, siteID, DefaultPerformanceFrequency, nextCheckAt)
	if err != nil {
		return false, fmt.Errorf("switch on site performance: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("switch on site performance: %w", err)
	}
	return n == 1, nil
}
