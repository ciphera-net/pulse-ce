package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// The data-deletion notice (internal/retentionnotice) and the plan-end emails' data sentence (round 23, ruled
// 28-11-2026; plan an internal note, "The data-deletion notice (R2)"): the
// reads that say when a site's oldest data is first deleted, and whether a workspace holds data older than a period.

// DataDeletionNoticeSite is one live site the data-deletion notice considers: its team, its domain and timezone, when
// Postgres saw its first event, and its retention as the purge reads it (ListSitesWithRetention's plan and hold).
//
// 🔑 FirstEventAt only narrows the candidates: nothing a site still holds is older than its first event, so a site whose
// first event is too recent cannot be due. It is never the day the notice states. sites.first_event_at is never reset
// (a data reset keeps it), so it can name a day whose events are gone; the day comes from FirstCountedPageview.
type DataDeletionNoticeSite struct {
	SiteID          string
	OrganizationID  string
	Domain          string
	Timezone        string
	FirstEventAt    time.Time
	RetentionMonths int
}

// ListDataDeletionNoticeSites returns every live site that is not the demo and has received an event.
func (c *Client) ListDataDeletionNoticeSites(ctx context.Context) ([]DataDeletionNoticeSite, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, organization_id, domain, COALESCE(timezone, ''), first_event_at, `+siteRetentionPlansSQL+`
		  FROM sites
		 WHERE deleted_at IS NULL AND NOT COALESCE(is_demo, false) AND first_event_at IS NOT NULL
		 ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list data deletion notice sites: %w", err)
	}
	defer rows.Close()
	var out []DataDeletionNoticeSite
	for rows.Next() {
		var s DataDeletionNoticeSite
		var planID, heldPlanID sql.NullString
		if err := rows.Scan(&s.SiteID, &s.OrganizationID, &s.Domain, &s.Timezone, &s.FirstEventAt, &planID, &heldPlanID); err != nil {
			return nil, fmt.Errorf("list data deletion notice sites: scan: %w", err)
		}
		s.RetentionMonths = siteRetentionMonths(planID, heldPlanID)
		out = append(out, s)
	}
	return out, rows.Err()
}

// FirstCountedPageview is the instant of the site's first counted native pageview (firstCountedPageview: not excluded,
// not convicted, no held session), invalid when it has none: where the dashboard's history starts, and so the first day
// the retention purge removes that a person can see.
func (c *Client) FirstCountedPageview(ctx context.Context, siteID string) (sql.NullTime, error) {
	return c.firstCountedPageview(ctx, siteID)
}

// OldestCountedPageview is the earliest first counted pageview across the workspace's live sites that are not the demo,
// and false when none of them has one: the oldest day a member of the workspace can see.
func (c *Client) OldestCountedPageview(ctx context.Context, orgID string) (time.Time, bool, error) {
	ids, err := c.liveSiteIDsWithEvents(ctx, orgID)
	if err != nil {
		return time.Time{}, false, err
	}
	var oldest time.Time
	found := false
	for _, id := range ids {
		first, err := c.firstCountedPageview(ctx, id)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("oldest counted pageview: %w", err)
		}
		if first.Valid && (!found || first.Time.Before(oldest)) {
			oldest, found = first.Time, true
		}
	}
	return oldest, found, nil
}

func (c *Client) liveSiteIDsWithEvents(ctx context.Context, orgID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id FROM sites
		 WHERE organization_id = $1 AND deleted_at IS NULL AND NOT COALESCE(is_demo, false) AND first_event_at IS NOT NULL
		 ORDER BY id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list live sites with events: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list live sites with events: scan: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetRetentionHoldUntil is when the workspace's plan-end retention hold ends (organization_billing.retention_hold_until,
// written by the statement that moves a team to the free plan, planEndRetentionHoldSet), nil when it has none.
func (c *Client) GetRetentionHoldUntil(ctx context.Context, orgID string) (*time.Time, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var until sql.NullTime
	err := c.getDB().QueryRowContext(ctx,
		`SELECT retention_hold_until FROM organization_billing WHERE organization_id = $1`, orgID).Scan(&until)
	if err == sql.ErrNoRows || (err == nil && !until.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get retention hold: %w", err)
	}
	t := until.Time.UTC()
	return &t, nil
}
