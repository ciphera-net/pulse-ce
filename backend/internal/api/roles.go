package api

// Role READS only. Custom-role CRUD was removed by the pre-launch triage
// (batch 4): the product's assignable roles are the built-ins, membership is
// mirrored from ciphera-id by slug, and the roles UI is a read-only matrix.
// Site-scoping ENFORCEMENT is untouched — it lives in middleware.go and
// sites_overview.go and existing site-scoped roles keep working.

import (
	"log/slog"
	"net/http"
	"regexp"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
)

// slugRegex enforces lowercase alphanumeric + hyphen, 2–32 chars.
var slugRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}[a-z0-9]$`)

// auditActorID returns the authenticated user's ID from the request context as a
// pointer suitable for InsertAuditLog, or nil when no user is present.
func auditActorID(c *gin.Context) *string {
	if uid, ok := c.Get("userID"); ok {
		if uidStr, ok := uid.(string); ok && uidStr != "" {
			return &uidStr
		}
	}
	return nil
}

// ListRolesHandler GET /roles — lists all roles for the authenticated org.
//
// Any member of the team may call it: main.go mounts it behind ResolveTeam and
// RequireTeam and no permission gate. The roles are the fixed built-ins, so the
// list (names, slugs, permission sets) is product constants, and the Members and
// API keys pages read it for people who are not the owner.
func ListRolesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgIDVal, _ := c.Get("organizationID")
		orgID, _ := orgIDVal.(string)
		if orgID == "" {
			respondOrgRequired(c)
			return
		}

		roles, err := db.ListOrganizationRoles(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to list roles", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list roles"})
			return
		}
		if roles == nil {
			roles = []database.OrganizationRole{}
		}

		type roleWithSites struct {
			database.OrganizationRole
			SiteIDs []string `json:"site_ids"`
		}
		enriched := make([]roleWithSites, len(roles))
		for i, r := range roles {
			enriched[i] = roleWithSites{OrganizationRole: r}
			if r.SiteScoped {
				ids, err := db.ListGrantedSiteIDs(c.Request.Context(), r.ID)
				if err == nil {
					enriched[i].SiteIDs = ids
				}
			}
			if enriched[i].SiteIDs == nil {
				enriched[i].SiteIDs = []string{}
			}
		}
		c.JSON(http.StatusOK, gin.H{"roles": enriched})
	}
}

// ListPermissionsHandler GET /permissions — returns all permission groups.
// No database access required.
func ListPermissionsHandler() gin.HandlerFunc {
	groups := permissions.AllPermissionGroups()
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"groups": groups})
	}
}

// myPermissionsResponse builds the standard response for MyPermissionsHandler.
// When the role is site-scoped the response includes site_scoped=true and the
// list of granted site UUIDs so the frontend can filter its UI accordingly.
func myPermissionsResponse(
	c *gin.Context,
	db *database.Client,
	roleID string,
	perms []permissions.Permission,
) {
	scoped, _ := db.IsSiteScoped(c.Request.Context(), roleID)
	resp := gin.H{
		"permissions": perms,
		"site_scoped": scoped,
	}
	if scoped {
		siteIDs, err := db.ListGrantedSiteIDs(c.Request.Context(), roleID)
		if err != nil {
			slog.Error("my-permissions: failed to list granted site ids", "error", err, "roleID", roleID)
			siteIDs = []string{}
		}
		if siteIDs == nil {
			siteIDs = []string{}
		}
		resp["site_ids"] = siteIDs
	}
	c.JSON(http.StatusOK, resp)
}

// MyPermissionsHandler GET /roles/my-permissions — returns the authenticated
// user's resolved permissions.
//
// Resolution order:
//  1. "roleID" context key (UUID) → full resolver lookup (new JWTs).
//  2. orgID + userID → DB lookup for the member's role_id → resolver.
//  3. "organizationRole" context key (slug) → built-in defaults (old JWTs).
func MyPermissionsHandler(db *database.Client, resolver *permissions.Resolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()

		// Path 1: roleID UUID already in context (future JWT shape).
		if roleIDVal, ok := c.Get("roleID"); ok {
			if roleID, ok := roleIDVal.(string); ok && roleID != "" {
				perms, err := resolver.GetPermissions(ctx, roleID)
				if err != nil {
					slog.Error("my-permissions: resolver failed", "error", err)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resolve permissions"})
					return
				}
				myPermissionsResponse(c, db, roleID, perms)
				return
			}
		}

		// Path 2: look up the member's role UUID from the DB using orgID + userID.
		orgIDVal, _ := c.Get("organizationID")
		orgID, _ := orgIDVal.(string)
		userIDVal, _ := c.Get("userID")
		userID, _ := userIDVal.(string)

		if orgID != "" && userID != "" {
			roleID, err := db.GetMemberRoleID(ctx, orgID, userID)
			if err == nil && roleID != "" {
				perms, err := resolver.GetPermissions(ctx, roleID)
				if err != nil {
					slog.Error("my-permissions: resolver failed after DB lookup", "error", err, "roleID", roleID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to resolve permissions"})
					return
				}
				myPermissionsResponse(c, db, roleID, perms)
				return
			}
		}

		// Path 3: backward compat — old JWT carries slug only.
		// Built-in roles are never site-scoped (enforced by DB constraint).
		slugVal, _ := c.Get("organizationRole")
		slug, _ := slugVal.(string)

		var resolved []permissions.Permission
		switch slug {
		case "owner":
			resolved = permissions.AllPermissions
		case "admin":
			resolved = permissions.DefaultAdminPermissions
		case "member":
			resolved = permissions.DefaultMemberPermissions
		default:
			// No org context at all — return empty set rather than erroring.
			resolved = []permissions.Permission{}
		}
		c.JSON(http.StatusOK, gin.H{"permissions": resolved, "site_scoped": false})
	}
}
