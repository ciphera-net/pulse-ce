package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// * Goal represents a goal configuration (display name + event name)
type Goal struct {
	ID        string    `json:"id" db:"id"`
	SiteID    string    `json:"site_id" db:"site_id"`
	Name      string    `json:"name" db:"name"`
	EventName string    `json:"event_name" db:"event_name"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
	UpdatedAt time.Time `json:"updated_at" db:"updated_at"`
}

// * GetGoalsBySiteID returns all goals for a site
func (c *Client) GetGoalsBySiteID(ctx context.Context, siteID string) ([]*Goal, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT id, site_id, name, event_name, created_at, updated_at
		FROM goals
		WHERE site_id = $1
		ORDER BY name ASC
		LIMIT 200
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID)
	if err != nil {
		return nil, fmt.Errorf("get goals by site id: %w", err)
	}
	defer rows.Close()

	var goals []*Goal
	for rows.Next() {
		var g Goal
		if err := rows.Scan(&g.ID, &g.SiteID, &g.Name, &g.EventName, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("get goals by site id: %w", err)
		}
		goals = append(goals, &g)
	}
	return goals, rows.Err()
}

// * GetGoalDisplayNames returns each configured goal's name keyed by its event_name, for every
// * goal of the site. It is the display_name the Postgres goal card carries through its
// * `LEFT JOIN goals g ON g.site_id = $1 AND g.event_name = …` (goals is UNIQUE(site_id,
// * event_name) and name is NOT NULL, so the join yields at most one name per event), for an
// * engine whose own store has no goals table: the ClickHouse dashboard engine (PULSE-236).
// * Unbounded on purpose, unlike GetGoalsBySiteID's LIMIT 200: the join it stands in for has no
// * limit either.
func (c *Client) GetGoalDisplayNames(ctx context.Context, siteID string) (map[string]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT event_name, name FROM goals WHERE site_id = $1`, siteID)
	if err != nil {
		return nil, fmt.Errorf("get goal display names: %w", err)
	}
	defer rows.Close()

	names := make(map[string]string)
	for rows.Next() {
		var eventName, name string
		if err := rows.Scan(&eventName, &name); err != nil {
			return nil, fmt.Errorf("get goal display names: %w", err)
		}
		names[eventName] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("get goal display names: %w", err)
	}
	return names, nil
}

// * CreateGoal creates a new goal
func (c *Client) CreateGoal(ctx context.Context, siteID, name, eventName string) (*Goal, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	id := uuid.New().String()
	query := `
		INSERT INTO goals (id, site_id, name, event_name)
		VALUES ($1, $2, $3, $4)
		RETURNING id, site_id, name, event_name, created_at, updated_at
	`
	var g Goal
	err := c.getDB().QueryRowContext(ctx, query, id, siteID, name, eventName).Scan(
		&g.ID, &g.SiteID, &g.Name, &g.EventName, &g.CreatedAt, &g.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("create goal: %w", err)
	}
	return &g, nil
}

// * UpdateGoal updates a goal
func (c *Client) UpdateGoal(ctx context.Context, goalID, siteID, name, eventName string) (*Goal, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		UPDATE goals SET name = $3, event_name = $4, updated_at = NOW()
		WHERE id = $1 AND site_id = $2
		RETURNING id, site_id, name, event_name, created_at, updated_at
	`
	var g Goal
	err := c.getDB().QueryRowContext(ctx, query, goalID, siteID, name, eventName).Scan(
		&g.ID, &g.SiteID, &g.Name, &g.EventName, &g.CreatedAt, &g.UpdatedAt,
	)
	if err != nil {
		// * No matching (goal, site) row — a stale or foreign goalId. Surface a
		// * not-found sentinel so the handler can map it to 404 rather than 500
		// * (mirrors DeleteGoal's RowsAffected()==0 handling).
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("goal not found")
		}
		return nil, fmt.Errorf("update goal: %w", err)
	}
	return &g, nil
}

// * DeleteGoal deletes a goal
func (c *Client) DeleteGoal(ctx context.Context, goalID, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `DELETE FROM goals WHERE id = $1 AND site_id = $2`
	result, err := c.getDB().ExecContext(ctx, query, goalID, siteID)
	if err != nil {
		return fmt.Errorf("delete goal: %w", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return errors.New("goal not found")
	}
	return nil
}

// * OrgHasGoal reports whether ANY live site in the organization has a goal —
// * the Getting Started checklist's completion check (WS2.4b). Org-wide on
// * purpose: the old frontend check read sites[0]'s goals only, so a goal on
// * any later site never completed the item. Soft-deleted sites don't count;
// * their goals describe a site the customer removed.
func (c *Client) OrgHasGoal(ctx context.Context, orgID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var exists bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM goals g
			JOIN sites s ON s.id = g.site_id
			WHERE s.organization_id = $1 AND s.deleted_at IS NULL
		)`, orgID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("org has goal: %w", err)
	}
	return exists, nil
}
