package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/eventstore"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/reprocess"
	"github.com/ciphera/pulse-backend/internal/safelog"
	"github.com/ciphera/pulse-backend/internal/sitereset"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

// * accessibleSitesForCaller resolves the caller's accessible, non-deleted site
// * set — the exact set GET /sites returns. When the caller's role is
// * site-scoped, only explicitly granted sites are included (ListAccessibleSites
// * via role_site_grants). Writes the error response and returns ok=false on any
// * failure, so callers just return. Shared by ListSitesHandler and
// * GetSitesOverviewHandler — the overview must never widen access beyond the list.
func accessibleSitesForCaller(c *gin.Context, db *database.Client) ([]*database.Site, bool) {
	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
		return nil, false
	}

	// * Check for Organization Context
	orgID, hasOrg := c.Get("organizationID")

	if !hasOrg || orgID == "" {
		respondOrgRequired(c)
		return nil, false
	}

	orgIDStr, ok := orgID.(string)
	if !ok {
		respondInvalidOrgContext(c)
		return nil, false
	}

	// * Resolve the caller's role UUID — prefer context key, fall back to DB lookup.
	roleID := ""
	if v, ok := c.Get("roleID"); ok {
		roleID, _ = v.(string)
	}
	if roleID == "" {
		if userID, ok := userIDVal.(string); ok && userID != "" {
			roleID, _ = db.GetMemberRoleID(c.Request.Context(), orgIDStr, userID)
		}
	}

	var sites []*database.Site
	var err error
	if roleID != "" {
		sites, err = db.ListAccessibleSites(c.Request.Context(), orgIDStr, roleID)
	} else {
		sites, err = db.ListSitesByOrganizationID(c.Request.Context(), orgIDStr)
	}
	if err != nil {
		slog.Error("failed to list sites", "error", err, "orgID", orgIDStr)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list sites"})
		return nil, false
	}
	return sites, true
}

// * ListSitesHandler lists all sites for the authenticated user or organization.
// * When the caller's role is site-scoped, only explicitly granted sites are returned.
func ListSitesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		sites, ok := accessibleSitesForCaller(c, db)
		if !ok {
			return
		}
		c.JSON(http.StatusOK, gin.H{"sites": sites})
	}
}

// * CreateSiteRequest represents a create site request
type CreateSiteRequest struct {
	Domain   string `json:"domain" binding:"required"`
	Name     string `json:"name" binding:"required"`
	Timezone string `json:"timezone"`
}

// * PublicSiteResponse is the sanitized site payload returned by the public endpoint.
// * Ownership fields (user_id, organization_id) are intentionally omitted to prevent
// * PII / internal-ID disclosure to unauthenticated callers (F-10).
type PublicSiteResponse struct {
	ID                      string    `json:"id"`
	Domain                  string    `json:"domain"`
	Name                    string    `json:"name"`
	Slug                    string    `json:"slug"`
	Timezone                string    `json:"timezone"`
	IsPublic                bool      `json:"is_public"`
	HasPassword             bool      `json:"has_password"`
	ExcludedPaths           []string  `json:"excluded_paths"`
	CollectPagePaths        bool      `json:"collect_page_paths"`
	CollectReferrers        bool      `json:"collect_referrers"`
	CollectDeviceInfo       bool      `json:"collect_device_info"`
	CollectGeoData          string    `json:"collect_geo_data"`
	CollectScreenResolution bool      `json:"collect_screen_resolution"`
	CollectAudienceData     bool      `json:"collect_audience_data"`
	FilterBots              bool      `json:"filter_bots"`
	HideUnknownLocations    bool      `json:"hide_unknown_locations"`
	ShowReferrerDomains     bool      `json:"show_referrer_domains"`
	DataRetentionMonths     int       `json:"data_retention_months"`
	CreatedAt               time.Time `json:"created_at"`
	UpdatedAt               time.Time `json:"updated_at"`
}

// * NewPublicSiteResponse maps a site record onto the sanitized public payload.
// * This is the ONLY way a site should reach an unauthenticated caller: serializing
// * database.Site directly exposes user_id and organization_id (F-10), plus internal
// * configuration (page rules, allowed query params, install status) that no viewer
// * of a shared dashboard has any reason to see.
// * Returns nil for a nil site so callers can pass through a missing record unchanged.
func NewPublicSiteResponse(site *database.Site) *PublicSiteResponse {
	if site == nil {
		return nil
	}
	return &PublicSiteResponse{
		ID:                      site.ID,
		Domain:                  site.Domain,
		Name:                    site.Name,
		Slug:                    site.Slug,
		Timezone:                site.Timezone,
		IsPublic:                site.IsPublic,
		HasPassword:             site.HasPassword,
		ExcludedPaths:           site.ExcludedPaths,
		CollectPagePaths:        site.CollectPagePaths,
		CollectReferrers:        site.CollectReferrers,
		CollectDeviceInfo:       site.CollectDeviceInfo,
		CollectGeoData:          site.CollectGeoData,
		CollectScreenResolution: site.CollectScreenResolution,
		CollectAudienceData:     site.CollectAudienceData,
		FilterBots:              site.FilterBots,
		HideUnknownLocations:    site.HideUnknownLocations,
		ShowReferrerDomains:     site.ShowReferrerDomains,
		DataRetentionMonths:     site.DataRetentionMonths,
		CreatedAt:               site.CreatedAt,
		UpdatedAt:               site.UpdatedAt,
	}
}

// * CreateSiteHandler creates a new site, and asks for its first picture at once (pictures; nil asks for none, and
// * the capture sweep draws it at its next round). The work is createSite's, which the WordPress plugin's approval
// * (wordpress_connect_session.go) calls too; this handler reads the request and writes createSite's answer.
func CreateSiteHandler(db *database.Client, pictures *SitePictureTrigger) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		// * Enforce Organization Context for new sites
		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}
		orgIDStr, orgOK := orgID.(string)
		if !orgOK || orgIDStr == "" {
			respondInvalidOrgContext(c)
			return
		}

		var req CreateSiteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		userIDStr, userOK := userID.(string)
		site, refusal := createSite(c.Request.Context(), db, pictures, newSite{
			orgID: orgIDStr, userID: userIDStr, badUserContext: !userOK,
			domain: req.Domain, name: req.Name, timezone: req.Timezone,
		})
		if refusal != nil {
			refusal.writeAnswer(c)
			return
		}
		c.JSON(http.StatusCreated, site)
	}
}

// newSite is one site for createSite to make for a team.
type newSite struct {
	orgID, userID string
	// badUserContext: POST /sites only, the request context's user id was not a string (unreachable behind
	// AuthMiddleware). It is answered where the handler has always answered it, after the address and the limit.
	badUserContext bool
	// domain is the address as a person typed or pasted it (POST /sites), or the host a connect request parked, which
	// is already in the registered form and reads as itself.
	domain, name, timezone string
	// lenientTimezone: a zone this server cannot resolve becomes the default instead of refusing the site. The
	// WordPress approval sends the browser's zone and never fails on it (design §2.4); POST /sites refuses as before.
	lenientTimezone bool
	// via names the door in the site_created audit row ("wordpress"); "" writes today's fields only.
	via string
}

// siteRefusal is why createSite made no site, written as POST /sites has always written it.
type siteRefusal struct {
	// kind is what the refusal means to a caller that words its own answer: "invalid", "not_public",
	// "pending_deletion", "taken", "limit" or "error" (something on our side failed).
	kind string
	// badRequest, when set, is a 400 written through BadRequest, whose shape follows the caller's auth mode.
	badRequest string
	status     int
	body       gin.H
}

func (r *siteRefusal) writeAnswer(c *gin.Context) {
	if r.badRequest != "" {
		BadRequest(c, r.badRequest)
		return
	}
	c.JSON(r.status, r.body)
}

func refuseSite(kind string, status int, body gin.H) (*database.Site, *siteRefusal) {
	return nil, &siteRefusal{kind: kind, status: status, body: body}
}

func refuseSiteRequest(kind, message string) (*database.Site, *siteRefusal) {
	return nil, &siteRefusal{kind: kind, badRequest: message}
}

// createSite makes a site for a team: the one way a site is added, for POST /sites and for the WordPress plugin's
// approval (B2 of an internal note). It reads the address by the one
// definition every door shares, asks who holds it, checks the team's site limit, settles the timezone, creates the
// site, stamps the team's onboarding, writes the site_created audit row and asks for the site's first picture.
//
// 🔴 No log line here names the address (the security review's S11): a failed approval would otherwise log the
// WordPress host. The audit row names it, as it always has; that log is the team's own.
func createSite(ctx context.Context, db *database.Client, pictures *SitePictureTrigger, n newSite) (*database.Site, *siteRefusal) {
	// * What a person types or pastes ("https://www.example.com/shop"): bounded as the look-up bounds it.
	if msg := MaxLength(n.domain, sitescan.MaxInputLength, "domain"); msg != "" {
		return refuseSiteRequest("invalid", msg)
	}
	if msg := MaxLength(n.name, MaxSiteNameLen, "name"); msg != "" {
		return refuseSiteRequest("invalid", msg)
	}

	// * The address as Pulse registers it, by the one definition every door shares (sitescan.SiteHost): what
	// * a person typed or pasted, without a scheme, a path, a port or a leading "www.", lower-cased, with an
	// * internationalised name (müller.de, café.fr) in its punycode (xn--) form. That form is what a browser
	// * sends as location.hostname, so it is what ingest resolves against.
	// *
	// * It is also a security control: the address is written into the copy-paste install snippet, so a
	// * value with a quote or an angle bracket could put attributes (an attacker's src) into a teammate's
	// * snippet. SiteHost returns only a to z, 0 to 9, hyphens and dots.
	raw := strings.TrimSpace(n.domain)
	if raw == "" {
		return refuseSiteRequest("invalid", "Domain is required")
	}
	domain, err := sitescan.SiteHost(raw)
	if errors.Is(err, sitescan.ErrNotPublic) {
		// * A name that never reaches the public internet (localhost, .local, .internal, the cluster's
		// * own): no site, and no address for anything that later opens a site's home page (F-04).
		return refuseSiteRequest("not_public", "Domain must be a publicly reachable hostname")
	}
	if err != nil {
		// * One stable sentence: the reason is never echoed (it can hold the raw input).
		return refuseSite("invalid", http.StatusBadRequest, gin.H{
			"error": "That does not look like a valid domain. Enter the site you want to track, like example.com.",
			"code":  "DOMAIN_INVALID",
		})
	}

	// * Who holds the address. An address and its "www." twin are one address (ingest reads them so when
	// * only one of the two is registered), so a site at either refuses the other. A site that waits to be
	// * deleted still holds its address (the unique constraint does).
	holder, _, err := db.SiteAddressHolder(ctx, domain, n.orgID, "")
	if err != nil {
		slog.Error("failed to check domain", "error", err)
		return refuseSite("error", http.StatusInternalServerError, gin.H{"error": "Failed to check domain"})
	}
	switch holder {
	case database.AddressPendingYours:
		// * The caller's OWN site that waits to be deleted is actionable: it is in their deleted-sites
		// * list, and they can restore it or delete it for good.
		return refuseSite("pending_deletion", http.StatusConflict, gin.H{
			"error": "This domain is pending deletion. Restore the existing site or permanently delete it first.",
			"code":  "DOMAIN_PENDING_DELETION",
		})
	case database.AddressYours, database.AddressTaken:
		// * Another team's site, live or waiting to be deleted, reads exactly as a live one: the address
		// * is unavailable, and whose it is never leaks.
		return refuseSite("taken", http.StatusConflict, gin.H{
			"error": "That domain is already being tracked by a Pulse site.",
			"code":  "DOMAIN_TAKEN",
		})
	}

	// * Check plan limits (org identity from JWT; billing from Pulse; no row = free tier).
	// *
	// * readSiteLimit is the single source of truth for site caps: the plan's (plans.SiteLimit), or an
	// * accepted offer's own while the subscription created at it runs (ruling D12). 0 means no cap (legacy
	// * Stripe "price_…" ids). The dashboard reads the same number from the subscription answer (site_limit),
	// * and the app's look-up reads this same function before the person presses "Add site". This closes the
	// * gap where pioneer showed "3/3" in the UI but was uncapped server-side.
	limit, err := readSiteLimit(ctx, db, n.orgID)
	if err != nil {
		slog.Error("failed to check plan limits", "error", err, "orgID", n.orgID)
		return refuseSite("error", http.StatusInternalServerError, gin.H{"error": "Failed to check plan limits"})
	}
	if limit.Reached {
		return refuseSite("limit", http.StatusForbidden, gin.H{
			"error": siteLimitRefusal(limit.PlanID, limit.Limit, limit.Agreed),
			"code":  "PLAN_LIMIT_EXCEEDED",
		})
	}

	if n.badUserContext {
		return refuseSite("error", http.StatusInternalServerError, gin.H{"error": "Invalid user context"})
	}

	// * Validate and normalise the optional timezone supplied by the client.
	// * An omitted timezone becomes an explicit default rather than "": the
	// * empty string is a sentinel every consumer has to remember to translate,
	// * and forgetting is what silently re-bucketed 98 days of daily_stats (see
	// * UpdateSiteRequest.Timezone).
	timezone := n.timezone
	if timezone != "" {
		// 🔴 `time.LoadLocation` ALONE IS NOT THE TEST, AND THIS IS THE LINE THAT PROVED IT.
		// Go's tzdata carries link names Postgres does not have: a site was created
		// with `Asia/Saigon`, which passes here and is absent from this server's
		// `pg_timezone_names`. Thirty-eight queries bucket by `AT TIME ZONE <site tz>`, so that
		// site's first event would have turned a stored string into a query error.
		//
		// 🔑 NORMALISE, THEN VALIDATE — and store what came back, never the zone as sent.
		// Browsers send the LINK name and cannot be made to send the canonical one
		// (Chrome returns `Asia/Calcutta` even when the OS zone is `Asia/Kolkata`), so
		// rejecting the alias refused every Chrome user in India at site creation.
		canonical, ok, err := db.CanonicalTimezone(ctx, timezone)
		switch {
		case err != nil:
			slog.Error("failed to validate timezone", "error", err, "timezone", timezone)
			return refuseSite("error", http.StatusInternalServerError, gin.H{"error": "Failed to create site"})
		case ok:
			timezone = canonical
		case n.lenientTimezone:
			timezone = defaultSiteTimezone
		default:
			return refuseSiteRequest("invalid", fmt.Sprintf("Invalid timezone %q: must be an IANA timezone name this server can resolve.", timezone))
		}
	} else {
		timezone = defaultSiteTimezone
	}

	// * Create site with Organization ID (already validated as orgID above)
	orgIDPtr := &n.orgID
	site, err := db.CreateSite(ctx, n.userID, orgIDPtr, domain, n.name, timezone)
	if err != nil {
		slog.Error("failed to create site", "error", err, "orgID", n.orgID)
		return refuseSite("error", http.StatusInternalServerError, gin.H{"error": "Failed to create site"})
	}

	var actorEmail *string
	// * Use site.OrganizationID (dereferenced) which is guaranteed to be set for org sites
	// * Fallback to request orgID if site.OrganizationID is somehow nil (should not happen given logic above)
	auditOrgID := n.orgID
	if site.OrganizationID != nil {
		auditOrgID = *site.OrganizationID
	}
	// PULSE-84 phase 1 (design §7): stamp this team's onboarding the
	// moment its first site exists — the same rule ciphera-id has
	// applied since 11-09-2026, replicated here because Pulse now keeps
	// its own copy of the team record too. Best effort: a failure here
	// must never fail site creation, and a miss (no organizations row
	// yet — the poller runs every 60s) is a silent no-op, same as the
	// poller's own backfill for this column.
	if err := db.CompleteOrganizationOnboarding(ctx, auditOrgID); err != nil {
		slog.Warn("stamp team onboarding failed", "error", err, "orgID", auditOrgID)
	}

	var actorIDPtr *string
	if n.userID != "" {
		actorID := n.userID
		actorIDPtr = &actorID
	}
	payload := map[string]string{"domain": domain, "name": n.name, "site_id": site.ID}
	if n.via != "" {
		payload["via"] = n.via
	}
	if err := db.InsertAuditLog(ctx, auditOrgID, actorIDPtr, actorEmail, "site_created", "site", payload); err != nil {
		slog.Error("audit log write failed", "error", err, "action", "site_created", "orgID", auditOrgID)
	}

	// No site_added notification (retired 20-10-2026). It told the person
	// who had just added a site that they had added one, and once Pulse's
	// notifications became email-only it would have been an email saying
	// so. The audit log row above is the record.

	// * The site's first picture, for the setup screen that opens next: asked for now, drawn apart from this
	// * request, never failing it.
	pictures.AskPicture(ctx, auditOrgID, site, site.Domain)
	return site, nil
}

// * GetSiteHandler gets a site by ID
func GetSiteHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}

		// * Verify ownership
		orgID, hasOrg := c.Get("organizationID")

		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		// * Organization Context: Check if site belongs to Org
		orgIDStr, ok := orgID.(string)
		if !ok || site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		c.JSON(http.StatusOK, site)
	}
}

// * GetSiteTeamHandler answers "which team is this site in" (PULSE-87). It exists
// * for the cross-org state ciphera-net/pulse#801 shipped: opening a site that
// * belongs to another of the caller's teams 403s every per-site read today, and
// * the chosen recovery ("This site is in <Team>" + [Switch to <Team>])
// * needs the team id to build that switch link. Names are NOT here — they live
// * in Ciphera ID, not pulse.
// *
// * 🔴 IT MUST NOT TELL A NON-MEMBER ANYTHING GetSiteHandler's 403 DOESN'T
// * ALREADY. The response for "site doesn't exist" and for "you have no access"
// * are BYTE-IDENTICAL to GetSiteHandler's — see TestSiteTeamLookup_* for the
// * literal byte comparison. The one new thing this endpoint reveals — the
// * organization_id of a site in a team the caller DOES belong to, just not the
// * one their session is scoped to — is exactly the fact the switch button needs
// * and nothing this session's JWT audience already forbids: the caller is
// * already a member of that org, just not through this token.
func GetSiteTeamHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site for team lookup", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}
		// * A session with no team context gets exactly what GetSiteHandler gives
		// * it, in the same place (after the 404). Review 26-09-2026: without this
		// * guard the lookup answered a second response shape to the same question
		// * (200 or "Access denied" where GetSiteHandler says ORG_REQUIRED).
		// * The shared responder GetSiteHandler calls, so the two stay identical
		// * by construction when its wording changes (PULSE-69 changed it once).
		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}
		// * A legacy org-less site (organization_id IS NULL, none in production —
		// * see verifySiteAccess) has no team to name. GetSiteHandler's own
		// * ownership check treats a nil OrganizationID as a mismatch (403), so
		// * this does too rather than inventing a third response shape.
		if site.OrganizationID == nil {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		// * The fast, common path: the site is in the session's own team.
		// * GetSiteHandler already grants this exact comparison.
		if orgIDStr, ok := orgID.(string); ok && orgIDStr == *site.OrganizationID {
			c.JSON(http.StatusOK, gin.H{"organization_id": *site.OrganizationID})
			return
		}

		// * Cross-org: only a live membership in the SITE's org (not the
		// * session's) earns the same 200 — never the team's name, never
		// * anything about the site beyond the id it was already asked about.
		userIDVal, _ := c.Get("userID")
		userID, _ := userIDVal.(string)
		if userID != "" {
			isMember, err := db.IsOrgMember(c.Request.Context(), *site.OrganizationID, userID)
			if err != nil {
				slog.Error("failed to check org membership for team lookup", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
				return
			}
			if isMember {
				c.JSON(http.StatusOK, gin.H{"organization_id": *site.OrganizationID})
				return
			}
		}

		c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
	}
}

// resolveSiteTimezone decides what a site's timezone becomes after an update.
//
// requested is the client's value: nil when the field was omitted, and a pointer
// to "" when it was sent empty. Both mean "not supplied" — see
// UpdateSiteRequest.Timezone for why an empty value is merged rather than
// rejected. existing is the site's current stored value.
//
// The invariant this exists to hold: the result is NEVER the empty string. A
// stored "" reads back as UTC everywhere, so it is invisible until the value
// later changes — at which point every frozen daily_stats row for the site is
// silently reinterpreted in a different timezone.
func resolveSiteTimezone(requested *string, existing string) string {
	if requested != nil && *requested != "" {
		return *requested
	}
	if existing != "" {
		return existing
	}
	return defaultSiteTimezone
}

// * UpdateSiteRequest represents an update site request
type UpdateSiteRequest struct {
	Name string `json:"name" binding:"required"`
	// * Timezone is a POINTER so an omitted field merges against the existing
	// * value instead of blanking it — the same guard IsPublic and ExcludedPaths
	// * already carry below.
	// *
	// * It used to be a plain string, with a comment asserting that every tab
	// * resends it and that an empty value was normalised. Both halves were false:
	// * three of the four settings tabs PUT a partial body without the timezone,
	// * and the validation below only ran when the value was non-empty. So saving
	// * an unrelated tab silently wrote timezone = ''.
	// *
	// * That is not a cosmetic defect. daily_stats rows are bucketed by whatever
	// * timezone the site had when the row was written, and nothing recomputes
	// * them. On 2026-07-12 a save blanked ciphera.net's timezone; the
	// * tz == "" -> UTC fallback engaged; and 98 days of Brussels-bucketed history
	// * silently began being read back as UTC days. 45 of them disagreed with the
	// * aggregate shown beside them. See
	// * an internal note
	// *
	// * An explicit "" is treated as omitted rather than rejected: some clients
	// * send the field empty, and 400-ing them would break saving site settings.
	// * The invariant that matters is that no write path can ever STORE "".
	Timezone *string `json:"timezone"`
	// * IsPublic is a pointer so an omitted field (any tab that PUTs a partial
	// * body without visibility controls — General, Privacy, Bot & Spam) merges
	// * against the existing value instead of resetting the dashboard to
	// * private. Same class of bug fixed for page_rules on 11-04-2026; see the
	// * SiteUpdateParams build below.
	IsPublic      *bool  `json:"is_public"`
	Password      string `json:"password"`
	ClearPassword bool   `json:"clear_password"`
	// * ExcludedPaths uses nil (omitted) → keep existing, non-nil (incl. []) →
	// * replace. encoding/json leaves an omitted array as a nil slice and an
	// * explicit `[]` as a non-nil empty slice, so the two are distinguishable.
	ExcludedPaths []string `json:"excluded_paths"`
	// * Data collection settings (privacy controls)
	CollectPagePaths        *bool   `json:"collect_page_paths"`
	CollectReferrers        *bool   `json:"collect_referrers"`
	CollectDeviceInfo       *bool   `json:"collect_device_info"`
	CollectGeoData          *string `json:"collect_geo_data"`
	CollectScreenResolution *bool   `json:"collect_screen_resolution"`
	CollectAudienceData     *bool   `json:"collect_audience_data"`
	// * Bot and noise filtering
	FilterBots *bool `json:"filter_bots"`
	// * Hide unknown/unresolved geographic locations from stats
	HideUnknownLocations *bool `json:"hide_unknown_locations"`
	// * DataRetentionMonths is ACCEPTED AND IGNORED: a site keeps its team's plan's retention, which no
	// * request sets (ruling R26, 06-11-2026; database.Site.DataRetentionMonths). The field stays
	// * because the settings page still sends it, and a value it sends must not fail the whole save.
	DataRetentionMonths *int `json:"data_retention_months"`
	// * VisitorViewsEnabled gates the visitor-grain read surface. A pointer like every
	// * other optional field: the Privacy tab is not the only tab that PUTs this body,
	// * and an omitted field must merge rather than silently switch a site's visitor
	// * views off. Flipping it writes an org_audit_log row (below).
	VisitorViewsEnabled *bool `json:"visitor_views_enabled"`
	// * respect_dnt / respect_gpc are gone (05-12-2026): every site leaves out browsers that send Do Not Track and
	// * counts those that send Global Privacy Control, with no switch. A tab loaded before that may still send them;
	// * ShouldBindJSON ignores a field this struct does not name, so such a save goes through and changes nothing.
	// * ShowReferrerDomains renders the Referrers card's host-like rows as the
	// * visitor's address instead of a brand name (PULSE-171). Display-only — no
	// * audit row — but still a pointer like every other optional field here: an
	// * omitted field (any tab that PUTs a body without it) must merge against the
	// * existing value, not silently reset it on an unrelated save.
	ShowReferrerDomains *bool `json:"show_referrer_domains"`
	// * IdentityWindowDays is retired. It once chose how long one visitor_id lasted. No visitor_id
	// * is written, whatever the value, so a stored value has no effect. The field is still
	// * accepted and validated (-1, 0, 1, 7, 30) so older clients that send it keep working.
	// * A pointer, so a tab that does not carry it merges rather than resetting the stored value.
	IdentityWindowDays *int `json:"identity_window_days"`
	// * Script feature toggles
	ScriptFeatures map[string]interface{} `json:"script_features"`
	// * Uptime monitoring toggle
	UptimeEnabled *bool `json:"uptime_enabled"`
	// * Page rules (exclude / group patterns)
	PageRules             json.RawMessage `json:"page_rules"`
	AutoGroupDynamicPaths *bool           `json:"auto_group_dynamic_paths"`
	// * Query params to keep in page paths (allowlist)
	AllowedQueryParams []string `json:"allowed_query_params"`
}

// * UpdateSiteHandler updates a site. The route runs under sites.edit; the
// * uptime_enabled field additionally requires uptime.manage (checked in-handler
// * — D9: the permission was defined and grantable but enforced nowhere).
func UpdateSiteHandler(db *database.Client, resolver *permissions.Resolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Verify ownership
		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}

		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		orgIDStr, ok := orgID.(string)
		if !ok || site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		var req UpdateSiteRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if req.UptimeEnabled != nil {
			allowed, err := HasPermissionInRequest(c, db, resolver, permissions.UptimeManage)
			if err != nil {
				slog.Error("uptime toggle permission check failed", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "PERMISSION_CHECK_FAILED"})
				return
			}
			if !allowed {
				c.JSON(http.StatusForbidden, gin.H{
					"error":    "INSUFFICIENT_PERMISSION",
					"message":  "You do not have permission to change uptime monitoring",
					"required": string(permissions.UptimeManage),
				})
				return
			}
		}
		// * quarantine.manage is the permission the frontend disables the bot-filtering
		// * toggle on, and since #527 it is the ONLY thing the permission governs: the six
		// * routes that used to carry it are retired. A gate that lives only in the UI is a
		// * suggestion, so it is enforced here too, on the same field-conditional pattern as
		// * uptime_enabled above. It fires on a CHANGE, not on presence — a settings tab that
		// * echoes the current value back is not turning bot filtering on or off.
		if req.FilterBots != nil && *req.FilterBots != site.FilterBots {
			allowed, err := HasPermissionInRequest(c, db, resolver, permissions.QuarantineManage)
			if err != nil {
				slog.Error("bot filtering toggle permission check failed", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "PERMISSION_CHECK_FAILED"})
				return
			}
			if !allowed {
				c.JSON(http.StatusForbidden, gin.H{
					"error":    "INSUFFICIENT_PERMISSION",
					"message":  "You do not have permission to change bot filtering",
					"required": string(permissions.QuarantineManage),
				})
				return
			}
		}
		if msg := MaxLength(req.Name, MaxSiteNameLen, "name"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if req.Timezone != nil {
			if msg := MaxLength(*req.Timezone, MaxTimezoneLen, "timezone"); msg != "" {
				BadRequest(c, msg)
				return
			}
			// * An explicit "" means "not supplied" (see UpdateSiteRequest) and is
			// * merged away below, so there is nothing to validate.
			if *req.Timezone != "" {
				// 🔑 NORMALISE ONCE, HERE, AND MUTATE THE REQUEST. Both downstream users —
				// the CanonicalTimezone check further down and resolveSiteTimezone, which
				// decides what is actually stored — read `req.Timezone`, so canonicalising
				// at the single point they share is what keeps them from disagreeing. A
				// browser sends the LINK name (`Asia/Calcutta`) and cannot be made to send
				// the canonical one; storing the link name is what breaks the 38 queries
				// that bucket by `AT TIME ZONE <site tz>`.
				*req.Timezone = database.CanonicalizeTimezone(*req.Timezone)
				if _, err := time.LoadLocation(*req.Timezone); err != nil {
					BadRequest(c, fmt.Sprintf("Invalid timezone %q: must be a valid IANA timezone name.", *req.Timezone))
					return
				}
			}
		}
		if len(req.ExcludedPaths) > MaxExcludedPaths {
			BadRequest(c, fmt.Sprintf("excluded_paths cannot exceed %d entries", MaxExcludedPaths))
			return
		}
		for i, p := range req.ExcludedPaths {
			if msg := MaxLength(p, MaxExcludedPathLen, "excluded_paths["+strconv.Itoa(i)+"]"); msg != "" {
				BadRequest(c, msg)
				return
			}
		}

		// * Validate page rules
		if len(req.PageRules) > 0 {
			var rules []pagerules.Rule
			if err := json.Unmarshal(req.PageRules, &rules); err != nil {
				BadRequest(c, "Invalid page_rules format")
				return
			}
			if len(rules) > 50 {
				BadRequest(c, "Too many page rules (max 50)")
				return
			}
			for _, r := range rules {
				if r.Type != "exclude" && r.Type != "group" && r.Type != "keep" {
					BadRequest(c, "Invalid rule type: must be 'exclude', 'group' or 'keep'")
					return
				}
				if r.Pattern == "" || r.Pattern[0] != '/' {
					BadRequest(c, "Rule pattern must start with '/'")
					return
				}
				if r.Type == "group" && (r.Label == "" || r.Label[0] != '/') {
					BadRequest(c, "Group rule label must start with '/'")
					return
				}
				// * "keep" needs no label — design §3.2: it pins a matching path to be stored
				// * verbatim, so there is nothing to name.
			}
		}

		// * Handle password update
		var passwordHash sql.NullString
		if req.ClearPassword {
			passwordHash = sql.NullString{String: "", Valid: false}
		} else if req.Password != "" {
			hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
			if err != nil {
				slog.Error("failed to hash password", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to hash password"})
				return
			}
			passwordHash = sql.NullString{String: string(hash), Valid: true}
		} else {
			// * Keep existing password hash
			passwordHash = site.PasswordHash
		}

		// 🔴 THE UPDATE PATH VALIDATED NOTHING UNTIL 17-09-2026, WHICH IS WHERE THE REAL HOLE WAS.
		// Create at least called time.LoadLocation; this stored whatever the body contained. The
		// stored value is then written into SQL as a LITERAL by GetTimeSeriesStats, so a request
		// body reached a query as syntax. Only a NEW value is checked — an omitted field merges the
		// existing one, and re-validating that would 400 every settings save on a site whose stored
		// zone predates this check.
		if req.Timezone != nil && *req.Timezone != "" {
			// * Already canonicalised at the early gate above; CanonicalTimezone is
			// * idempotent, and calling it here keeps the server-resolvability check in
			// * one shape across both write paths.
			canonical, ok, err := db.CanonicalTimezone(c.Request.Context(), *req.Timezone)
			if err != nil {
				slog.Error("failed to validate timezone", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update site"})
				return
			} else if !ok {
				BadRequest(c, fmt.Sprintf("Invalid timezone %q: must be an IANA timezone name this server can resolve.", *req.Timezone))
				return
			}
			*req.Timezone = canonical
		}

		// * Build update params, using existing values as defaults for optional fields
		params := database.SiteUpdateParams{
			Name:     req.Name,
			Timezone: resolveSiteTimezone(req.Timezone, site.Timezone),
			// * Merge-fallback: an omitted is_public keeps the site's current
			// * visibility rather than silently forcing it private.
			IsPublic: func() bool {
				if req.IsPublic != nil {
					return *req.IsPublic
				}
				return site.IsPublic
			}(),
			PasswordHash: passwordHash,
			// * Merge-fallback: nil (field omitted) keeps existing exclusions;
			// * a non-nil slice (including an explicit empty []) replaces them.
			ExcludedPaths: func() []string {
				if req.ExcludedPaths != nil {
					return req.ExcludedPaths
				}
				return site.ExcludedPaths
			}(),
			CollectPagePaths:        site.CollectPagePaths,
			CollectReferrers:        site.CollectReferrers,
			CollectDeviceInfo:       site.CollectDeviceInfo,
			CollectGeoData:          site.CollectGeoData,
			CollectScreenResolution: site.CollectScreenResolution,
			CollectAudienceData:     site.CollectAudienceData,
			FilterBots:              site.FilterBots,
			HideUnknownLocations:    site.HideUnknownLocations,
			VisitorViewsEnabled:     site.VisitorViewsEnabled,
			ShowReferrerDomains:     site.ShowReferrerDomains,
			IdentityWindowDays:      site.IdentityWindowDays,
			ScriptFeatures:          site.ScriptFeatures,
			UptimeEnabled:           site.UptimeEnabled,
			// Bug fix 11-04-2026: previously `req.PageRules` was assigned
			// unconditionally. When a settings tab that doesn't touch page_rules
			// (e.g. Bot & Spam, Privacy, Goals) sends a PUT without the
			// `page_rules` field, `req.PageRules` is the zero value of
			// json.RawMessage (empty []byte), which lib/pq forwards to Postgres
			// as an empty string — and Postgres rejects empty string cast to
			// jsonb with "invalid input syntax for type json". Every other
			// optional field in this struct falls back to the existing site
			// value; page_rules was the only one that didn't. Fixed to match.
			PageRules: func() json.RawMessage {
				if len(req.PageRules) > 0 {
					return req.PageRules
				}
				return site.PageRules
			}(),
			AutoGroupDynamicPaths: func() bool {
				if req.AutoGroupDynamicPaths != nil {
					return *req.AutoGroupDynamicPaths
				}
				return site.AutoGroupDynamicPaths
			}(),
			AllowedQueryParams: func() []string {
				if req.AllowedQueryParams != nil {
					return req.AllowedQueryParams
				}
				return site.AllowedQueryParams
			}(),
		}

		// * Override with request values if provided
		if req.CollectPagePaths != nil {
			params.CollectPagePaths = *req.CollectPagePaths
		}
		if req.CollectReferrers != nil {
			params.CollectReferrers = *req.CollectReferrers
		}
		if req.CollectDeviceInfo != nil {
			params.CollectDeviceInfo = *req.CollectDeviceInfo
		}
		if req.VisitorViewsEnabled != nil {
			params.VisitorViewsEnabled = *req.VisitorViewsEnabled
		}
		if req.ShowReferrerDomains != nil {
			params.ShowReferrerDomains = *req.ShowReferrerDomains
		}
		// * Validated HERE as well as by the CHECK constraint. The constraint is
		// * the backstop that makes an unimplemented window unstorable; this is
		// * what turns a typo into a 400 naming the allowed set instead of a 500.
		if req.IdentityWindowDays != nil {
			switch *req.IdentityWindowDays {
			case -1, 0, 1, 7, 30:
				params.IdentityWindowDays = *req.IdentityWindowDays
			default:
				BadRequest(c, "identity_window_days has no effect: Pulse recognises a visitor for one day at most, whatever the value. It must still be one of -1, 0, 1, 7, 30.")
				return
			}
		}
		if req.CollectGeoData != nil {
			if _, ok := AllowlistString(*req.CollectGeoData, "collect_geo_data", AllowedCollectGeoData); !ok {
				BadRequest(c, "collect_geo_data must be one of: full, country, none")
				return
			}
			params.CollectGeoData = *req.CollectGeoData
		}
		if req.CollectScreenResolution != nil {
			params.CollectScreenResolution = *req.CollectScreenResolution
		}
		if req.CollectAudienceData != nil {
			params.CollectAudienceData = *req.CollectAudienceData
		}
		if req.FilterBots != nil {
			params.FilterBots = *req.FilterBots
		}
		if req.HideUnknownLocations != nil {
			params.HideUnknownLocations = *req.HideUnknownLocations
		}
		// * req.DataRetentionMonths is ignored on purpose (its field says why): nothing here stores it.
		if req.ScriptFeatures != nil {
			params.ScriptFeatures = req.ScriptFeatures
		}

		if req.UptimeEnabled != nil {
			params.UptimeEnabled = *req.UptimeEnabled

			if *req.UptimeEnabled {
				// * Create the default monitor, or enable the site's disabled one again. The monitoring-on-by-default
				// * job switches through the same function, so the monitor a person gets and the one the job creates
				// * cannot drift apart (database.SwitchOnSiteUptime).
				if _, err := db.SwitchOnSiteUptime(c.Request.Context(), siteID, database.UptimeByPerson); err != nil {
					slog.Error("failed to switch uptime monitoring on", "error", err, "siteID", siteID)
					c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to enable uptime monitoring"})
					return
				}
			} else {
				// * Disable (not delete) existing monitors
				monitors, err := db.ListUptimeMonitorsBySiteID(c.Request.Context(), siteID)
				if err != nil {
					slog.Error("failed to list monitors for uptime disable", "error", err, "siteID", siteID)
				} else {
					for _, m := range monitors {
						if m.Enabled {
							db.UpdateUptimeMonitor(c.Request.Context(), m.ID, siteID, m.Name, m.URL, m.CheckIntervalSeconds, m.ExpectedStatusCode, m.TimeoutSeconds, false)
						}
					}
				}
			}
		}

		if err := db.UpdateSite(c.Request.Context(), siteID, params); err != nil {
			slog.Error("failed to update site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update site"})
			return
		}

		// * Sharing by link switched on (copy round 9, N6): anyone with the link can now open the dashboard, so the
		// * owner and admins are told, whoever switched it. The update is saved; the email cannot undo it.
		if shareLinkSwitchedOn(site.IsPublic, params.IsPublic) {
			announceShareLinkEnabled(context.WithoutCancel(c.Request.Context()), db, site, time.Now())
		}

		// * A timezone change is an IDENTITY event, not a display preference: it
		// * re-buckets every frozen daily row on read (the 07-08 drift root cause)
		// * and, since the 26-08 identity rebuild, re-mints every active session
		// * and visitor hash at the edit instant and moves the rotation boundary
		// * permanently. The 07-08 production tz change left no record other than
		// * the data itself — this entry is what makes the next one diagnosable.
		if params.Timezone != site.Timezone {
			var actorIDPtr *string
			if uid, ok := c.Get("userID"); ok {
				if uidStr, ok := uid.(string); ok && uidStr != "" {
					actorIDPtr = &uidStr
				}
			}
			if err := db.InsertAuditLog(c.Request.Context(), *site.OrganizationID, actorIDPtr, nil,
				"site_timezone_changed", "site", map[string]string{
					"site_id": siteID,
					"domain":  site.Domain,
					"from":    site.Timezone,
					"to":      params.Timezone,
				}); err != nil {
				slog.Error("audit log write failed", "error", err, "action", "site_timezone_changed", "siteID", siteID)
			}
		}

		// * identity_window_days is retired: no visitor_id is written whatever its value, so a
		// * change re-mints nothing. The audit row stays (site_identity_window_changed is pinned
		// * in testdata/audit_actions.txt) because an older client can still send a different
		// * value from the allowed set, and a stored change is still a change somebody may need
		// * to find.
		if params.IdentityWindowDays != site.IdentityWindowDays {
			var actorIDPtr *string
			if uid, ok := c.Get("userID"); ok {
				if uidStr, ok := uid.(string); ok && uidStr != "" {
					actorIDPtr = &uidStr
				}
			}
			if err := db.InsertAuditLog(c.Request.Context(), *site.OrganizationID, actorIDPtr, nil,
				"site_identity_window_changed", "site", map[string]string{
					"site_id": siteID,
					"domain":  site.Domain,
					"from":    strconv.Itoa(site.IdentityWindowDays),
					"to":      strconv.Itoa(params.IdentityWindowDays),
				}); err != nil {
				slog.Error("audit log write failed", "error", err, "action", "site_identity_window_changed", "siteID", siteID)
			}
		}

		// * Visitor views is the one display gate in this table, and turning it on is the
		// * act that makes per-visitor journeys readable at all. D2 requires that act to
		// * leave a record: who, when, which site, which direction. Both directions are
		// * logged — a disable is as interesting as an enable when reconstructing who
		// * could see what during a given window.
		if params.VisitorViewsEnabled != site.VisitorViewsEnabled {
			action := "site_visitor_views_disabled"
			if params.VisitorViewsEnabled {
				action = "site_visitor_views_enabled"
			}
			var actorIDPtr *string
			if uid, ok := c.Get("userID"); ok {
				if uidStr, ok := uid.(string); ok && uidStr != "" {
					actorIDPtr = &uidStr
				}
			}
			if err := db.InsertAuditLog(c.Request.Context(), *site.OrganizationID, actorIDPtr, nil,
				action, "site", map[string]string{
					"site_id": siteID,
					"domain":  site.Domain,
				}); err != nil {
				slog.Error("audit log write failed", "error", err, "action", action, "siteID", siteID)
			}
		}

		// * site_privacy_signals_changed (PULSE-164) is no longer written: the two switches it recorded are gone
		// * (05-12-2026). Its old rows stay readable in the activity log and to Analyst.

		// * The tracking script's switches (14-11-2026): the script now takes its settings from the site, so a save
		// * takes effect on the site at once, with no tag to re-paste, and a kind switched off stops arriving from
		// * that instant. One row per save naming each switch that changed, flat like the row above, so a reader (the
		// * audit tab, a watcher expecting a drop) can date the change. No row when nothing changed.
		if req.ScriptFeatures != nil {
			after := DefaultScriptSettings()
			applyScriptFeatures(&after, params.ScriptFeatures)
			if changes := scriptFeatureChanges(ScriptSettingsFor(site), after); len(changes) > 0 {
				changes["site_id"] = siteID
				var actorIDPtr *string
				if uid, ok := c.Get("userID"); ok {
					if uidStr, ok := uid.(string); ok && uidStr != "" {
						actorIDPtr = &uidStr
					}
				}
				if err := db.InsertAuditLog(c.Request.Context(), *site.OrganizationID, actorIDPtr, nil,
					"site_script_features_changed", "site", changes); err != nil {
					slog.Error("audit log write failed", "error", err, "action", "site_script_features_changed", "siteID", siteID)
				}
			}
		}

		// * Trigger background reprocessing if page_rules or auto_group_dynamic_paths changed
		rulesChanged := len(req.PageRules) > 0 && string(site.PageRules) != string(req.PageRules)
		autoGroupChanged := req.AutoGroupDynamicPaths != nil && *req.AutoGroupDynamicPaths != site.AutoGroupDynamicPaths
		if rulesChanged || autoGroupChanged {
			var newRules []pagerules.Rule
			if len(req.PageRules) > 0 {
				json.Unmarshal(req.PageRules, &newRules)
			} else {
				newRules = site.ParsedPageRules()
			}
			autoGroup := site.AutoGroupDynamicPaths
			if req.AutoGroupDynamicPaths != nil {
				autoGroup = *req.AutoGroupDynamicPaths
			}
			// * Per-site locked (PULSE-128 design §3.3): a customer saving the same site's page
			// * rules twice in quick succession, or the path-cardinality job learning a new
			// * parent for this site at the same moment, can never run two reprocess passes over
			// * this site at once. Runs off the request in its own goroutine, same as before.
			learnedParents := site.ParsedLearnedDynamicParents()
			go func() {
				if _, err := reprocess.Trigger(context.Background(), db, siteID, newRules, learnedParents, autoGroup, site.DataRetentionMonths, site.FirstEventAt); err != nil {
					slog.Error("page rules reprocess failed", "error", err, "siteID", siteID)
				}
			}()
		}

		// * Return updated site
		updated, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to fetch updated site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch updated site"})
			return
		}
		if updated == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}
		c.JSON(http.StatusOK, updated)
	}
}

// * ResetSiteDataHandler selectively resets data modules for a site.
// * Accepts an optional JSON body with a "modules" array. When omitted or empty
// * the handler returns a validation error — the caller must explicitly choose
// * which modules to reset.
func ResetSiteDataHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		// * Parse request body for module selection
		var body struct {
			Modules []string `json:"modules"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
			return
		}

		modules, err := database.ValidateResetModules(body.Modules)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		// * Verify ownership
		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}

		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		orgIDStr, ok := orgID.(string)
		if !ok || site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		// * PUL-17: the Journeys module's ClickHouse copy is reset FIRST (resetJourneysCH's doc
		// * comment), so a reset ClickHouse refuses fails here, before Postgres is touched — and both
		// * halves run under the site's Journeys lock (resetSiteDataLocked), so no day write of the
		// * site lands between them or after them with data the reset reported deleted.
		cancelledImport, chErr, err := resetSiteDataLocked(c.Request.Context(), db, siteID, modules)
		switch {
		case errors.Is(err, database.ErrJourneysSiteBusy):
			c.Header("Retry-After", "30")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Journeys are being written for this site right now. Try the reset again in a minute."})
			return
		case errors.Is(err, database.ErrSiteEventsBusy):
			// * ClickHouse is the system of record and another change to the site's stored events
			// * (a page-rule rewrite, a retention delete, a per-day state build) held the site's events
			// * lock past sitereset.LockWait. Nothing was changed.
			c.Header("Retry-After", "30")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "This site's data is being updated right now. Try the reset again in a minute."})
			return
		case errors.Is(err, sitereset.ErrPhaseOneIncomplete):
			// * The reset is recorded and committed (the import, if any, is cancelled), and the
			// * deletion worker finishes it on ClickHouse within minutes; a retry finishes it now.
			if cancelledImport != nil {
				auditResetCancelledImport(c, db, orgIDStr, siteID, cancelledImport)
			}
			slog.Error("site reset recorded but not applied to clickhouse yet", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset site data"})
			return
		case chErr != nil:
			slog.Error("failed to reset journeys on clickhouse", "error", chErr, "siteID", siteID)
			respondAnalyticsReadError(c, chErr, "Failed to reset site data")
			return
		case err != nil:
			slog.Error("failed to reset site data", "error", err, "siteID", siteID, "modules", body.Modules)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset site data"})
			return
		}
		// * Resetting analytics cancelled the site's import in the same transaction (imported
		// * history is analytics). Audited like any other cancel — the payload names the import,
		// * the site and the source, never the source account (Limited Use, design §3.9).
		if cancelledImport != nil {
			auditResetCancelledImport(c, db, orgIDStr, siteID, cancelledImport)
		}

		// * PUL-17 Phase 2: the ClickHouse half of the analytics reset. ResetSiteData deleted the
		// * Postgres page_daily rows in its transaction (analyticsDerivedTables); pulse.page_daily,
		// * which the Pages trend and the decay watcher read with CH_READ_PAGE_TRENDS/_DECAY on, is
		// * written by the aggregator beside it and must lose the site's rows too, or the decay
		// * watcher would judge pages against history the reset erased. After the commit, so a
		// * failure leaves Postgres reset and ClickHouse not: answered 500, and a retry re-runs
		// * both halves (the Postgres one deletes nothing new). No writer installed: a no-op.
		// * Once ClickHouse is the system of record (eventstore.Current non-nil) the reset's own
		// * recorded phase deleted pulse.page_daily under the site's events lock (internal/sitereset),
		// * so this runs only on the Postgres path.
		if slices.Contains(modules, database.ResetModuleAnalytics) && eventstore.Current() == nil {
			if _, err := db.ResetPageDailyCH(c.Request.Context(), siteID); err != nil {
				slog.Error("failed to reset ClickHouse page_daily", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset site data"})
				return
			}
			// * PUL-17 Phase 2: the same for pulse.funnel_daily, the saved-funnel readers' stored days
			// * and funnel_daily's only store (the Postgres table is retired, so ResetSiteData deletes
			// * none). Same order and failure contract as page_daily's above; until it succeeds the
			// * readers cannot serve the old rows anyway, because the reset deleted rollup_state and
			// * every day is unconfirmed (computed live).
			if _, err := db.ResetFunnelDailyCH(c.Request.Context(), siteID); err != nil {
				slog.Error("failed to reset ClickHouse funnel_daily", "error", err, "siteID", siteID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset site data"})
				return
			}
		}

		// * Build human-readable list of reset modules for the response
		resetNames := make([]string, len(modules))
		for i, m := range modules {
			resetNames[i] = string(m)
		}

		c.JSON(http.StatusOK, gin.H{
			"message": "Site data reset successfully",
			"modules": resetNames,
		})
	}
}

// * auditResetCancelledImport audits the import a reset cancelled in its transaction, like any other
// * cancel — the payload names the import, the site and the source, never the source account
// * (Limited Use, design §3.9).
func auditResetCancelledImport(c *gin.Context, db *database.Client, orgID, siteID string, cancelled *database.CancelledDataImport) {
	if err := db.InsertAuditLog(c.Request.Context(), orgID, auditActorID(c), nil,
		dataimport.AuditCancelled, dataimport.AuditResourceType, map[string]string{
			"import_id": cancelled.ImportID, "site_id": siteID,
			"source": cancelled.Source, "trigger": "site_reset",
		}); err != nil {
		slog.Error("audit log write failed", "error", err, "action", dataimport.AuditCancelled, "siteID", siteID)
	}
}

// * DeleteSiteHandler soft-deletes a site (7-day grace period before permanent removal)
func DeleteSiteHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}
		if site.DeletedAt != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "Site is already scheduled for deletion"})
			return
		}

		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		orgIDStr, ok := orgID.(string)
		if !ok || site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		if err := db.SoftDeleteSite(c.Request.Context(), siteID); err != nil {
			slog.Error("failed to soft-delete site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete site"})
			return
		}

		uid, _ := c.Get("userID")
		var actorID string
		if val, ok := uid.(string); ok {
			actorID = val
		}
		var actorEmail *string
		var actorIDPtr *string
		if actorID != "" {
			actorIDPtr = &actorID
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorIDPtr, actorEmail, "site_soft_deleted", "site", map[string]string{"domain": site.Domain, "name": site.Name, "site_id": siteID}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "site_soft_deleted", "orgID", orgIDStr)
		}

		purgeAt := time.Now().Add(7 * 24 * time.Hour)
		c.JSON(http.StatusOK, gin.H{"message": "Site scheduled for deletion", "purge_at": purgeAt})
	}
}

// * RestoreSiteHandler restores a soft-deleted site within the grace period
func RestoreSiteHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil || site.DeletedAt == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "No deleted site found"})
			return
		}

		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		orgIDStr, ok := orgID.(string)
		if !ok || site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		if err := db.RestoreSite(c.Request.Context(), siteID); err != nil {
			slog.Error("failed to restore site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to restore site. Grace period may have expired."})
			return
		}

		uid, _ := c.Get("userID")
		var actorID string
		if val, ok := uid.(string); ok {
			actorID = val
		}
		var actorEmail *string
		var actorIDPtr *string
		if actorID != "" {
			actorIDPtr = &actorID
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorIDPtr, actorEmail, "site_restored", "site", map[string]string{"domain": site.Domain, "name": site.Name, "site_id": siteID}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "site_restored", "orgID", orgIDStr)
		}

		c.JSON(http.StatusOK, gin.H{"message": "Site restored successfully"})
	}
}

// * PermanentDeleteSiteHandler hard-deletes a site and all its events immediately
func PermanentDeleteSiteHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to get site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}

		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		orgIDStr, ok := orgID.(string)
		if !ok || site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
			c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
			return
		}

		if _, err := db.DeleteEventsBySiteID(c.Request.Context(), siteID); err != nil {
			slog.Error("failed to delete events for site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete site events"})
			return
		}

		if err := db.DeleteSite(c.Request.Context(), siteID); err != nil {
			slog.Error("failed to permanently delete site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to permanently delete site"})
			return
		}

		uid, _ := c.Get("userID")
		var actorID string
		if val, ok := uid.(string); ok {
			actorID = val
		}
		var actorEmail *string
		var actorIDPtr *string
		if actorID != "" {
			actorIDPtr = &actorID
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorIDPtr, actorEmail, "site_permanently_deleted", "site", map[string]string{"domain": site.Domain, "name": site.Name, "site_id": siteID}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "site_permanently_deleted", "orgID", orgIDStr)
		}

		c.JSON(http.StatusOK, gin.H{"message": "Site permanently deleted"})
	}
}

// * ListSoftDeletedSitesHandler lists all soft-deleted sites for the organization
func ListSoftDeletedSitesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, exists := c.Get("userID")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}

		orgID, hasOrg := c.Get("organizationID")
		if !hasOrg || orgID == "" {
			respondOrgRequired(c)
			return
		}

		orgIDStr, ok := orgID.(string)
		if !ok {
			respondInvalidOrgContext(c)
			return
		}

		sites, err := db.ListSoftDeletedSitesByOrganizationID(c.Request.Context(), orgIDStr)
		if err != nil {
			slog.Error("failed to list soft-deleted sites", "error", err, "orgID", orgIDStr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list deleted sites"})
			return
		}

		c.JSON(http.StatusOK, gin.H{"sites": sites})
	}
}

// * VerifySiteHandler marks a site as verified after script installation is confirmed
func VerifySiteHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		if err := db.VerifySite(c.Request.Context(), siteID); err != nil {
			slog.Error("failed to verify site", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to verify site"})
			return
		}

		c.JSON(http.StatusOK, gin.H{"message": "Site verified successfully"})
	}
}

// * SetSiteFrameworkRequest carries the platform a customer picked in the
// * install panel. An empty string clears the selection back to unknown.
type SetSiteFrameworkRequest struct {
	Framework string `json:"framework"`
}

// * validFrameworkID guards the registry-id shape the install panel sends
// * (`nextjs`, `vue`, `wordpress`, …). The column is free text and this value is
// * echoed back into the UI, so constrain it here rather than trusting the
// * client: lowercase alphanumerics plus separators, short, or empty to clear.
// * A whole-registry allowlist is deliberately NOT enforced — the platform list
// * lives in the frontend and a new entry must not need a backend deploy.
func validFrameworkID(s string) bool {
	if len(s) > 40 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// * SetSiteFrameworkHandler records which platform a site is installed on.
// *
// * Detection (/detect-framework) can only ever fingerprint what it can reach,
// * and it never clears a stale value, so the customer needs a way to say so
// * directly. Kept off UpdateSiteRequest on purpose: that endpoint is a
// * merge-semantics PUT whose partial bodies have twice silently blanked fields
// * (timezone, is_public), and one more optional pointer there is one more way
// * to lose a value. This does one thing.
func SetSiteFrameworkHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		var req SetSiteFrameworkRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		framework := strings.TrimSpace(req.Framework)
		if !validFrameworkID(framework) {
			BadRequest(c, "framework must be a short platform id")
			return
		}

		if err := db.UpdateSiteFramework(c.Request.Context(), siteID, framework); err != nil {
			slog.Error("failed to set site framework", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save platform"})
			return
		}

		// Echo the stored shape — null when cleared — so the client can trust
		// the response instead of re-reading the site.
		if framework == "" {
			c.JSON(http.StatusOK, gin.H{"detected_framework": nil})
			return
		}
		c.JSON(http.StatusOK, gin.H{"detected_framework": framework})
	}
}

// * DetectFrameworkHandler fetches the customer's site and attempts to identify its CMS/framework.
// * On success the result is persisted to detected_framework and returned to the caller.
// * The endpoint is scoped to the caller's organization — domains not belonging to the org return 403.
func DetectFrameworkHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		domain := c.Query("domain")
		if domain == "" {
			BadRequest(c, "domain is required")
			return
		}

		orgID := c.GetString("organizationID")
		site, err := db.GetSiteByDomain(c.Request.Context(), domain)
		if err != nil || site == nil || site.OrganizationID == nil || *site.OrganizationID != orgID {
			c.JSON(http.StatusForbidden, gin.H{"error": "This domain is not one of your sites."})
			return
		}

		result, err := detect.DetectFramework(c.Request.Context(), domain)
		if err != nil {
			// Never echo the raw error: dial-guard and transport errors describe
			// internal egress policy. Detection is an enhancement, not a gate, so
			// the caller only needs to know the site couldn't be fingerprinted.
			slog.Warn("framework detection failed", "siteID", site.ID, "cause", safelog.RequestCause(err))
			c.JSON(http.StatusOK, gin.H{"framework": nil, "error": "could not reach the site for detection"})
			return
		}

		if result != nil {
			// * Kept only while the site still has the address that was read: the fetch takes seconds, and the
			// * site's address can be changed until its first visit (database.UpdateDetectedSiteFramework).
			_ = db.UpdateDetectedSiteFramework(c.Request.Context(), site.ID, site.Domain, result.Framework)
			c.JSON(http.StatusOK, result)
		} else {
			c.JSON(http.StatusOK, gin.H{"framework": nil})
		}
	}
}

// InstallStatusStore is what the install status reads: the site itself, and where its tracking script was seen
// while its visits were refused (database.Client.ListScriptSightings).
type InstallStatusStore interface {
	SiteAccessStore
	ListScriptSightings(ctx context.Context, siteID string, since time.Time) ([]database.ScriptSighting, error)
}

// * GetSiteInstallStatusHandler reports install-health for a site: whether an
// * event has ever arrived, when the last one did, and the derived status
// * (never_installed / active / stalled). Server-derived — the frontend renders
// * this, it does not compute it. Scoped to the caller's organization.
func GetSiteInstallStatusHandler(db InstallStatusStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}
		now := time.Now()
		// * seen_on: where the site's tracking script ran while its visits were refused (internal/sitesightings), so a
		// * setup screen can say "your script is running on example.org" or "it ran on your own computer". A list,
		// * empty when nothing was seen; null when it could not be read, which is not the same answer: the status
		// * above is still true then, and a caller must not read a failed look as "seen nowhere else".
		var seenOn any
		sightings, err := db.ListScriptSightings(c.Request.Context(), site.ID, now.Add(-sitesightings.Retention))
		if err != nil {
			slog.Error("install status: reading script sightings failed", "error", err, "site_id", site.ID)
		} else {
			seenOn = sightingsElsewhere(site, sightings)
		}
		c.JSON(http.StatusOK, gin.H{
			"install_status": site.DeriveInstallStatus(now),
			"first_event_at": site.FirstEventAt,
			"last_event_at":  site.LastEventAt,
			"seen_on":        seenOn,
		})
	}
}

// sightingsElsewhere is a site's recorded hosts without those that are inside its address tree today. A host is
// recorded when a visit from it is refused; once the site's address is changed to it (or to a parent of it), its
// visits count, and the row is history until the recorder's purge takes it. Never nil, so it serialises as a list.
//
// 🔴 Hints, never facts: a host is whatever a request said (internal/sitesightings). A caller shows them; nothing
// may act on one without looking at the address itself.
func sightingsElsewhere(site *database.Site, sightings []database.ScriptSighting) []database.ScriptSighting {
	out := make([]database.ScriptSighting, 0, len(sightings))
	tree := keyTree(site.Domain)
	for _, s := range sightings {
		if s.Kind == database.SightingKindOther && inAddressTree(s.Host, tree) {
			continue
		}
		out = append(out, s)
	}
	return out
}
