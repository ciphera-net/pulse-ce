package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// * The page-decay watcher's (internal/pagedecaywatch) two reads outside page_daily: the sites a pass
// * judges (ListBaselineSites) and the instant a site's timezone last changed (SiteTimezoneChangedAt).
// * Both served the traffic watcher too until it was removed on 06-11-2026, together with the
// * per-day visitor history this file read for it from ClickHouse.

// * BaselineHistory reads a site's timezone-change history. One read since the traffic watcher's
// * history went; the name stays, so the page-decay watcher and the tests call it as before.
type BaselineHistory struct{ c *Client }

// * NewBaselineHistory returns the reader.
func NewBaselineHistory(c *Client) *BaselineHistory { return &BaselineHistory{c: c} }

// * SiteTimezoneChangedAt returns the instant of the most recent
// * `site_timezone_changed` audit entry for a site, or the zero time.
// *
// * ⚠️ The entry lives in org_audit_log with the site id inside the JSONB
// * payload, not in a column — the table is org-scoped and Pulse writes the
// * site id as `payload->>'site_id'` (internal/api/sites.go).
func (b *BaselineHistory) SiteTimezoneChangedAt(ctx context.Context, siteID string) (time.Time, error) {
	var at time.Time
	err := b.c.DB().QueryRowContext(ctx, `
		SELECT occurred_at FROM org_audit_log
		 WHERE action = 'site_timezone_changed' AND payload->>'site_id' = $1
		 ORDER BY occurred_at DESC LIMIT 1`, siteID).Scan(&at)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, fmt.Errorf("baseline: reading timezone-change audit for %s: %w", siteID, err)
	}
	return at, nil
}

// * BaselineSite is the minimum a detector needs to judge a site.
type BaselineSite struct {
	ID       string
	Domain   string
	Timezone string
}

// * ListBaselineSites returns every LIVE site, for a fleet sweep.
// *
// * 🔴 `deleted_at IS NULL` IS NOT DECORATION. A soft-deleted site keeps its row
// * for a SEVEN-DAY grace period (internal/retention/soft_delete_purge.go) while
// * disappearing from every customer-facing read — GetSiteByDomain,
// * ListSitesByUserID and ListSitesByOrganizationID all filter it. Without this
// * clause the page-decay watcher would go on judging a site the customer has
// * deleted and can no longer see anywhere in the product.
// *
// * 🔑 The sibling watcher already got this right: ListStalledSites
// * (sites.go:794), written days earlier in the same programme, opens
// * `WHERE deleted_at IS NULL`. This one did not, and the inconsistency is the
// * tell — when two queries in one feature disagree about a filter, one of them
// * is wrong.
// *
// * The demo site is never listed. It is a synthetic site whose traffic the demo generator writes, and its
// * team's one member is a real account: a stretch in which the generator was stopped reads as pages
// * losing their visitors, and the page-decay watcher would mail that person about pages nobody visits. It
// * also records an episode for every site it judges, in shadow mode too.
// * (an internal note §5b, E8)
func (c *Client) ListBaselineSites(ctx context.Context) ([]BaselineSite, error) {
	rows, err := c.DB().QueryContext(ctx,
		`SELECT id, domain, COALESCE(timezone, '') FROM sites WHERE deleted_at IS NULL AND NOT is_demo ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BaselineSite{}
	for rows.Next() {
		var s BaselineSite
		if err := rows.Scan(&s.ID, &s.Domain, &s.Timezone); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
