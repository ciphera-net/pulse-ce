package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// * Expiry choices offered at creation. There is deliberately no "never" — a
// * credential with no end date is one nobody ever revisits, and the cheapest
// * containment for a leak nobody noticed is that the key stops working.
var allowedKeyExpiryDays = map[int]bool{30: true, 90: true, 365: true}

const maxAPIKeyNameLen = 64

// * CreateAPIKeyRequest is the body for minting a key.
type CreateAPIKeyRequest struct {
	Name string `json:"name" binding:"required"`
	// * RoleID is OPTIONAL since R3 (a key has no role: it reads the stats of the
	// * sites it is given). Left out, empty or null, the key gets the fixed read
	// * scope (apiKeyReadRoleSlug below). Sent, it is honoured exactly as before:
	// * a role of this team that carries no owner-only permission.
	// *
	// * It is still never inherited from whoever clicked the button: the read
	// * scope is the same fixed role for every key, whatever its creator holds.
	RoleID        string   `json:"role_id"`
	ExpiresInDays int      `json:"expires_in_days" binding:"required"`
	ScopeAllSites bool     `json:"scope_all_sites"`
	SiteIDs       []string `json:"site_ids"`
}

// * apiKeyReadRoleSlug is the built-in role a key minted without a role_id
// * carries: the team's own `member` row (analytics.export, billing.view).
// *
// * 🔑 A STORED ROLE, NOT A NEW MECHANISM. api_keys.role_id is NOT NULL with a
// * RESTRICT foreign key (migration 112), and both key surfaces resolve the key
// * through it, so pointing a role-less key at the team's built-in member row
// * needs no migration and no nullable column, the key list keeps its shape, and
// * every key already minted is untouched.
// *
// * What the role grants on the key surfaces today: nothing beyond the read
// * every key has. Neither /api/public/v1 nor /mcp mounts a permission check;
// * a key reads, and exports, exactly the sites in its scope whatever its role
// * (apikey_middleware.go sets roleID only so RequirePermission's Path 1 is the
// * one path a key could ever take). Member is the role whose permissions match
// * that read: export, and nothing that manages anything.
const apiKeyReadRoleSlug = "member"

// * The two refusals resolveAPIKeyRole answers 400 with; any other error it
// * returns is a server failure.
var (
	errAPIKeyRoleNotHere   = errors.New("role_id is not one of the roles here")
	errAPIKeyRoleOwnerOnly = errors.New("this role carries owner-only permissions and cannot be attached to an API key")
)

// * apiKeyRoleStore is the two role reads resolveAPIKeyRole makes.
// * *database.Client satisfies it.
type apiKeyRoleStore interface {
	GetOrganizationRoleForOrg(ctx context.Context, orgID, roleID string) (*permissions.RoleRecord, error)
	GetOrganizationRoleBySlug(ctx context.Context, orgID, slug string) (*permissions.RoleRecord, error)
}

// * resolveAPIKeyRole decides the role a new key carries: the requested role
// * when there is one (it must belong to THIS team, or a caller could name
// * another tenant's role and mint a key carrying its permissions), else the
// * team's built-in read role. Either way the owner-only fuse applies.
// *
// * A team without its built-in member row is a broken team (every team is
// * seeded owner, admin and member at creation), so a role-less request there is
// * a server failure, logged by the caller, never a key with some other role.
func resolveAPIKeyRole(ctx context.Context, db apiKeyRoleStore, orgID, requested string) (*permissions.RoleRecord, error) {
	var role *permissions.RoleRecord
	if requested != "" {
		r, err := db.GetOrganizationRoleForOrg(ctx, orgID, requested)
		if err != nil || r == nil {
			return nil, errAPIKeyRoleNotHere
		}
		role = r
	} else {
		r, err := db.GetOrganizationRoleBySlug(ctx, orgID, apiKeyReadRoleSlug)
		if err != nil {
			return nil, fmt.Errorf("read the %s role: %w", apiKeyReadRoleSlug, err)
		}
		if r == nil || !r.IsBuiltin || r.SiteScoped {
			return nil, fmt.Errorf("the %s role is missing or not the built-in", apiKeyReadRoleSlug)
		}
		role = r
	}

	// * A key must never carry owner-only authority. roles.manage is the one
	// * such permission left — org.delete was deleted in batch 4 because no
	// * server path ever checked it (organization deletion is enforced by
	// * ciphera-id over the internal channel). A long-lived credential in
	// * someone's CI has no business holding owner authority. Checked on the read
	// * role too, so the fuse holds whichever way the role was chosen.
	for _, p := range role.Permissions {
		if permissions.OwnerOnlyPermissions[permissions.Permission(p)] {
			return nil, errAPIKeyRoleOwnerOnly
		}
	}
	return role, nil
}

// * APIKeyResponse is the safe representation of a key. It never carries the token.
type APIKeyResponse struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	KeyPrefix     string     `json:"key_prefix"`
	KeyLast4      string     `json:"key_last4"`
	RoleID        string     `json:"role_id"`
	ScopeAllSites bool       `json:"scope_all_sites"`
	SiteIDs       []string   `json:"site_ids"`
	ExpiresAt     time.Time  `json:"expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	RevokedAt     *time.Time `json:"revoked_at"`
	CreatedAt     time.Time  `json:"created_at"`
}

func toAPIKeyResponse(k *database.APIKey) APIKeyResponse {
	return APIKeyResponse{
		ID: k.ID, Name: k.Name, KeyPrefix: k.KeyPrefix, KeyLast4: k.KeyLast4,
		RoleID: k.RoleID, ScopeAllSites: k.ScopeAllSites, SiteIDs: k.SiteIDs,
		ExpiresAt: k.ExpiresAt, LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt,
		CreatedAt: k.CreatedAt,
	}
}

// * ListAPIKeysHandler returns the organization's keys, including revoked ones —
// * a revoked key is part of the org's security history.
func ListAPIKeysHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := requireOrgID(c)
		if !ok {
			return
		}

		keys, err := db.ListAPIKeys(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to list api keys", "error", err, "organization_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list API keys"})
			return
		}

		out := make([]APIKeyResponse, 0, len(keys))
		for _, k := range keys {
			out = append(out, toAPIKeyResponse(k))
		}
		c.JSON(http.StatusOK, gin.H{"api_keys": out})
	}
}

// * CreateAPIKeyHandler mints a key and returns the token EXACTLY ONCE.
func CreateAPIKeyHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := requireOrgID(c)
		if !ok {
			return
		}
		userIDVal, _ := c.Get("userID")
		userID, _ := userIDVal.(string)
		if userID == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		var req CreateAPIKeyRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "name and expires_in_days are required")
			return
		}
		if len(req.Name) > maxAPIKeyNameLen {
			BadRequest(c, "name must be at most 64 characters")
			return
		}
		if !allowedKeyExpiryDays[req.ExpiresInDays] {
			BadRequest(c, "expires_in_days must be one of 30, 90 or 365")
			return
		}
		// * role_id is optional (R3); one that is sent must still be a UUID.
		if req.RoleID != "" {
			if _, err := uuid.Parse(req.RoleID); err != nil {
				BadRequest(c, "role_id must be a UUID")
				return
			}
		}

		// * Scope must be coherent before it reaches the CHECK constraint, so the
		// * caller gets an explanation rather than a database error.
		if req.ScopeAllSites && len(req.SiteIDs) > 0 {
			BadRequest(c, "an org-wide key cannot also name specific sites")
			return
		}
		if !req.ScopeAllSites && len(req.SiteIDs) == 0 {
			BadRequest(c, "name at least one site, or set scope_all_sites")
			return
		}
		for _, id := range req.SiteIDs {
			if _, err := uuid.Parse(id); err != nil {
				BadRequest(c, "site_ids must be UUIDs")
				return
			}
		}

		ctx := c.Request.Context()

		// * The requested role (it must belong to THIS team), or the fixed read
		// * role when none was named; the owner-only fuse applies to both. See
		// * resolveAPIKeyRole.
		role, err := resolveAPIKeyRole(ctx, db, orgID, req.RoleID)
		switch {
		case errors.Is(err, errAPIKeyRoleNotHere), errors.Is(err, errAPIKeyRoleOwnerOnly):
			BadRequest(c, err.Error())
			return
		case err != nil:
			slog.Error("failed to resolve the role for a new api key", "error", err, "organization_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create API key"})
			return
		}

		// * Every named site must belong to this organization too — the key stores
		// * site IDs directly, and verifyAPIKeySiteAccess trusts that list.
		for _, id := range req.SiteIDs {
			site, err := db.GetSiteByID(ctx, id)
			if err != nil || site == nil || site.OrganizationID == nil || *site.OrganizationID != orgID {
				BadRequest(c, "site_ids must all be sites here")
				return
			}
		}

		planID := "free"
		if billing, err := db.GetOrganizationBilling(ctx, orgID); err == nil && billing != nil && billing.PlanID != "" {
			planID = billing.PlanID
		}
		maxKeys := plans.MaxAPIKeys(planID)
		active, err := db.CountActiveAPIKeys(ctx, orgID)
		if err != nil {
			slog.Error("failed to count active api keys", "error", err, "organization_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create API key"})
			return
		}
		// * Keys only: connected assistants have their own per-person bound
		// * (plans.MaxMCPConnectionsPerMember, PULSE-52), so a key never waits
		// * on an assistant and an assistant never on a key.
		if active >= maxKeys {
			c.JSON(http.StatusForbidden, gin.H{"error": "API_KEY_LIMIT_REACHED",
				"message": "This plan allows " + itoa(maxKeys) + " active API keys. Revoke one, or upgrade for more."})
			return
		}

		token, hash, last4, err := apikey.Generate(apikey.PrefixLive)
		if err != nil {
			slog.Error("failed to generate api key", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create API key"})
			return
		}

		siteIDs := req.SiteIDs
		if siteIDs == nil {
			siteIDs = []string{}
		}

		created, err := db.CreateAPIKey(ctx, &database.APIKey{
			OrganizationID:  orgID,
			CreatedByUserID: userID,
			Name:            req.Name,
			KeyPrefix:       apikey.PrefixLive,
			KeyLast4:        last4,
			RoleID:          role.ID,
			ScopeAllSites:   req.ScopeAllSites,
			SiteIDs:         siteIDs,
			ExpiresAt:       time.Now().AddDate(0, 0, req.ExpiresInDays),
		}, hash)
		if err != nil {
			slog.Error("failed to create api key", "error", err, "organization_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create API key"})
			return
		}

		// * Announce it. `security_api_key_created` has been in the registry since
		// * the beginning with NO producer anywhere in five repositories, so a
		// * workspace credential was being minted with no trace outside this
		// * handler's own response — the one outcome the 14-09-2026 audit called
		// * indefensible (an internal note
		// * §6, question 3; decision 15-09-2026: wire it).
		// *
		// * 🔴 BEST-EFFORT, AND DELIBERATELY AFTER THE WRITE. The key exists; a
		// * notification failure must not fail the request or lose the token,
		// * which is readable exactly once and unrecoverable. The alternative —
		// * produce first — would announce a key that was never created.
		// *
		// * Fanned out to the whole workspace, like the install watchers (ruling
		// * 14-09-2026): a credential minted against the organisation is an
		// * organisation fact, and it is the members who did NOT mint it who most
		// * need to see it.
		announceAPIKeyCreated(c, db, orgID, created)

		// * The only time the token exists in a readable form. It is not stored and
		// * cannot be recovered — the UI must make that clear at this moment.
		c.JSON(http.StatusCreated, gin.H{
			"api_key": toAPIKeyResponse(created),
			"token":   token,
			"warning": "Copy this token now. It cannot be shown again.",
		})
	}
}

// * RevokeAPIKeyHandler revokes a key. Scoped by organization, so a key id from
// * another tenant cannot be revoked even if its UUID is known.
func RevokeAPIKeyHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := requireOrgID(c)
		if !ok {
			return
		}
		keyID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		if err := db.RevokeAPIKey(c.Request.Context(), orgID, keyID); err != nil {
			if err == database.ErrAPIKeyNotFound {
				c.JSON(http.StatusNotFound, gin.H{"error": "API key not found"})
				return
			}
			slog.Error("failed to revoke api key", "error", err, "organization_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to revoke API key"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"revoked": true})
	}
}

func requireOrgID(c *gin.Context) (string, bool) {
	orgIDVal, exists := c.Get("organizationID")
	orgID, _ := orgIDVal.(string)
	if !exists || orgID == "" {
		respondOrgRequired(c)
		return "", false
	}
	return orgID, true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// * announceAPIKeyCreated produces `security_api_key_created`.
// *
// * ══════════════════════════════════════════════════════════════════════════
// * 🔴 THE PAYLOAD CARRIES A HASH OF THE NAME, NEVER THE NAME.
// * ══════════════════════════════════════════════════════════════════════════
// * Iris's pulse.security_api_key_created.v1 declares `name_hash` and says why:
// * "deliberately never the name itself, so the key's label cannot leak through
// * the notification". A key is routinely named after what it is for —
// * "acme-corp prod export", "bens laptop" — and a notification travels further
// * than the settings page it was minted on: into an email, through a mail
// * provider, into whatever inbox a member reads it in. The hash is enough to
// * correlate two events about the same key and tells a reader nothing else.
// *
// * ⚠️ Neither renderer reads either field today; both render static copy,
// * because nothing in the payload CAN name the key. That is the design, not an
// * omission, and it is why the schema's `required` list is empty.
// *
// * Errors are logged and swallowed: the caller already holds a token that
// * cannot be reissued, and failing the request after the key exists would be
// * strictly worse than a missing card.
func announceAPIKeyCreated(c *gin.Context, db *database.Client, orgID string, created *database.APIKey) {
	sum := sha256.Sum256([]byte(created.Name))
	payload, err := json.Marshal(notifications.SecurityAPIKeyCreatedPayload{
		KeyID:    created.ID,
		NameHash: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		slog.Error("failed to marshal api key notification payload", "error", err, "key_id", created.ID)
		return
	}
	linkURL := "/settings/organization/api-keys"
	linkLabel := "view_api_keys"
	// * DedupKey is the key's own id: this event happens exactly once per key,
	// * and a retry of the same creation must not mint a second card. Not a
	// * blank DedupKey — that mints a fresh UUID per call, which is the
	// * pagespeed producer's shape and the reason it spams.
	dedup := "api_key_created:" + created.ID
	if _, _, err := db.CreateAndFanoutEvent(c.Request.Context(), orgID,
		notifications.SecurityAPIKeyCreated, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedup}); err != nil {
		slog.Error("failed to announce api key creation", "error", err, "key_id", created.ID, "organization_id", orgID)
	}
}
