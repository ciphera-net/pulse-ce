package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// MaxSavedFiltersPerSite bounds the sets a site can hold.
const MaxSavedFiltersPerSite = 50

// savedFiltersNameKey is the unique index on (site_id, lower(name)) (migration 274).
const savedFiltersNameKey = "saved_filters_site_name_key"

var (
	// ErrSavedFilterNameTaken: the site already has a saved filter with that name, compared ignoring case.
	ErrSavedFilterNameTaken = errors.New("saved filter name taken")
	// ErrSavedFilterLimit: the site already holds MaxSavedFiltersPerSite saved filters.
	ErrSavedFilterLimit = errors.New("saved filter limit reached")
	// ErrSavedFilterNotFound: no saved filter with that id belongs to that site.
	ErrSavedFilterNotFound = errors.New("saved filter not found")
)

// SavedFilter is a filter set a team saved on a site. Filters is the dashboard's `filters` query string.
type SavedFilter struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Filters   string    `json:"filters"`
	CreatedAt time.Time `json:"created_at"`
}

// ListSavedFilters returns a site's saved filters, newest first. The result is never nil.
func (c *Client) ListSavedFilters(ctx context.Context, siteID string) ([]SavedFilter, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx,
		`SELECT id, name, filters, created_at FROM saved_filters WHERE site_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`,
		siteID, MaxSavedFiltersPerSite)
	if err != nil {
		return nil, fmt.Errorf("list saved filters: %w", err)
	}
	defer rows.Close()

	out := []SavedFilter{}
	for rows.Next() {
		var f SavedFilter
		if err := rows.Scan(&f.ID, &f.Name, &f.Filters, &f.CreatedAt); err != nil {
			return nil, fmt.Errorf("list saved filters: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list saved filters: %w", err)
	}
	return out, nil
}

// CreateSavedFilter stores a saved filter for the site. It returns ErrSavedFilterLimit at
// MaxSavedFiltersPerSite and ErrSavedFilterNameTaken when the unique index refuses the name: the name is not
// pre-checked, so two racing requests cannot both pass. The count is taken under a per-site advisory lock for the
// same reason.
func (c *Client) CreateSavedFilter(ctx context.Context, siteID, name, filters string) (*SavedFilter, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	tx, err := c.primaryDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("create saved filter: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('saved_filters:' || $1::text))`, siteID); err != nil {
		return nil, fmt.Errorf("create saved filter: %w", err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM saved_filters WHERE site_id = $1`, siteID).Scan(&n); err != nil {
		return nil, fmt.Errorf("create saved filter: %w", err)
	}
	if n >= MaxSavedFiltersPerSite {
		return nil, ErrSavedFilterLimit
	}

	var f SavedFilter
	err = tx.QueryRowContext(ctx,
		`INSERT INTO saved_filters (site_id, name, filters) VALUES ($1, $2, $3) RETURNING id, name, filters, created_at`,
		siteID, name, filters).Scan(&f.ID, &f.Name, &f.Filters, &f.CreatedAt)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == savedFiltersNameKey {
			return nil, ErrSavedFilterNameTaken
		}
		return nil, fmt.Errorf("create saved filter: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("create saved filter: %w", err)
	}
	return &f, nil
}

// DeleteSavedFilter deletes a saved filter of THIS site and returns its name. The WHERE carries site_id, so an id
// of another site's row is ErrSavedFilterNotFound and the row survives.
func (c *Client) DeleteSavedFilter(ctx context.Context, siteID, savedFilterID string) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var name string
	err := c.getDB().QueryRowContext(ctx,
		`DELETE FROM saved_filters WHERE id = $1 AND site_id = $2 RETURNING name`, savedFilterID, siteID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSavedFilterNotFound
	}
	if err != nil {
		return "", fmt.Errorf("delete saved filter: %w", err)
	}
	return name, nil
}
