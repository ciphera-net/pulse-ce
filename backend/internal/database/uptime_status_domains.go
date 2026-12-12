package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// * The status page domains' connector (cmd/status-domains, the pulse-status-domains CronJob; the Uptime module's phase
// * 6, release step 3, rulings R25 and R41). It runs under its own login, pulse_status_domains, so these two
// * statements take a *sql.DB of that login rather than the server's Client: the login can read the domain's five
// * columns of uptime_status_pages and write its state, and nothing else in database `pulse`.

// UptimeStatusDomainsGrantsSQL is the connector login's privileges, line for line what
// Infra/Kubernetes/workloads/postgres-main/pulse-status-domains-grant.sql applies by hand.
// TestUptimeStatusDomainsUnderTheConnectorGrants runs the connector's statements under a throwaway role holding exactly
// this and proves the role can do nothing else (CI connects as a superuser, so nothing else would catch a missing
// grant). Change it here first, then in Infra, in the same pair of changes.
const UptimeStatusDomainsGrantsSQL = `GRANT SELECT (site_id, domain, domain_state, domain_checked_at, domain_seen_at), UPDATE (domain_state, domain_checked_at, domain_seen_at) ON uptime_status_pages TO pulse_status_domains;`

// UptimeStatusDomain is one site's own domain as the connector sees it: never which checks the page shows, or whether
// it is published (the page answers 404 while it is not; the hostname may stay on the pull zone).
type UptimeStatusDomain struct {
	SiteID    string
	Domain    string
	State     string
	CheckedAt *time.Time
	SeenAt    *time.Time
}

// ListUptimeStatusDomains is every site's own domain, in name order.
func ListUptimeStatusDomains(ctx context.Context, db *sql.DB) ([]UptimeStatusDomain, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT site_id, domain, domain_state, domain_checked_at, domain_seen_at
		FROM uptime_status_pages WHERE domain IS NOT NULL ORDER BY domain`)
	if err != nil {
		return nil, fmt.Errorf("list status page domains: %w", err)
	}
	defer rows.Close()
	var out []UptimeStatusDomain
	for rows.Next() {
		var d UptimeStatusDomain
		var checked, seen sql.NullTime
		if err := rows.Scan(&d.SiteID, &d.Domain, &d.State, &checked, &seen); err != nil {
			return nil, fmt.Errorf("list status page domains: scan: %w", err)
		}
		if checked.Valid {
			d.CheckedAt = &checked.Time
		}
		if seen.Valid {
			d.SeenAt = &seen.Time
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list status page domains: %w", err)
	}
	return out, nil
}

// MarkUptimeStatusDomain records what the connector found for a site's domain at now: its state (waiting, live or
// failed), and with seen, that the record pointed at Pulse. Only while the site still names that domain: a popup save
// meanwhile (another domain, or none) wins, and the answer is false.
func MarkUptimeStatusDomain(ctx context.Context, db *sql.DB, siteID, domain, state string, seen bool, now time.Time) (bool, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE uptime_status_pages
		SET domain_state = $3, domain_checked_at = $5, domain_seen_at = CASE WHEN $4 THEN $5 ELSE domain_seen_at END
		WHERE site_id = $1 AND domain = $2`, siteID, domain, state, seen, now.UTC())
	if err != nil {
		return false, fmt.Errorf("mark status page domain: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mark status page domain: rows affected: %w", err)
	}
	return n == 1, nil
}
