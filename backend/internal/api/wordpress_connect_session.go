package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// * The session half of "Connect to Pulse" (an internal note §2.3, §2.4,
// * B3, B8): what the approval card shows a signed-in person, the approval itself, and a site's connections as its
// * team sees them. The team is always the session's (ResolveTeam reads X-Pulse-Team against the person's own
// * memberships), never a field of a request.

// wpTeamView is the team the card names.
type wpTeamView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// wpRequestView is the answer of GET /api/v1/connect/wordpress/requests/:id (§2.3), and of a 409 under "request".
type wpRequestView struct {
	Host       string      `json:"host"`
	ReturnHost string      `json:"return_host"`
	ExpiresAt  string      `json:"expires_at"`
	Team       *wpTeamView `json:"team"`
	Outcome    string      `json:"outcome"`
	// SiteID is the team's own site at the address, only with "yours".
	SiteID string `json:"site_id,omitempty"`
	// Limit is the team's site limit, only with "limit" (SiteLookupAppLimit's shape).
	Limit *SiteLookupAppLimit `json:"limit,omitempty"`
}

// wpOutcomeInputs is what the outcome is worked out from (B3). Holder and the role readings matter only once the beta
// is on, the address is public and there is a team.
type wpOutcomeInputs struct {
	BetaOn       bool
	NotPublic    bool
	HasTeam      bool
	Holder       database.AddressHolder
	SeesSite     bool // the person's role reaches the team's site at the address (a role limited to some sites may not)
	CanManage    bool // integrations.manage
	CanCreate    bool // sites.create
	LimitReached bool
}

// decideWPOutcome is §2.3's table: the first row that applies.
func decideWPOutcome(in wpOutcomeInputs) string {
	switch {
	case !in.BetaOn:
		// * Removed with the setup-flow flag (§2.13).
		return "not_available"
	case in.NotPublic:
		return "not_public"
	case !in.HasTeam:
		return "no_team"
	}
	switch in.Holder {
	case database.AddressPendingYours:
		return "pending_deletion"
	case database.AddressTaken:
		return "taken"
	case database.AddressYours:
		if !in.SeesSite {
			// * The look-up's rule (site_lookup_app.go): a site the person's own list does not show reads as held.
			return "taken"
		}
		if in.CanManage {
			return "yours"
		}
		return "no_permission"
	default:
		if !in.CanCreate {
			return "no_permission"
		}
		if in.LimitReached {
			return "limit"
		}
		return "new"
	}
}

// wpReading works out the card's answer for this session (B3), shared by the read and the approval. It reads no page
// (S9): Postgres alone.
func (w *WordPressConnect) wpReading(c *gin.Context, p *wpPending) (*wpRequestView, error) {
	ctx := c.Request.Context()
	orgID, userID, roleID := c.GetString("organizationID"), c.GetString("userID"), c.GetString(ctxRoleID)
	view := &wpRequestView{Host: p.Host, ReturnHost: p.wpReturnHost(), ExpiresAt: p.wpExpiresAt()}
	if orgID != "" {
		name, err := w.DB.GetOrganizationName(ctx, orgID)
		if err != nil {
			return nil, err
		}
		view.Team = &wpTeamView{ID: orgID, Name: name}
	}
	in := wpOutcomeInputs{
		BetaOn:    w.Flags.Enabled(features.SetupFlow, features.Subject{UserID: userID, OrganizationID: orgID}),
		NotPublic: !p.Public,
		HasTeam:   orgID != "",
	}
	var siteID string
	var limit siteLimit
	if in.BetaOn && !in.NotPublic && in.HasTeam {
		holder, held, err := w.DB.SiteAddressHolder(ctx, p.Host, orgID, "")
		if err != nil {
			return nil, err
		}
		in.Holder = holder
		switch holder {
		case database.AddressYours:
			siteID = held
			if in.SeesSite, err = callerSeesSite(c, w.DB, held); err != nil {
				return nil, err
			}
			if in.CanManage, err = w.wpHasPermission(ctx, roleID, permissions.IntegrationsManage); err != nil {
				return nil, err
			}
		case database.AddressFree:
			if in.CanCreate, err = w.wpHasPermission(ctx, roleID, permissions.SitesCreate); err != nil {
				return nil, err
			}
			if in.CanCreate {
				if limit, err = readSiteLimit(ctx, w.DB, orgID); err != nil {
					return nil, err
				}
				in.LimitReached = limit.Reached
			}
		}
	}
	view.Outcome = decideWPOutcome(in)
	switch view.Outcome {
	case "yours":
		view.SiteID = siteID
	case "limit":
		view.Limit = &SiteLookupAppLimit{Sites: limit.Limit, Agreed: limit.Agreed}
	}
	return view, nil
}

func (w *WordPressConnect) wpHasPermission(ctx context.Context, roleID string, perm permissions.Permission) (bool, error) {
	if roleID == "" || w.Perms == nil {
		return false, nil
	}
	return w.Perms.HasPermission(ctx, roleID, perm)
}

// ---------- GET /api/v1/connect/wordpress/requests/:id (§2.3) ----------

// HandleRead is what connecting would do for the session's team. A person with no team gets an answer (team
// null).
func (w *WordPressConnect) HandleRead(c *gin.Context) {
	p, ok := w.wpLoadRequest(c, "read")
	if !ok {
		return
	}
	view, err := w.wpReading(c, p)
	if err != nil {
		slog.Error("wordpress connect: working out a request's outcome failed", "error", err, "orgID", c.GetString("organizationID"))
		wpMetric("read", "unavailable")
		wpFail(c, http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	wpMetric("read", view.Outcome)
	c.JSON(http.StatusOK, view)
}

// ---------- POST /api/v1/connect/wordpress/requests/:id/approve (§2.4) ----------

type wpApproveRequest struct {
	// Expect is what the card showed when the person pressed Connect (S13): "new" or "yours".
	Expect string `json:"expect"`
	// SiteID is the site the card showed, only with "yours".
	SiteID string `json:"site_id"`
	// Timezone is the browser's zone, for a new site only. One the server cannot resolve becomes the default.
	Timezone string `json:"timezone"`
}

// wpMaxSiteName bounds a new site's name, which is its host (as the sign-up path names it): a host may be longer than
// a name may be, and the name never fails an approval.
func wpSiteName(host string) string {
	if len(host) > MaxSiteNameLen {
		return host[:MaxSiteNameLen]
	}
	return host
}

// HandleApprove turns a request into a one-time code for the session's team, in §2.4's order: read the request and
// work out the outcome; refuse a different outcome than the card showed (409, nothing created); make the site for
// "new"; spend the request; mint the code. The redirect back to WordPress is built HERE.
func (w *WordPressConnect) HandleApprove(c *gin.Context) {
	ctx := c.Request.Context()
	fail := func(status int, code, message string) {
		wpMetric("approve", code)
		wpFail(c, status, code, message)
	}
	unavailable := func() { fail(http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable) }
	changed := func(view *wpRequestView) {
		wpMetric("approve", "outcome_changed")
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "outcome_changed",
			"message": "What connecting would do has changed. Look at the card again.", "request": view})
	}

	var req wpApproveRequest
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, wpMaxJSONBody)).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "invalid_request", wpMsgInvalid)
		return
	}
	switch req.Expect {
	case "new":
		if req.SiteID != "" {
			fail(http.StatusBadRequest, "invalid_request", wpMsgInvalid)
			return
		}
	case "yours":
		if _, err := uuid.Parse(req.SiteID); err != nil {
			fail(http.StatusBadRequest, "invalid_request", wpMsgInvalid)
			return
		}
	default:
		fail(http.StatusBadRequest, "invalid_request", wpMsgInvalid)
		return
	}

	// 1. Read the request (not yet spending it) and work out the outcome.
	p, ok := w.wpLoadRequest(c, "approve")
	if !ok {
		return
	}
	view, err := w.wpReading(c, p)
	if err != nil {
		slog.Error("wordpress connect: working out an approval's outcome failed", "error", err, "orgID", c.GetString("organizationID"))
		unavailable()
		return
	}
	// 2. What happens is what the card showed (S13). Two outcomes mean this person cannot connect from this team at
	// all, and are refused as such; any other difference is a 409 with the fresh reading.
	switch view.Outcome {
	case "not_available":
		fail(http.StatusForbidden, "not_available", "Connecting a WordPress site is not open to this team yet.")
		return
	case "no_permission":
		fail(http.StatusForbidden, "no_permission", "Your role in this team cannot connect this site.")
		return
	}
	if view.Outcome != req.Expect || (req.Expect == "yours" && view.SiteID != req.SiteID) {
		changed(view)
		return
	}

	orgID, userID := c.GetString("organizationID"), c.GetString("userID")
	siteID, created := view.SiteID, false
	// 3. A new site, through the one function POST /sites calls (B2).
	if view.Outcome == "new" {
		site, refusal := createSite(ctx, w.DB, w.Pictures, newSite{orgID: orgID, userID: userID, domain: p.Host,
			name: wpSiteName(p.Host), timezone: req.Timezone, lenientTimezone: true, via: "wordpress"})
		if refusal != nil {
			// * The address or the team moved between the reading and the creation (another approval made the site a
			// * moment ago, the team reached its limit): read again. Still "new" means something on our side failed.
			again, err := w.wpReading(c, p)
			if err != nil || again.Outcome == "new" {
				slog.Error("wordpress connect: making the site failed", "refusal", refusal.kind, "orgID", orgID)
				unavailable()
				return
			}
			changed(again)
			return
		}
		siteID, created = site.ID, true
	}
	if w.afterSiteCreated != nil {
		w.afterSiteCreated()
	}

	// 4. Spend the request. Gone: a site made in step 3 stays, and the next attempt reads "yours" (S14).
	raw, err := w.Redis.GetDel(ctx, wpPendingKey(c.Param("id"))).Bytes()
	if errors.Is(err, redis.Nil) {
		fail(http.StatusNotFound, "request_expired", wpMsgExpired)
		return
	}
	if err != nil {
		slog.Error("wordpress connect: spending a request failed", "error", err)
		unavailable()
		return
	}
	var spent wpPending
	if err := json.Unmarshal(raw, &spent); err != nil {
		fail(http.StatusNotFound, "request_expired", wpMsgExpired)
		return
	}

	// 5. The code, bound to the site, the team, the approver, the return address and the challenge.
	code, _, err := apikey.GenerateWordPress(apikey.PrefixWordPressCode)
	if err != nil {
		unavailable()
		return
	}
	stored, _ := json.Marshal(wpCode{SiteID: siteID, OrgID: orgID, UserID: userID, Host: spent.Host,
		Return: spent.Return, CodeChallenge: spent.CodeChallenge, PluginVersion: spent.PluginVersion})
	if err := w.Redis.Set(ctx, wpCodeKey(mcpDigest(code)), stored, wpCodeTTL).Err(); err != nil {
		slog.Error("wordpress connect: storing a code failed", "error", err)
		unavailable()
		return
	}
	if created {
		wpMetric("approve", "created")
	} else {
		wpMetric("approve", "ok")
	}
	// * The parameters are pulse_code and pulse_state, never the bare OAuth names, so no other plugin that reads code
	// * or state on an admin page reacts to them (S5). The return's raw query is exactly page=pulse-analytics.
	c.JSON(http.StatusOK, gin.H{"redirect": spent.Return + "&pulse_code=" + code + "&pulse_state=" + spent.State,
		"created": created})
}

// ---------- a site's connections, as its team sees them (B8; R216: the API ships now, the row after its round) ---

// siteConnectionView is one live connection as the site's settings will list it.
type siteConnectionView struct {
	ID            string     `json:"id"`
	Platform      string     `json:"platform"`
	Host          string     `json:"host"`
	CreatedAt     time.Time  `json:"created_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	PluginVersion *string    `json:"plugin_version"`
}

// ListSiteConnectionsHandler is GET /api/v1/sites/:id/connections: the site's live connections, newest first. Mounted
// behind integrations.manage; the site must be the session team's.
func ListSiteConnectionsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		conns, err := db.ListLiveSiteConnections(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("site connections: list failed", "error", err, "site_id", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "server_error", "message": "Could not load the connections. Try again."})
			return
		}
		out := make([]siteConnectionView, 0, len(conns))
		for _, sc := range conns {
			out = append(out, siteConnectionView{ID: sc.ID, Platform: sc.Platform, Host: sc.Host,
				CreatedAt: sc.CreatedAt, LastUsedAt: sc.LastUsedAt, PluginVersion: sc.PluginVersion})
		}
		c.JSON(http.StatusOK, gin.H{"connections": out})
	}
}

// DeleteSiteConnectionHandler is DELETE /api/v1/sites/:id/connections/:connection_id: ends one live connection of the
// site (reason user) and writes wordpress_disconnected with the person as its actor. The plugin's next status read
// answers 401 and its page says "Disconnected in Pulse"; its tag keeps printing (R212).
func DeleteSiteConnectionHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		notFound := func() {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found", "message": "This connection does not exist or has already ended."})
		}
		connectionID := c.Param("connection_id")
		if _, err := uuid.Parse(connectionID); err != nil {
			notFound()
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		r, err := db.RevokeSiteConnection(c.Request.Context(), siteID, connectionID, database.SiteConnectionRevokedByUser)
		if errors.Is(err, database.ErrSiteConnectionNotFound) {
			notFound()
			return
		}
		if err != nil {
			slog.Error("site connections: revoke failed", "error", err, "site_id", siteID, "connection_id", connectionID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "server_error", "message": "Could not end the connection. Try again."})
			return
		}
		actor := c.GetString("userID")
		var actorPtr *string
		if actor != "" {
			actorPtr = &actor
		}
		auditSiteConnection(c.Request.Context(), db, r.OrganizationID, actorPtr, "wordpress_disconnected", map[string]string{
			"site_id": r.SiteID, "domain": r.Domain, "connection_id": r.ID, "reason": r.Reason})
		c.Status(http.StatusNoContent)
	}
}
