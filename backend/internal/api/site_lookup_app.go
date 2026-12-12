package api

import (
	"context"
	"log/slog"
	"net"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sitepicture"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * The look at an address when a signed-in person adds a site (POST /api/v1/sites/lookup, 03-12-2026;
// * an internal note). Ruling R9: show the site's name and icon
// * ("is this your site?") and what it runs. If it does not open, say so and let the person go on. Never block.
// *
// * One answer for a typed address: under the address exactly as it will be registered, what adding it would do for
// * this team (`add`, from Postgres alone) and, when it can be added, what Pulse found there (`look`, the public
// * tool's look with every guard it has: internal/api/site_lookup.go).
// *
// * 🔑 Never block is in the shape of the answer. Every way the look can fail to happen (the kill switch, a limit,
// * a busy replica, a limit store that does not answer) is `look.status: "unchecked"` with its reason, an answer the
// * screen goes on from. Only `add` can say no, and `add` says only what POST /sites itself would refuse. Create
// * stays the judge: it runs its checks again, because an answer can be minutes old.
// *
// * 🔴 The typed address is never logged here (the public route's rule, and its test's twin holds it), and no metric
// * carries one.

// SiteLookupAppAnswer is what the route answers with 200.
type SiteLookupAppAnswer struct {
	// Host is the address as Pulse will register it. Absent when Add is "invalid".
	Host string `json:"host,omitempty"`
	// Add: "ok", "invalid", "yours", "pending_deletion", "taken" or "limit".
	Add string `json:"add"`
	// SiteID names the team's own site at the address: its live site with Add "yours" (which a person whose role is
	// limited to some sites gets only for a site granted to that role; any other site of the team reads "taken"), and
	// its site in the bin with Add "pending_deletion", so the screen can offer to restore it (under the same rule: a
	// role limited to other sites gets "pending_deletion" with no id). Another team's site never has one.
	SiteID string `json:"site_id,omitempty"`
	// Limit is the team's site limit, only with Add "limit".
	Limit *SiteLookupAppLimit `json:"limit,omitempty"`
	// Look is what Pulse found at the address, only with Add "ok".
	Look *SiteLookupAppLook `json:"look,omitempty"`
}

// SiteLookupAppLimit is the limit a team is at. Agreed: the limit is its accepted offer's own, where the remedy is
// Ciphera and not an upgrade (siteLimitRefusal).
type SiteLookupAppLimit struct {
	Sites  int  `json:"sites"`
	Agreed bool `json:"agreed"`
}

// SiteLookupAppLook is the look's half of the answer.
type SiteLookupAppLook struct {
	// Status is "found", "unreachable" (as the public tool answers) or "unchecked" (Pulse did not look).
	Status string `json:"status"`
	// Reason says why Pulse did not look, only with "unchecked": "paused" (the kill switch, or the look is not set
	// up), "limited" (the person's limit or everyone's daily budget), "busy" (this replica's cap, or the limit
	// store did not answer).
	Reason    string `json:"reason,omitempty"`
	FinalHost string `json:"final_host,omitempty"`
	// Name is what the site calls itself. A stranger's text: draw it as text.
	Name     string              `json:"name,omitempty"`
	Platform *SiteLookupPlatform `json:"platform,omitempty"`
	// Picture is a ticket to the first screen of the site's home page, only with "found" when the screen asked for
	// one and one is being drawn or exists (site_picture.go). It is this person's alone.
	Picture string `json:"picture,omitempty"`
}

// siteLookupTeam is what the route reads about the asking team: the database in production.
type siteLookupTeam interface {
	siteLimitReader
	SiteAddressHolder(ctx context.Context, host, orgID, exceptSiteID string) (database.AddressHolder, string, error)
	roleSiteReader
}

// roleSiteReader is the two readings behind a role that is limited to some sites, as RequirePermission makes them.
type roleSiteReader interface {
	IsSiteScoped(ctx context.Context, roleID string) (bool, error)
	HasSiteGrant(ctx context.Context, roleID, siteID string) (bool, error)
}

// SiteLookupAppHandler is POST /api/v1/sites/lookup. A nil looker, Redis or flags leaves the team's half working and
// answers every look as unchecked: the look is absent, never the route. pictures draws the site's first screen when
// the screen asks; nil draws none.
func SiteLookupAppHandler(team siteLookupTeam, flags features.Flags, rdb *redis.Client, looker SiteLooker, resolver sitescan.Resolver,
	pictures *sitepicture.Service) gin.HandlerFunc {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if looker == nil || rdb == nil || flags == nil {
		slog.Warn("the app's site look-up answers without looking: no looker, Redis or flags")
	}
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		// * An answer is one person's, for one moment.
		c.Header("Cache-Control", "no-store")

		userID, _ := c.Get("userID")
		userIDStr, _ := userID.(string)
		if userIDStr == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}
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

		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, siteLookupMaxBody)
		var req siteLookupRequest
		if err := c.ShouldBindJSON(&req); err != nil || req.Site == "" || len(req.Site) > sitescan.MaxInputLength {
			BadRequest(c, "Invalid request body")
			return
		}

		// 1. The address, by the one definition every door shares.
		host, err := sitescan.SiteHost(req.Site)
		if err != nil {
			siteLookupAppAnswer(c, SiteLookupAppAnswer{Add: "invalid"})
			return
		}
		answer := SiteLookupAppAnswer{Host: host}

		// 2. The team's half, from Postgres alone: the same readings create makes.
		holder, siteID, err := team.SiteAddressHolder(ctx, host, orgIDStr, "")
		if err != nil {
			slog.Error("site look-up in the app: reading who holds the address failed", "error", err, "orgID", orgIDStr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check domain"})
			return
		}
		switch holder {
		case database.AddressYours:
			// * 🔴 A role that is limited to some sites sees a site of its team only when that site is granted to it:
			// * the list GET /sites answers, and RequirePermission on every /sites/:id route. For such a person the
			// * team's other sites read as POST /sites answers them (held, no word on whose, no id), so this route
			// * tells a member nothing about a site that their own list does not show.
			sees, err := callerSeesSite(c, team, siteID)
			if err != nil {
				slog.Error("site look-up in the app: reading the sites of the asker's role failed", "error", err, "orgID", orgIDStr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check domain"})
				return
			}
			if sees {
				answer.Add, answer.SiteID = "yours", siteID
			} else {
				answer.Add = "taken"
			}
		case database.AddressPendingYours:
			// * The team's own site in the bin: its id lets the screen offer to restore it, under the rule "yours" has.
			answer.Add = "pending_deletion"
			sees, err := callerSeesSite(c, team, siteID)
			if err != nil {
				slog.Error("site look-up in the app: reading the sites of the asker's role failed", "error", err, "orgID", orgIDStr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check domain"})
				return
			}
			if sees {
				answer.SiteID = siteID
			}
		case database.AddressTaken:
			answer.Add = "taken"
		default:
			limit, err := readSiteLimit(ctx, team, orgIDStr)
			if err != nil {
				slog.Error("site look-up in the app: reading the team's site limit failed", "error", err, "orgID", orgIDStr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check plan limits"})
				return
			}
			if limit.Reached {
				answer.Add = "limit"
				answer.Limit = &SiteLookupAppLimit{Sites: limit.Limit, Agreed: limit.Agreed}
			} else {
				answer.Add = "ok"
			}
		}

		// 3. The look, only for an address that can be added: for every other answer the screen has to say why it
		// cannot, and an outside call would be spent on nothing.
		if answer.Add == "ok" {
			look, answered := siteLookForApp(ctx, flags, rdb, looker, resolver, userIDStr, host)
			// 4. The site's first screen, when the screen will show it (site_picture.go), limited per person.
			if req.Picture && look.Status == "found" {
				look.Picture = pictures.Ask(ctx, sitepicture.DoorApp, userIDStr, host, pictureTarget(answered))
			}
			answer.Look = look
		}
		siteLookupAppAnswer(c, answer)
	}
}

// callerSeesSite reports whether the asking person's role reaches siteID, a site of their own team (live, or in the bin).
// Every role
// does, except one that is limited to some sites and was not granted this one. A request that carries no role is
// answered as not seeing it: the stricter answer, and the one POST /sites gives.
func callerSeesSite(c *gin.Context, team roleSiteReader, siteID string) (bool, error) {
	roleID, _ := c.Get(ctxRoleID)
	role, _ := roleID.(string)
	if role == "" {
		return false, nil
	}
	ctx := c.Request.Context()
	scoped, err := team.IsSiteScoped(ctx, role)
	if err != nil {
		return false, err
	}
	if !scoped {
		return true, nil
	}
	return team.HasSiteGrant(ctx, role, siteID)
}

func siteLookupAppAnswer(c *gin.Context, answer SiteLookupAppAnswer) {
	metrics.SiteLookupAppTotal.WithLabelValues(answer.Add).Inc()
	c.JSON(http.StatusOK, answer)
}

// siteLookForApp is the look for a signed-in person: the kill switch, the person's own limits, then the part both
// doors share (the kept answer, everyone's budget, this replica's cap, the look). It always answers a look;
// answered is the host whose home page answered a found look (siteLook), for the picture.
func siteLookForApp(ctx context.Context, flags features.Flags, rdb *redis.Client, looker SiteLooker, resolver sitescan.Resolver, userID, host string) (*SiteLookupAppLook, string) {
	unchecked := func(reason string) (*SiteLookupAppLook, string) {
		return &SiteLookupAppLook{Status: "unchecked", Reason: reason}, ""
	}
	if looker == nil || rdb == nil || flags == nil {
		return unchecked("paused")
	}
	// * The same switch as the public route's, failing closed: until the rules load, no page is read.
	if flags.Disabled(features.SiteLookupDisabled, features.FailClosed) {
		metrics.SiteLookupTotal.WithLabelValues("paused").Inc()
		return unchecked("paused")
	}
	within, err := siteLookWithinLimits(ctx, rdb, "user", userID)
	if err != nil {
		slog.Error("site look-up in the app: rate limit store unavailable", "error", err)
		metrics.SiteLookupTotal.WithLabelValues("busy").Inc()
		return unchecked("busy")
	}
	if !within {
		metrics.SiteLookupTotal.WithLabelValues("limited").Inc()
		return unchecked("limited")
	}
	found, answered, refused := siteLook(ctx, rdb, looker, resolver, host)
	if refused != "" {
		return unchecked(refused)
	}
	return &SiteLookupAppLook{Status: found.Status, FinalHost: found.FinalHost, Name: found.Name, Platform: found.Platform}, answered
}
