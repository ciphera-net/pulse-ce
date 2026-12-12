package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// * A site's public status page (migration 324, the Uptime module's phase 6; rounds 10 to 12, rulings R25 to R30 and
// * R41): what the setup popup saves. The page itself is read by the public route from these settings, never stored.

// * UptimeStatusPage is a site's status page settings. MonitorIDs is the checks shown, in the page's order. UpdatedAt is
// * nil for a page never saved (the defaults: unpublished, every check shown, planned work and past incidents on, the
// * Figure badge).
type UptimeStatusPage struct {
	SiteID          string   `json:"site_id"`
	Published       bool     `json:"published"`
	MonitorIDs      []string `json:"monitor_ids"`
	ShowMaintenance bool     `json:"show_maintenance"`
	ShowHistory     bool     `json:"show_history"`
	BadgeLook       string   `json:"badge_look"`
	// Domain is the site's own domain for the page (R25, migration 328), nil for none; DomainState is none, waiting,
	// live or failed (the connector's word on it); DomainCheckedAt is when the connector last looked.
	Domain          *string    `json:"domain"`
	DomainState     string     `json:"domain_state"`
	DomainCheckedAt *time.Time `json:"domain_checked_at"`
	UpdatedAt       *time.Time `json:"updated_at"`
}

// * UptimeStatusPageSpec is the settings as the popup writes them.
type UptimeStatusPageSpec struct {
	Published       bool
	MonitorIDs      []string
	ShowMaintenance bool
	ShowHistory     bool
	BadgeLook       string
	// KeepDomain leaves the saved domain and its state as they are (a save that does not name one); otherwise Domain
	// is the site's own domain (normalized and checked by the caller) or nil for none. A new domain starts waiting for
	// the connector; the same domain keeps its state.
	KeepDomain bool
	Domain     *string
}

// * UptimeStatusBadgeLooks is the badge's looks (R26), the default first.
var UptimeStatusBadgeLooks = []string{"figure", "words", "days"}

// * ErrUptimeStatusPageChecks: the settings named a check that is not the site's.
var ErrUptimeStatusPageChecks = errors.New("a status page shows only the site's own checks")

// * ErrUptimeStatusDomainTaken: another site's page has this domain (the column is unique).
var ErrUptimeStatusDomainTaken = errors.New("another site's status page has this domain")

// * UptimeStatusDomainStates is the domain's states (migration 324): none, then waiting for the connector, then live, or
// * failed when Bunny refused the hostname or its certificate (the connector tries again).
var UptimeStatusDomainStates = []string{"none", "waiting", "live", "failed"}

// * DefaultUptimeStatusPage is a site's page before its first save: unpublished, showing every check the site has (in
// * the order given), planned work and past incidents on, the Figure badge.
func DefaultUptimeStatusPage(siteID string, monitorIDs []string) *UptimeStatusPage {
	ids := append([]string{}, monitorIDs...)
	return &UptimeStatusPage{SiteID: siteID, MonitorIDs: ids, ShowMaintenance: true, ShowHistory: true, BadgeLook: UptimeStatusBadgeLooks[0], DomainState: "none"}
}

// * GetUptimeStatusPage is a site's saved status page settings, or nil when the site never saved any.
func (c *Client) GetUptimeStatusPage(ctx context.Context, siteID string) (*UptimeStatusPage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	return scanUptimeStatusPage(c.getDB().QueryRowContext(ctx, `
		SELECT `+uptimeStatusPageColumns+` FROM uptime_status_pages WHERE site_id = $1`, siteID))
}

// * GetUptimeStatusPageByDomain is the page whose own domain is host and live (the page served on that hostname), or nil.
func (c *Client) GetUptimeStatusPageByDomain(ctx context.Context, host string) (*UptimeStatusPage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	return scanUptimeStatusPage(c.getDB().QueryRowContext(ctx, `
		SELECT `+uptimeStatusPageColumns+` FROM uptime_status_pages WHERE domain = $1 AND domain_state = 'live'`, host))
}

const uptimeStatusPageColumns = `site_id, published, monitor_ids::text[], show_maintenance, show_history, badge_look, domain, domain_state,
		domain_checked_at, updated_at`

func scanUptimeStatusPage(row *sql.Row) (*UptimeStatusPage, error) {
	var p UptimeStatusPage
	var ids pq.StringArray
	var domain sql.NullString
	var checked sql.NullTime
	var updated time.Time
	err := row.Scan(&p.SiteID, &p.Published, &ids, &p.ShowMaintenance, &p.ShowHistory, &p.BadgeLook, &domain, &p.DomainState, &checked, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get uptime status page: %w", err)
	}
	p.MonitorIDs = []string(ids)
	if p.MonitorIDs == nil {
		p.MonitorIDs = []string{}
	}
	if domain.Valid {
		p.Domain = &domain.String
	}
	if checked.Valid {
		p.DomainCheckedAt = &checked.Time
	}
	p.UpdatedAt = &updated
	return &p, nil
}

// * SaveUptimeStatusPage writes a site's status page settings. Every check named must be the site's own, in the same
// * statement (ErrUptimeStatusPageChecks otherwise), so a check moved or deleted meanwhile is never saved onto the page.
func (c *Client) SaveUptimeStatusPage(ctx context.Context, siteID string, spec UptimeStatusPageSpec) (*UptimeStatusPage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	ids := spec.MonitorIDs
	if ids == nil {
		ids = []string{}
	}
	var domain sql.NullString
	if spec.Domain != nil && !spec.KeepDomain {
		domain = sql.NullString{String: *spec.Domain, Valid: true}
	}
	// * The domain's columns move together: kept as they are when the save does not name a domain or names the same one;
	// * a new domain starts waiting for the connector with nothing seen yet; none clears them (the table's check holds
	// * domain and state together).
	res, err := c.getDB().ExecContext(ctx, `
		INSERT INTO uptime_status_pages (site_id, published, monitor_ids, show_maintenance, show_history, badge_look, domain, domain_state)
		SELECT $1, $2, $3::uuid[], $4, $5, $6, $7::text, CASE WHEN $7::text IS NULL THEN 'none' ELSE 'waiting' END
		WHERE (SELECT count(*) FROM uptime_monitors WHERE site_id = $1 AND id = ANY($3::uuid[])) = cardinality($3::uuid[])
		ON CONFLICT (site_id) DO UPDATE SET
			published = EXCLUDED.published, monitor_ids = EXCLUDED.monitor_ids,
			show_maintenance = EXCLUDED.show_maintenance, show_history = EXCLUDED.show_history,
			badge_look = EXCLUDED.badge_look,
			domain = CASE WHEN $8 THEN uptime_status_pages.domain ELSE EXCLUDED.domain END,
			domain_state = CASE WHEN $8 OR uptime_status_pages.domain IS NOT DISTINCT FROM EXCLUDED.domain
				THEN uptime_status_pages.domain_state ELSE EXCLUDED.domain_state END,
			domain_checked_at = CASE WHEN $8 OR uptime_status_pages.domain IS NOT DISTINCT FROM EXCLUDED.domain
				THEN uptime_status_pages.domain_checked_at END,
			domain_seen_at = CASE WHEN $8 OR uptime_status_pages.domain IS NOT DISTINCT FROM EXCLUDED.domain
				THEN uptime_status_pages.domain_seen_at END,
			updated_at = NOW()`,
		siteID, spec.Published, pq.StringArray(ids), spec.ShowMaintenance, spec.ShowHistory, spec.BadgeLook, domain, spec.KeepDomain)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" && strings.Contains(pqErr.Constraint, "domain") {
			return nil, ErrUptimeStatusDomainTaken
		}
		return nil, fmt.Errorf("save uptime status page: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, fmt.Errorf("save uptime status page: rows affected: %w", err)
	} else if n == 0 {
		return nil, ErrUptimeStatusPageChecks
	}
	return c.GetUptimeStatusPage(ctx, siteID)
}
