package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/ciphera/pulse-backend/internal/database"
)

// * Principal is a MACHINE credential that may read some of one organization's
// * sites: an API key today, an MCP OAuth grant from M3 (MCP design §4.3).
// *
// * It is deliberately NOT a user and carries no session identity. Every
// * consumer reaches it through this interface — never through the session
// * context keys (userID, organizationID, organizationRole) — for the reasons
// * the API-key context-key block spells out: those keys would route a machine
// * credential into EnsureMembership's INSERT, RequirePermission's owner-slug
// * grant, and verifySiteAccess's org-wide/is_public fall-through.
type Principal interface {
	// OrganizationID is the one organization this credential can read.
	OrganizationID() string
	// CanReadSite reports whether the credential's own scope names the site.
	// It does not load the site; ResolvePrincipalSite does that and also
	// re-checks the site still belongs to the organization.
	CanReadSite(siteID string) bool
	// Kind labels metrics and usage: PrincipalAPIKey or PrincipalMCPGrant.
	Kind() string
	// ID is the credential's own identifier (api_keys.id or mcp_grants.id).
	ID() string
	// ExpiresAt is when the credential stops being accepted.
	ExpiresAt() time.Time
}

const (
	PrincipalAPIKey   = "api_key"
	PrincipalMCPGrant = "mcp_grant"
)

// * apiKeyPrincipal adapts a key to Principal. A wrapper rather than methods on
// * database.APIKey because the struct already has an OrganizationID FIELD, and
// * because the database package must not grow knowledge of the API's
// * authorization model.
type apiKeyPrincipal struct{ key *database.APIKey }

// * APIKeyPrincipal wraps a loaded, live key.
func APIKeyPrincipal(k *database.APIKey) Principal { return apiKeyPrincipal{key: k} }

func (p apiKeyPrincipal) OrganizationID() string         { return p.key.OrganizationID }
func (p apiKeyPrincipal) CanReadSite(siteID string) bool { return p.key.CanReadSite(siteID) }
func (p apiKeyPrincipal) Kind() string                   { return PrincipalAPIKey }
func (p apiKeyPrincipal) ID() string                     { return p.key.ID }
func (p apiKeyPrincipal) ExpiresAt() time.Time           { return p.key.ExpiresAt }

// * APIKey exposes the underlying key to the few places that genuinely need
// * the key record (the /me handler, usage attribution).
func (p apiKeyPrincipal) APIKey() *database.APIKey { return p.key }

// * PublicError is a public-API refusal, independent of the transport. REST
// * writes it as the {"error":{…}} envelope; an MCP tool returns it as a tool
// * error carrying the same type/code/message, so a client that already parses
// * Pulse API errors needs no second parser.
type PublicError struct {
	Status  int
	Type    string
	Code    string
	Message string
}

func (e *PublicError) Error() string { return e.Code + ": " + e.Message }

func badRequest(code, message string) *PublicError {
	return &PublicError{Status: http.StatusBadRequest, Type: publicv1.ErrorTypeInvalidRequest, Code: code, Message: message}
}

// * errSiteNotFound is the ONE answer to "not in scope", "does not exist" and
// * "moved to another organization": a distinct answer for any of them would
// * confirm a site exists to a caller who cannot read it.
var errSiteNotFound = &PublicError{
	Status: http.StatusNotFound, Type: publicv1.ErrorTypeNotFound, Code: "site_not_found",
	Message: "No such site, or this credential is not scoped to it",
}

// * ResolvePrincipalSite loads a site the principal may read, or refuses. The
// * transport-independent core of verifyAPIKeySiteAccess.
func ResolvePrincipalSite(ctx context.Context, db SiteAccessStore, p Principal, siteID string) (*database.Site, *PublicError) {
	if !p.CanReadSite(siteID) {
		return nil, errSiteNotFound
	}
	site, err := db.GetSiteByID(ctx, siteID)
	if err != nil {
		slog.Error("principal site lookup failed", "error", err, "site_id", siteID, "principal", p.Kind())
		return nil, &PublicError{Status: http.StatusInternalServerError, Type: publicv1.ErrorTypeServerError,
			Code: "site_lookup_failed", Message: "Failed to load site"}
	}
	// * A soft-deleted site is gone for every machine credential, as it is in
	// * /sites (threat model T17, D-TM9, PULSE-48): GetSiteByID does not filter
	// * deleted_at, so without this a key or connection naming the site kept
	// * reading it for the whole 7-day restore window.
	if site == nil || site.DeletedAt != nil {
		return nil, errSiteNotFound
	}
	// * A credential names site IDs directly, so a site that has moved
	// * organizations must stop being readable even though the id is still on it.
	if site.OrganizationID == nil || *site.OrganizationID != p.OrganizationID() {
		return nil, errSiteNotFound
	}
	return site, nil
}
