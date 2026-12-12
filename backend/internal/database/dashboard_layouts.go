package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// GetSiteDashboardLayout returns how a site's team arranged its dashboard (migration 276), or nil when it never was:
// the standard dashboard.
func (c *Client) GetSiteDashboardLayout(ctx context.Context, siteID string) (json.RawMessage, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var raw []byte
	err := c.getDB().QueryRowContext(ctx, `SELECT layout FROM site_dashboard_layouts WHERE site_id = $1`, siteID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get site dashboard layout: %w", err)
	}
	return json.RawMessage(raw), nil
}

// layoutRevisionSQL is a layout's revision (PUL-88, I3): its updated_at in microseconds since the epoch, as text. A
// member's save names the revision it started from, so a save that would overwrite a layout someone else saved
// meanwhile is refused instead of silently winning. EXTRACT returns numeric (exact) on PostgreSQL 14 and later.
const layoutRevisionSQL = `(EXTRACT(EPOCH FROM updated_at) * 1000000)::bigint`

// GetSiteDashboardLayoutRevision is GetSiteDashboardLayout with the layout's revision; "" with a nil layout when the
// site was never arranged.
func (c *Client) GetSiteDashboardLayoutRevision(ctx context.Context, siteID string) (json.RawMessage, string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var raw []byte
	var rev int64
	err := c.getDB().QueryRowContext(ctx,
		`SELECT layout, `+layoutRevisionSQL+` FROM site_dashboard_layouts WHERE site_id = $1`, siteID).Scan(&raw, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get site dashboard layout revision: %w", err)
	}
	return json.RawMessage(raw), strconv.FormatInt(rev, 10), nil
}

// SetSiteDashboardLayout stores a site's layout, replacing the one it had, and returns the new revision. layout must
// already be validated (api.ParseDashboardLayout): the table checks only that it is an array of at most 8 KB.
//
// base is the revision the writer started from: nil writes whatever is stored now; "" writes only while the site has
// no layout; a revision writes only while the stored layout still has it. The check and the write are one statement.
// ok is false, and nothing is written, when base no longer matches.
func (c *Client) SetSiteDashboardLayout(ctx context.Context, siteID string, layout json.RawMessage, base *string) (revision string, ok bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var rev int64
	switch {
	case base == nil:
		err = c.getDB().QueryRowContext(ctx,
			`INSERT INTO site_dashboard_layouts (site_id, layout, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT (site_id) DO UPDATE SET layout = EXCLUDED.layout, updated_at = now()
			 RETURNING `+layoutRevisionSQL, siteID, []byte(layout)).Scan(&rev)
	case *base == "":
		err = c.getDB().QueryRowContext(ctx,
			`INSERT INTO site_dashboard_layouts (site_id, layout, updated_at) VALUES ($1, $2, now())
			 ON CONFLICT (site_id) DO NOTHING
			 RETURNING `+layoutRevisionSQL, siteID, []byte(layout)).Scan(&rev)
	default:
		want, perr := strconv.ParseInt(*base, 10, 64)
		if perr != nil {
			return "", false, fmt.Errorf("set site dashboard layout: base %q is not a revision", *base)
		}
		err = c.getDB().QueryRowContext(ctx,
			`UPDATE site_dashboard_layouts SET layout = $2, updated_at = now()
			 WHERE site_id = $1 AND `+layoutRevisionSQL+` = $3
			 RETURNING `+layoutRevisionSQL, siteID, []byte(layout), want).Scan(&rev)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("set site dashboard layout: %w", err)
	}
	return strconv.FormatInt(rev, 10), true, nil
}

// DeleteSiteDashboardLayout puts a site back on the standard dashboard. Deleting a layout the site never had is not
// an error. base as for SetSiteDashboardLayout: nil deletes whatever is stored; "" (the writer saw no layout) is
// refused when one exists now; a revision deletes only that layout, and a site already back on the standard
// dashboard is not a conflict, since the result is the same. ok is false, and nothing is deleted, on a conflict.
func (c *Client) DeleteSiteDashboardLayout(ctx context.Context, siteID string, base *string) (ok bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if base == nil {
		if _, err := c.getDB().ExecContext(ctx, `DELETE FROM site_dashboard_layouts WHERE site_id = $1`, siteID); err != nil {
			return false, fmt.Errorf("delete site dashboard layout: %w", err)
		}
		return true, nil
	}
	if *base != "" {
		want, perr := strconv.ParseInt(*base, 10, 64)
		if perr != nil {
			return false, fmt.Errorf("delete site dashboard layout: base %q is not a revision", *base)
		}
		res, err := c.getDB().ExecContext(ctx,
			`DELETE FROM site_dashboard_layouts WHERE site_id = $1 AND `+layoutRevisionSQL+` = $2`, siteID, want)
		if err != nil {
			return false, fmt.Errorf("delete site dashboard layout: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return true, nil
		}
	}
	// Nothing deleted: a conflict exactly when a layout is stored now.
	var exists bool
	if err := c.getDB().QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM site_dashboard_layouts WHERE site_id = $1)`, siteID).Scan(&exists); err != nil {
		return false, fmt.Errorf("delete site dashboard layout: %w", err)
	}
	return !exists, nil
}
