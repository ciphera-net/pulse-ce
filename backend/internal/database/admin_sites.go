package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The live sites as Warden's Sites page reads them (GET /internal/admin/sites, 30-11-2026; package sitefleet): where
// each site is and whether it is reporting. Three reads, each ONE query over the whole fleet, never one per site.
// Read-only. Ids, domains, flags, statuses, scores and times: no address, no key, no IP.

// AdminSiteRow is one live site (deleted_at IS NULL) with the columns its install state is computed from.
type AdminSiteRow struct {
	ID string
	// Domain is the stored (punycode) domain, the value ingest matches; DisplayDomain is it rendered for a person
	// (displayDomainFor, as a scanned Site carries it).
	Domain        string
	DisplayDomain string
	// OrganizationID is nil for a site no team holds (a legacy row from before teams).
	OrganizationID *string
	CreatedAt      time.Time
	IsDemo         bool
	// FirstEventAt, LastEventAt and QuietAfterHours are what InstallStatusAt reads: nil first or last event is a
	// site that never sent one, nil quiet_after_hours a threshold not measured yet.
	FirstEventAt    *time.Time
	LastEventAt     *time.Time
	QuietAfterHours *int
}

// ListAdminSiteRows reads every live site once, in domain order. A soft-deleted site (inside its grace window) is left
// out: it is gone for its team and for this page.
func (c *Client) ListAdminSiteRows(ctx context.Context) ([]AdminSiteRow, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id::text, domain, organization_id::text, created_at, is_demo, first_event_at, last_event_at, quiet_after_hours
		  FROM sites
		 WHERE deleted_at IS NULL
		 ORDER BY domain, id`)
	if err != nil {
		return nil, fmt.Errorf("list admin site rows: %w", err)
	}
	defer rows.Close()
	var out []AdminSiteRow
	for rows.Next() {
		var r AdminSiteRow
		var org sql.NullString
		var first, last sql.NullTime
		var quiet sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Domain, &org, &r.CreatedAt, &r.IsDemo, &first, &last, &quiet); err != nil {
			return nil, fmt.Errorf("scan admin site row: %w", err)
		}
		r.DisplayDomain = displayDomainFor(r.Domain)
		if org.Valid {
			id := org.String
			r.OrganizationID = &id
		}
		r.FirstEventAt = nullTimePtr(first)
		r.LastEventAt = nullTimePtr(last)
		if quiet.Valid {
			h := int(quiet.Int64)
			r.QuietAfterHours = &h
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AdminSiteMonitor is one uptime monitor of a live site, with its open episode when it has one.
type AdminSiteMonitor struct {
	ID     string
	SiteID string
	// Enabled is false for a monitor switched off: the checker reads only enabled monitors
	// (GetEnabledMonitorsDueForCheck), so its LastStatus is the last thing it saw before it was paused.
	Enabled bool
	// LastStatus is the confirmed (retry-adjusted) status of the newest check: 'up', 'down', 'inconclusive',
	// 'degraded' (before 23-11-2026, and the demo generator), or 'unknown' before the first check (the column's
	// default). InsertUptimeCheck writes it with every check.
	LastStatus    string
	LastCheckedAt *time.Time
	// OpenStatus and OpenSince are the monitor's open episode in uptime_incidents (ended_at IS NULL; the partial unique
	// index allows one per monitor): its status and the first confirmed check of the run. Nil when none is open.
	OpenStatus *string
	OpenSince  *time.Time
}

// ListAdminSiteMonitors reads every monitor of every live site in one query, with each one's open episode. Monitors
// come in each site's canonical order (name, as ListUptimeMonitorsBySiteID orders them).
func (c *Client) ListAdminSiteMonitors(ctx context.Context) ([]AdminSiteMonitor, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT m.id::text, m.site_id::text, m.enabled, m.last_status, m.last_checked_at, i.status, i.started_at
		  FROM uptime_monitors m
		  JOIN sites s ON s.id = m.site_id AND s.deleted_at IS NULL
		  LEFT JOIN uptime_incidents i ON i.monitor_id = m.id AND i.ended_at IS NULL
		 ORDER BY m.site_id, m.name, m.id`)
	if err != nil {
		return nil, fmt.Errorf("list admin site monitors: %w", err)
	}
	defer rows.Close()
	var out []AdminSiteMonitor
	for rows.Next() {
		var m AdminSiteMonitor
		var checked, since sql.NullTime
		var openStatus sql.NullString
		if err := rows.Scan(&m.ID, &m.SiteID, &m.Enabled, &m.LastStatus, &checked, &openStatus, &since); err != nil {
			return nil, fmt.Errorf("scan admin site monitor: %w", err)
		}
		m.LastCheckedAt = nullTimePtr(checked)
		m.OpenSince = nullTimePtr(since)
		if openStatus.Valid {
			s := openStatus.String
			m.OpenStatus = &s
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AdminSitePerformance is the newest SUCCESSFUL performance check of one strategy of a live site: the check whose
// numbers the site's Performance page shows (GetLatestPerformanceChecks' rule). An error row carries no score and is
// never it.
type AdminSitePerformance struct {
	SiteID   string
	Strategy string
	// Score is the Lighthouse performance category, 0 to 100 as stored; nil when the run produced no category.
	Score     *float64
	CheckedAt time.Time
}

// ListAdminSitePerformance reads the newest ok check per strategy of every live site in one query: one index probe
// per (site, strategy) on (site_id, strategy, checked_at DESC). A site with no ok check of a strategy has no row for it.
func (c *Client) ListAdminSitePerformance(ctx context.Context) ([]AdminSitePerformance, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT s.id::text, st.strategy, pc.performance_score, pc.checked_at
		  FROM sites s
		 CROSS JOIN (VALUES ('mobile'), ('desktop')) AS st(strategy)
		 CROSS JOIN LATERAL (
		       SELECT performance_score, checked_at
		         FROM performance_checks
		        WHERE site_id = s.id AND strategy = st.strategy AND status = '`+PerformanceStatusOK+`'
		        ORDER BY checked_at DESC
		        LIMIT 1) pc
		 WHERE s.deleted_at IS NULL
		 ORDER BY s.id, st.strategy`)
	if err != nil {
		return nil, fmt.Errorf("list admin site performance: %w", err)
	}
	defer rows.Close()
	var out []AdminSitePerformance
	for rows.Next() {
		var p AdminSitePerformance
		var score sql.NullFloat64
		if err := rows.Scan(&p.SiteID, &p.Strategy, &score, &p.CheckedAt); err != nil {
			return nil, fmt.Errorf("scan admin site performance: %w", err)
		}
		if score.Valid {
			v := score.Float64
			p.Score = &v
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
