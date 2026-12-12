package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * PublicSiteLister is the slice of the database client the site listing needs.
// * Narrow by design, matching APIKeyStore and QuotaStore, so the handler is
// * testable without a live Postgres.
type PublicSiteLister interface {
	ListSitesByOrganizationID(ctx context.Context, orgID string) ([]*database.Site, error)
}

// * PublicOrgNameReader is the slice of the database client APIKeyMeHandler
// * needs to fill organization.name (PULSE-92 §3). Narrow by design, same
// * shape as PublicSiteLister — testable without a live Postgres.
type PublicOrgNameReader interface {
	GetOrganizationsByIDs(ctx context.Context, ids []string) (map[string]database.OrganizationDirectoryRow, error)
}

// * APIKeyMeHandler validates a key and describes it.
// *
// * The endpoint exists because nothing else could answer "why was my key
// * refused". Every authentication failure returns a byte-identical 401 on
// * purpose — malformed, unknown, revoked and expired are indistinguishable to
// * an attacker — which also makes them indistinguishable to the legitimate
// * owner. /me is the other side of that trade: authenticate successfully and
// * you are told exactly what you hold and when it dies.
// *
// * PULSE-92 (§3): one extra query now that Pulse holds `organizations`
// * itself — additive, nullable when the row has not been copied/written yet
// * (see GetOrganizationsByIDs' own doc on why a missing key is not an error).
func APIKeyMeHandler(db PublicOrgNameReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		key, ok := APIKeyFromContext(c)
		if !ok {
			unauthorized(c)
			return
		}

		var name *string
		if orgs, err := db.GetOrganizationsByIDs(c.Request.Context(), []string{key.OrganizationID}); err != nil {
			slog.Error("public api me: read team name failed", "org_id", key.OrganizationID, "error", err)
		} else if row, ok := orgs[key.OrganizationID]; ok {
			name = &row.Name
		}

		c.JSON(http.StatusOK, publicv1.MeEnvelope{
			Data: publicv1.Me{
				Organization: publicv1.Organization{
					ID:   key.OrganizationID,
					Name: name,
				},
				Key: publicv1.Key{
					Name:          key.Name,
					Last4:         key.KeyLast4,
					ExpiresAt:     key.ExpiresAt,
					ScopeAllSites: key.ScopeAllSites,
					SiteIDs:       key.SiteIDs,
					// * The value as of the PREVIOUS request. The auth
					// * middleware writes last_used_at asynchronously after
					// * loading the record, so calling /me twice in a row shows
					// * the first call's timestamp on the second. That is
					// * correct — reporting "just now" for the request you are
					// * currently making tells the operator nothing about
					// * whether anyone else is using the key.
					LastUsedAt: key.LastUsedAt,
				},
			},
		})
	}
}

// * APIKeyListSitesHandler lists the sites this key may read.
// *
// * Until this existed a site id could only be obtained by copying it out of a
// * dashboard URL, while every other endpoint on the surface is /sites/{id}/… —
// * an API whose first step was "open a browser".
// *
// * Authorization is the intersection of two independent conditions, and both
// * are needed. Listing by the key's organization keeps another tenant's sites
// * out even if their ids somehow appear on the key; filtering by CanReadSite
// * keeps a per-site key from seeing its own organization's other sites. Either
// * one alone is a scope that silently does not hold.
// *
// * Note what is NOT used: verifySiteAccess. It authorizes on organizationID
// * and falls through to is_public, so routing a key through it would make
// * per-site scoping a no-op with a 200 and nothing to detect.
func APIKeyListSitesHandler(db PublicSiteLister) gin.HandlerFunc {
	return func(c *gin.Context) {
		key, ok := APIKeyFromContext(c)
		if !ok {
			unauthorized(c)
			return
		}

		sites, err := db.ListSitesByOrganizationID(c.Request.Context(), key.OrganizationID)
		if err != nil {
			slog.Error("public api: list sites failed", "error", err, "organization_id", key.OrganizationID)
			publicV1ServerError(c, "site_list_failed", "Failed to load sites")
			return
		}

		// * Always a slice, never nil: an organization with no readable sites
		// * must serialize as [] so a client can range over it unguarded.
		out := make([]publicv1.Site, 0, len(sites))
		for _, s := range sites {
			if s == nil || !key.CanReadSite(s.ID) {
				continue
			}
			out = append(out, publicv1.Site{
				ID:     s.ID,
				Slug:   s.Slug,
				Domain: s.Domain,
				Name:   s.Name,
				// * The timezone a query will actually resolve in, which is
				// * UTC when the site has none set. Publishing the stored
				// * empty string would describe our storage rather than our
				// * behaviour, and is not a value a client can use.
				Timezone:    EffectiveSiteTimezone(s),
				LastEventAt: s.LastEventAt,
				CreatedAt:   s.CreatedAt,
			})
		}

		c.JSON(http.StatusOK, publicv1.SitesEnvelope{Data: out})
	}
}
