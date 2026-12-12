package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// * A domain expiry check (migration 314, the Uptime module's phase 3): once a day the checker reads the domain's
// * registration from its registry (internal/uptime/rdap.go) and keeps what it said here, one row a check. No check row
// * and no incident: R32's page draws the facts.

// * UptimeDomainRead is what one answered registry read learned of a domain. Every fact may be missing: a registry
// * publishes what it chooses (.de no expiry date, many no DNSSEC field).
type UptimeDomainRead struct {
	ExpiresAt    *time.Time
	RegisteredAt *time.Time
	Registrar    *string
	RegistrarURL *string
	NameServers  []string
	TransferLock *bool
	DNSSEC       *bool
}

// * UptimeDomainFacts is an expiry check's row: what the registry said at its last answered read (AnsweredAt), and
// * how the last read went (ReadAt, ReadError: 'no registry service', 'not found' or 'read failed: …', nil when it
// * answered). The page reads it through GetUptimeDomainFacts.
type UptimeDomainFacts struct {
	MonitorID    string     `json:"monitor_id"`
	Domain       string     `json:"domain"`
	ReadAt       time.Time  `json:"read_at"`
	ReadError    *string    `json:"read_error"`
	AnsweredAt   *time.Time `json:"answered_at"`
	ExpiresAt    *time.Time `json:"expires_at"`
	RegisteredAt *time.Time `json:"registered_at"`
	Registrar    *string    `json:"registrar"`
	RegistrarURL *string    `json:"registrar_url"`
	NameServers  []string   `json:"name_servers"`
	TransferLock *bool      `json:"transfer_lock"`
	DNSSEC       *bool      `json:"dnssec"`
	// * WarnedAt is when Pulse produced the warning email for the expiry shown (migration 319), nil before it did or
	// * once a renewal moved the expiry: the page's "Pulse emailed you on <date>".
	WarnedAt *time.Time `json:"warned_at"`
}

// * UptimeDomainReadEvery is how often an expiry check's registry is read, and UptimeDomainRetryAfter how soon a read
// * the registry did not answer is tried again.
const (
	UptimeDomainReadEvery  = 24 * time.Hour
	UptimeDomainRetryAfter = 6 * time.Hour
)

// * GetUptimeDomainsDue is up to limit enabled expiry checks whose registry is due a read, the longest unread first: never
// * read, read for another domain (the check was edited), answered more than a day ago, or not answered more than six
// * hours ago. The demo's sites are never read (their checks are generated), as the due query for checks skips them.
func (c *Client) GetUptimeDomainsDue(ctx context.Context, limit int) ([]*UptimeMonitor, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := fmt.Sprintf(`
		SELECT %s
		FROM uptime_monitors
		WHERE enabled = true
			AND kind = 'expiry'
			AND NOT EXISTS (SELECT 1 FROM sites s WHERE s.id = uptime_monitors.site_id AND s.is_demo)
			AND NOT EXISTS (
				SELECT 1 FROM uptime_domain_facts f
				WHERE f.monitor_id = uptime_monitors.id
					AND f.domain = uptime_monitors.url
					AND f.read_at > NOW() - CASE WHEN f.read_error IS NULL THEN $2::interval ELSE $3::interval END)
		ORDER BY (SELECT f.read_at FROM uptime_domain_facts f WHERE f.monitor_id = uptime_monitors.id) ASC NULLS FIRST
		LIMIT $1
	`, uptimeMonitorColumns)
	rows, err := c.getDB().QueryContext(ctx, query, limit, pgInterval(UptimeDomainReadEvery), pgInterval(UptimeDomainRetryAfter))
	if err != nil {
		return nil, fmt.Errorf("get uptime domains due: %w", err)
	}
	defer rows.Close()

	var monitors []*UptimeMonitor
	for rows.Next() {
		m, err := scanUptimeMonitor(rows)
		if err != nil {
			return nil, fmt.Errorf("get uptime domains due: %w", err)
		}
		monitors = append(monitors, m)
	}
	return monitors, rows.Err()
}

// * pgInterval writes a duration as a Postgres interval.
func pgInterval(d time.Duration) string { return fmt.Sprintf("%d seconds", int64(d/time.Second)) }

// * SaveUptimeDomainRead keeps one registry read of domain for the check monitorID. An answered read (readErr empty)
// * replaces every fact; one the registry did not answer keeps the facts of the last answered read of the SAME domain
// * and drops those of another (the check was edited: the old domain's facts must never show under the new). A check
// * deleted since it was read is no fault: there is nothing left to keep.
func (c *Client) SaveUptimeDomainRead(ctx context.Context, monitorID, domain string, read *UptimeDomainRead, readErr string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if readErr == "" {
		if read == nil {
			read = &UptimeDomainRead{}
		}
		servers := read.NameServers
		if servers == nil {
			servers = []string{}
		}
		_, err := c.getDB().ExecContext(ctx, `
			INSERT INTO uptime_domain_facts (monitor_id, domain, read_at, read_error, answered_at, expires_at, registered_at,
				registrar, registrar_url, name_servers, transfer_lock, dnssec)
			VALUES ($1, $2, NOW(), NULL, NOW(), $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (monitor_id) DO UPDATE SET domain = EXCLUDED.domain, read_at = EXCLUDED.read_at, read_error = NULL,
				answered_at = EXCLUDED.answered_at, expires_at = EXCLUDED.expires_at, registered_at = EXCLUDED.registered_at,
				registrar = EXCLUDED.registrar, registrar_url = EXCLUDED.registrar_url, name_servers = EXCLUDED.name_servers,
				transfer_lock = EXCLUDED.transfer_lock, dnssec = EXCLUDED.dnssec,
				-- * The warning's watermark (migration 319) belongs to the domain it was sent for: another domain's
				-- * read starts it afresh, so the new domain is warned for even when its expiry instant is the same.
				warned_for = CASE WHEN uptime_domain_facts.domain = EXCLUDED.domain THEN uptime_domain_facts.warned_for END,
				warned_at = CASE WHEN uptime_domain_facts.domain = EXCLUDED.domain THEN uptime_domain_facts.warned_at END
		`, monitorID, domain, read.ExpiresAt, read.RegisteredAt, read.Registrar, read.RegistrarURL, pq.Array(servers),
			read.TransferLock, read.DNSSEC)
		return domainSaveErr(err)
	}

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save uptime domain read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// * Another domain's facts go first, so the row below starts empty for this one.
	if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_domain_facts WHERE monitor_id = $1 AND domain <> $2`, monitorID, domain); err != nil {
		return fmt.Errorf("save uptime domain read: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO uptime_domain_facts (monitor_id, domain, read_at, read_error)
		VALUES ($1, $2, NOW(), $3)
		ON CONFLICT (monitor_id) DO UPDATE SET read_at = EXCLUDED.read_at, read_error = EXCLUDED.read_error
	`, monitorID, domain, truncateRunes(readErr, 300)); err != nil {
		return domainSaveErr(err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save uptime domain read: %w", err)
	}
	return nil
}

// * domainSaveErr is a save's error, nil when the check was deleted while its registry was read (its foreign key).
func domainSaveErr(err error) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23503" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("save uptime domain read: %w", err)
	}
	return nil
}

// * truncateRunes cuts s to at most n characters, whole runes kept.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// * GetUptimeDomainFacts is what the registry said of the site's expiry check monitorID, for the domain it reads now,
// * or nil when it has not been read for that domain yet (or the check is not the site's).
func (c *Client) GetUptimeDomainFacts(ctx context.Context, siteID, monitorID string) (*UptimeDomainFacts, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var f UptimeDomainFacts
	err := c.getDB().QueryRowContext(ctx, `
		SELECT f.monitor_id, f.domain, f.read_at, f.read_error, f.answered_at, f.expires_at, f.registered_at, f.registrar,
			f.registrar_url, f.name_servers, f.transfer_lock, f.dnssec,
			CASE WHEN f.warned_for = f.expires_at THEN f.warned_at END
		FROM uptime_domain_facts f
		JOIN uptime_monitors m ON m.id = f.monitor_id
		WHERE f.monitor_id = $1 AND m.site_id = $2 AND m.kind = 'expiry' AND f.domain = m.url
	`, monitorID, siteID).Scan(&f.MonitorID, &f.Domain, &f.ReadAt, &f.ReadError, &f.AnsweredAt, &f.ExpiresAt, &f.RegisteredAt,
		&f.Registrar, &f.RegistrarURL, pq.Array(&f.NameServers), &f.TransferLock, &f.DNSSEC, &f.WarnedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get uptime domain facts: %w", err)
	}
	if f.NameServers == nil {
		f.NameServers = []string{}
	}
	return &f, nil
}

// * UptimeDomainWarning is an expiry check whose stored expiry may be inside its warning (migration 319), with what the
// * email needs: the team it goes to, the site's time zone (the days are the site's), the domain read, the expiry, the
// * registrar when the registry named one, and the check's warning in days (7, 14 or 30).
type UptimeDomainWarning struct {
	MonitorID      string
	SiteID         string
	OrganizationID string
	Timezone       string
	Domain         string
	ExpiresAt      time.Time
	Registrar      *string
	Warn           int
}

// * uptimeDomainWarningSlack widens the candidates' window by two days on each side, so every time zone's calendar day
// * is inside it; the checker decides on the site's own days (uptime.domainWarningDue).
const uptimeDomainWarningSlack = 2 * 24 * time.Hour

// * GetUptimeDomainWarningsDue is up to limit enabled expiry checks whose stored expiry may be inside their warning and
// * has not been warned for yet, the warning open longest first. Level-triggered: the candidates are read from the stored facts every
// * tick, whether or not a read ran, so a warning that failed to go out is tried again at the next tick.
// *
// * The facts must be those of the domain the check reads now. A read the registry did not answer keeps the last
// * answered facts (R37 draws them, with the retry line) and they still warn; a registry that says the domain does not
// * exist ('not found') or that publishes nothing ('no registry service') does not: the page shows that instead, and an
// * email counting days to an expiry the registry no longer holds would not be true. A site without a team has nobody
// * to tell; a demo site's checks are generated; a deleted site is gone.
func (c *Client) GetUptimeDomainWarningsDue(ctx context.Context, limit int) ([]*UptimeDomainWarning, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.id, m.site_id, s.organization_id::text, COALESCE(s.timezone, ''), f.domain, f.expires_at, f.registrar,
			(m.config ->> 'warn')::int
		FROM uptime_domain_facts f
		JOIN uptime_monitors m ON m.id = f.monitor_id
		JOIN sites s ON s.id = m.site_id
		WHERE m.enabled = true
			AND m.kind = 'expiry'
			AND f.domain = m.url
			AND (f.read_error IS NULL OR f.read_error LIKE 'read failed%')
			AND f.expires_at IS NOT NULL
			AND f.warned_for IS DISTINCT FROM f.expires_at
			AND f.expires_at > NOW() - $2::interval
			-- * A CHECK holds every expiry row's warn to 7, 14 or 30 (migration 314); the CASE keeps the cast safe
			-- * whatever order the planner evaluates the conditions in.
			AND f.expires_at <= NOW() + $2::interval + CASE WHEN (m.config ->> 'warn') ~ '^[0-9]{1,3}$'
				THEN (m.config ->> 'warn')::int ELSE 0 END * interval '1 day'
			AND s.organization_id IS NOT NULL
			AND s.deleted_at IS NULL
			AND NOT s.is_demo
		-- * The warning that opened first goes first, so checks whose warning opens in a day or two (inside the slack)
		-- * never crowd out one that is due.
		ORDER BY f.expires_at - CASE WHEN (m.config ->> 'warn') ~ '^[0-9]{1,3}$'
			THEN (m.config ->> 'warn')::int ELSE 0 END * interval '1 day' ASC
		LIMIT $1
	`, limit, pgInterval(uptimeDomainWarningSlack))
	if err != nil {
		return nil, fmt.Errorf("get uptime domain warnings due: %w", err)
	}
	defer rows.Close()

	var due []*UptimeDomainWarning
	for rows.Next() {
		var w UptimeDomainWarning
		if err := rows.Scan(&w.MonitorID, &w.SiteID, &w.OrganizationID, &w.Timezone, &w.Domain, &w.ExpiresAt, &w.Registrar,
			&w.Warn); err != nil {
			return nil, fmt.Errorf("get uptime domain warnings due: %w", err)
		}
		due = append(due, &w)
	}
	return due, rows.Err()
}

// * MarkUptimeDomainWarned records that the warning for expiresAt went out for the check monitorID, for the domain it
// * was read for: a renewal (another expiry) re-arms it, and a check edited to another domain since is not marked.
func (c *Client) MarkUptimeDomainWarned(ctx context.Context, monitorID, domain string, expiresAt time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE uptime_domain_facts SET warned_for = $3, warned_at = NOW()
		WHERE monitor_id = $1 AND domain = $2
	`, monitorID, domain, expiresAt); err != nil {
		return fmt.Errorf("mark uptime domain warned: %w", err)
	}
	return nil
}
