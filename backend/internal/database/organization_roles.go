package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// OrganizationRole mirrors the organization_roles table.
type OrganizationRole struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organization_id"`
	Name           string    `json:"name"`
	Slug           string    `json:"slug"`
	IsBuiltin      bool      `json:"is_builtin"`
	SiteScoped     bool      `json:"site_scoped"`
	Color          *string   `json:"color,omitempty"`
	Permissions    []string  `json:"permissions"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// scanRole scans a single organization_roles row into an OrganizationRole.
func scanRole(row func(...any) error) (*OrganizationRole, error) {
	var r OrganizationRole
	var color sql.NullString
	err := row(
		&r.ID,
		&r.OrganizationID,
		&r.Name,
		&r.Slug,
		&r.IsBuiltin,
		&r.SiteScoped,
		&color,
		pq.Array(&r.Permissions),
		&r.CreatedAt,
		&r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if color.Valid {
		r.Color = &color.String
	}
	return &r, nil
}

// ErrRoleNotFound reports a role that doesn't exist (by id or, within an
// org, by slug). Callers use errors.Is to distinguish "org has no such role"
// — possibly an org whose built-in roles were never seeded — from real query
// failures.
var ErrRoleNotFound = errors.New("organization role not found")

const roleSelectColumns = `id, organization_id, name, slug, is_builtin, site_scoped, color, permissions, created_at, updated_at`

// GetOrganizationRole fetches a single role by its ID.
// Implements permissions.RoleStore.
func (c *Client) GetOrganizationRole(ctx context.Context, roleID string) (*permissions.RoleRecord, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var r permissions.RoleRecord
	err := c.getDB().QueryRowContext(ctx, `
		SELECT id, slug, is_builtin, site_scoped, permissions
		FROM organization_roles
		WHERE id = $1`,
		roleID,
	).Scan(&r.ID, &r.Slug, &r.IsBuiltin, &r.SiteScoped, pq.Array(&r.Permissions))
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("role not found: %s", roleID)
	}
	if err != nil {
		return nil, fmt.Errorf("get organization role: %w", err)
	}
	return &r, nil
}

// GetOrganizationRoleForOrg fetches a single role by ID, scoped to the owning
// organization. A role that belongs to a different org (or a non-existent ID)
// returns a "role not found" error so callers surface a 404 without leaking
// the existence of another tenant's role.
//
// This is the getter the admin CRUD handlers must use — GetOrganizationRole
// (the RoleStore interface method) resolves the caller's OWN role UUID from a
// verified JWT and is intentionally not org-scoped.
func (c *Client) GetOrganizationRoleForOrg(ctx context.Context, orgID, roleID string) (*permissions.RoleRecord, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var r permissions.RoleRecord
	err := c.getDB().QueryRowContext(ctx, `
		SELECT id, slug, is_builtin, site_scoped, permissions
		FROM organization_roles
		WHERE id = $1 AND organization_id = $2`,
		roleID, orgID,
	).Scan(&r.ID, &r.Slug, &r.IsBuiltin, &r.SiteScoped, pq.Array(&r.Permissions))
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("role not found: %s", roleID)
	}
	if err != nil {
		return nil, fmt.Errorf("get organization role: %w", err)
	}
	return &r, nil
}

// GetOrganizationRoleBySlug fetches a role by org ID and slug.
// Used for backward-compatible JWT resolution where old tokens carry a role
// string (e.g. "admin") rather than a role UUID.
func (c *Client) GetOrganizationRoleBySlug(ctx context.Context, orgID, slug string) (*permissions.RoleRecord, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var r permissions.RoleRecord
	err := c.getDB().QueryRowContext(ctx, `
		SELECT id, slug, is_builtin, site_scoped, permissions
		FROM organization_roles
		WHERE organization_id = $1 AND slug = $2`,
		orgID, slug,
	).Scan(&r.ID, &r.Slug, &r.IsBuiltin, &r.SiteScoped, pq.Array(&r.Permissions))
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: org=%s slug=%s", ErrRoleNotFound, orgID, slug)
	}
	if err != nil {
		return nil, fmt.Errorf("get organization role by slug: %w", err)
	}
	return &r, nil
}

// ListOrganizationRoles returns all roles for an org, built-in roles first,
// then custom roles ordered by name.
func (c *Client) ListOrganizationRoles(ctx context.Context, orgID string) ([]OrganizationRole, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT `+roleSelectColumns+`
		FROM organization_roles
		WHERE organization_id = $1
		ORDER BY is_builtin DESC, name ASC`,
		orgID,
	)
	if err != nil {
		return nil, fmt.Errorf("list organization roles: %w", err)
	}
	defer rows.Close()

	var roles []OrganizationRole
	for rows.Next() {
		r, err := scanRole(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list organization roles: scan: %w", err)
		}
		roles = append(roles, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list organization roles: %w", err)
	}
	return roles, nil
}

// CreateOrganizationRole inserts a new custom role for an org. No production
// caller since custom-role CRUD was removed (pre-launch triage batch 4); kept
// as the documented write shape — site-scoping tests build their scoped-role
// fixtures through it, so the row a future role feature would write stays
// exercised against the real schema.
// Returns an error if the slug is already taken within the org, or if the org
// already has 10 custom roles (built-in roles are excluded from the count).
func (c *Client) CreateOrganizationRole(
	ctx context.Context,
	orgID, name, slug, color string,
	perms []string,
	siteScoped bool,
) (*OrganizationRole, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	// Enforce max 10 custom roles per org.
	var customCount int
	err := c.getDB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM organization_roles
		WHERE organization_id = $1 AND is_builtin = FALSE`,
		orgID,
	).Scan(&customCount)
	if err != nil {
		return nil, fmt.Errorf("create organization role: count custom roles: %w", err)
	}
	if customCount >= 10 {
		return nil, fmt.Errorf("create organization role: maximum of 10 custom roles per organization reached")
	}

	id := uuid.New().String()
	var nullColor sql.NullString
	if color != "" {
		nullColor = sql.NullString{String: color, Valid: true}
	}

	r, err := scanRole(c.getDB().QueryRowContext(ctx, `
		INSERT INTO organization_roles
			(id, organization_id, name, slug, is_builtin, site_scoped, color, permissions, created_at, updated_at)
		VALUES ($1, $2, $3, $4, FALSE, $5, $6, $7, NOW(), NOW())
		RETURNING `+roleSelectColumns,
		id, orgID, name, slug, siteScoped, nullColor, pq.Array(perms),
	).Scan)
	if err != nil {
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("create organization role: slug %q already exists in this organization", slug)
		}
		return nil, fmt.Errorf("create organization role: %w", err)
	}
	return r, nil
}

// GetMemberRoleID returns the role_id for a member of an org.
// Used by auth middleware to resolve role permissions from the stored role UUID.
// * ErrMemberNotFound is GetMemberRoleID's answer when the user is not a member
// * of the organisation. A machine principal acting for that user (an MCP
// * grant) must tell this apart from a failed lookup: one revokes the grant,
// * the other fails closed and retries.
var ErrMemberNotFound = errors.New("member not found")

func (c *Client) GetMemberRoleID(ctx context.Context, orgID, userID string) (string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var roleID string
	err := c.getDB().QueryRowContext(ctx, `
		SELECT role_id FROM organization_members
		WHERE organization_id = $1 AND user_id = $2`,
		orgID, userID,
	).Scan(&roleID)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("get member role id: org=%s user=%s: %w", orgID, userID, ErrMemberNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("get member role id: %w", err)
	}
	return roleID, nil
}

// IsSiteScoped returns whether the given role has site-scoped access enabled.
func (c *Client) IsSiteScoped(ctx context.Context, roleID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var scoped bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT site_scoped FROM organization_roles WHERE id = $1`,
		roleID,
	).Scan(&scoped)
	if err == sql.ErrNoRows {
		return false, fmt.Errorf("is site scoped: role not found: %s", roleID)
	}
	if err != nil {
		return false, fmt.Errorf("is site scoped: %w", err)
	}
	return scoped, nil
}

// HasSiteGrant returns whether the given role has an explicit grant for siteID.
func (c *Client) HasSiteGrant(ctx context.Context, roleID, siteID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var exists bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM role_site_grants WHERE role_id = $1 AND site_id = $2)`,
		roleID, siteID,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("has site grant: %w", err)
	}
	return exists, nil
}

// ListGrantedSiteIDs returns the UUIDs of all sites granted to the given role.
func (c *Client) ListGrantedSiteIDs(ctx context.Context, roleID string) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT site_id FROM role_site_grants WHERE role_id = $1`,
		roleID,
	)
	if err != nil {
		return nil, fmt.Errorf("list granted site ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list granted site ids: scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list granted site ids: %w", err)
	}
	return ids, nil
}

// AddSiteGrant adds a single site grant for a role, doing nothing if the grant
// already exists. No production caller since invite-metadata site grants were
// removed with custom-role CRUD (batch 4); kept because the fleet-deck
// narrowing test constructs its site-scoped fixture through it, and it is the
// one place the grant write shape is recorded. Use it when you want to add
// grants without touching existing ones (e.g. on invite link accept).
func (c *Client) AddSiteGrant(ctx context.Context, roleID, orgID, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO role_site_grants (id, organization_id, role_id, site_id)
		VALUES (gen_random_uuid(), $1, $2, $3)
		ON CONFLICT (role_id, site_id) DO NOTHING`,
		orgID, roleID, siteID,
	)
	if err != nil {
		return fmt.Errorf("add site grant: %w", err)
	}
	return nil
}

// ListAccessibleSites returns the sites a role can access within an org.
// For non-site-scoped roles, all org sites are returned.
// For site-scoped roles, only the explicitly granted sites are returned.
func (c *Client) ListAccessibleSites(ctx context.Context, orgID, roleID string) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var scoped bool
	err := c.getDB().QueryRowContext(ctx, `
		SELECT site_scoped FROM organization_roles WHERE id = $1`,
		roleID,
	).Scan(&scoped)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("list accessible sites: check site_scoped: %w", err)
	}

	query := `
		SELECT ` + siteColumns + `
		FROM sites
		WHERE organization_id = $1 AND deleted_at IS NULL`

	var rows *sql.Rows
	if scoped {
		query += ` AND id IN (SELECT site_id FROM role_site_grants WHERE role_id = $2) ORDER BY created_at DESC`
		rows, err = c.getDB().QueryContext(ctx, query, orgID, roleID)
	} else {
		query += ` ORDER BY created_at DESC`
		rows, err = c.getDB().QueryContext(ctx, query, orgID)
	}
	if err != nil {
		return nil, fmt.Errorf("list accessible sites: %w", err)
	}
	defer rows.Close()

	var sites []*Site
	for rows.Next() {
		site, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list accessible sites: scan: %w", err)
		}
		sites = append(sites, site)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list accessible sites: %w", err)
	}
	return sites, nil
}

// isUniqueViolation returns true when err is a PostgreSQL unique-constraint
// violation (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	if pqErr, ok := err.(*pq.Error); ok {
		return pqErr.Code == "23505"
	}
	return false
}
