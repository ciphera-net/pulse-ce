package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * jwtSecretForAccess is set during server startup so verifySiteAccess can validate share cookies.
var jwtSecretForAccess string

// * SetJWTSecretForAccess stores the JWT secret for use by verifySiteAccess cookie validation.
func SetJWTSecretForAccess(cfg *config.Config) {
	jwtSecretForAccess = cfg.LocalSecret
}

// * SiteAccessStore is the minimal DB interface for site access checks (allows mocks in tests).
type SiteAccessStore interface {
	GetSiteByID(ctx context.Context, siteID string) (*database.Site, error)
}

// * verifySiteAccess checks if the user has access to the site (either as owner or public viewer)
// * Returns the site if authorized, or nil if not (and writes error to context)
func verifySiteAccess(c *gin.Context, db SiteAccessStore, siteID string) *database.Site {
	// * On the public share surface the gate (public_share.go) has already checked is_public, the share
	// * password and the page: the site it admitted is the answer.
	if IsPublicSurface(c) {
		return publicShareSite(c, siteID)
	}

	// * Try to get user from context (authenticated)
	userID, userExists := c.Get("userID")

	// * Get site
	site, err := db.GetSiteByID(c.Request.Context(), siteID)
	if err != nil {
		slog.Error("failed to get site for access check", "error", err, "siteID", siteID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
		return nil
	}
	if site == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
		return nil
	}

	// * Authorization check: allow a member of the site's organization; fall through to
	// * a public / share-password grant below.
	isAuthorized := false
	// * memberGrant is true ONLY when access is granted by ORG MEMBERSHIP, defined
	// * exactly as verifySiteOwnership defines it (a match on the site's organization_id).
	// * The site's user_id (creator) is deliberately NOT a member grant on an org-owned
	// * site: it is written once at INSERT and never updated, so an ex-member removed from
	// * the org — or one who transferred it and moved on — still matches it. Counting that
	// * as membership let an ex-member keep full-fidelity cross-tenant reads (filters,
	// * arbitrary window); the whole point of isPublicScopedRead is to stop that.
	// * The is_public / share-password fall-through below is likewise NOT a member grant:
	// * it serves unfiltered, fixed-window content regardless of who is logged in.
	memberGrant := false
	if userExists {
		if site.OrganizationID != nil {
			orgID, hasOrg := c.Get("organizationID")
			if hasOrg && orgID != "" && orgID.(string) == *site.OrganizationID {
				isAuthorized = true
				memberGrant = true
			}
		} else if site.UserID == userID.(string) {
			// * Legacy org-less site (organization_id IS NULL): the creator is the owner and
			// * there is no org to check against. None exist in production (measured 0,
			// * 18-08), but the column is nullable so this path is kept correct.
			isAuthorized = true
			memberGrant = true
		}
	}
	if !isAuthorized && site.IsPublic {
		// * Check password if protected
		if site.PasswordHash.Valid && site.PasswordHash.String != "" {
			// * Access to a password-protected share is granted ONLY by the
			// * share-session cookie issued by POST /public/sites/:id/auth. The
			// * old ?password= query fallback is gone: a password in a URL
			// * outlives the request — browser history, Referer headers, proxy
			// * and access logs — and the auth endpoint exists precisely so the
			// * secret travels once, in a request body. The 401 keeps its
			// * is_protected marker: it is what tells the share page to render
			// * the password form.
			if jwtSecretForAccess != "" && validateShareSessionCookie(c, jwtSecretForAccess, siteID) {
				isAuthorized = true
			} else {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or missing password", "is_protected": true})
				return nil
			}
		} else {
			isAuthorized = true
		}
	}

	if !isAuthorized {
		c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
		return nil
	}

	// * Record how access was granted so downstream read gates (filter refusal,
	// * fixed-window/day-interval clamps) can treat a non-member public grant exactly
	// * like the anonymous share surface.
	markSiteMember(c, memberGrant)
	return site
}
