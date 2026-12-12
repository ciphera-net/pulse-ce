package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/ga4"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/safelog"
)

// * GA4's routes (PULSE-140, M5-b/c/d; design §3.12m5), a per-organisation beta since OPS-27: the
// * ga4-import flag in Unleash closes each of them to every team outside it with the router's own 404
// * (RequireFeature on the member routes, the verified state's organisation on the callback), so they
// * are closed on the server, not hidden in the frontend:
// *
// *   POST /sites/:id/data-imports/ga4/auth-url               {import_id?}                  integrations.manage
// *   POST /sites/:id/data-imports/:importId/ga4/property     {}                            integrations.manage
// *   POST /sites/:id/data-imports/:importId/ga4/plan-preview {property_id, stream_ids, hostnames} integrations.manage
// *   POST /sites/:id/data-imports/:importId/ga4/hostnames    {property_id}                 integrations.manage
// *   GET  /api/v1/integrations/ga4/callback                  ?code&state (Google's redirect) PUBLIC
// *
// * plus the shared confirm (which takes stream_ids and hostnames for GA4), events preview, status and
// * delete. The callback is public because Google redirects the browser to it; its ONLY input is the
// * verified state, and every redirect it answers is FrontendURL plus a fixed path and a fixed code.

// ga4CallbackPath is the OAuth redirect URI's fixed path (§3.9), appended to PulseAppURL.
const ga4CallbackPath = "/api/v1/integrations/ga4/callback"

// ga4StateTTL is how long a consent screen may stay open.
const ga4StateTTL = 10 * time.Minute

// ga4Scopes are the scopes a GA4 import asks for: read-only Analytics, and who the account is (the
// subject that tells a reconnect by another account apart, and the address shown on the row).
var ga4Scopes = []string{googleoauth.ScopeAnalyticsReadonly, "openid", "email"}

// The callback's redirect codes: the ONLY values of ?ga4= the frontend receives. Fixed literals.
const (
	ga4Connected        = "connected"
	ga4Reconnected      = "reconnected"
	ga4Denied           = "denied"
	ga4NoRefreshToken   = "no_refresh_token"
	ga4InvalidState     = "invalid_state"
	ga4Forbidden        = "forbidden"
	ga4ImportExists     = "import_exists"
	ga4ImportNotActive  = "import_not_active"
	ga4PropertyNotFound = "property_not_found"
	ga4Error            = "error"
	// ga4FirstVisitRequired: a new import for a site Pulse has counted no visit from, for a team with the setup
	// flow's beta (importWaitsForFirstVisit). The member routes' code, so the two never differ.
	ga4FirstVisitRequired = upload.CodeFirstVisitRequired
)

// ga4ImportState is the OAuth state: an HS256 JWT under JWT_SECRET with its own audience, 10 minutes.
// ImportID is set only for a reconnect.
type ga4ImportState struct {
	SiteID   string `json:"site_id"`
	OrgID    string `json:"org_id"`
	UserID   string `json:"user_id"`
	ImportID string `json:"import_id,omitempty"`
	jwt.RegisteredClaims
}

// ga4ErrorStatus is each code's status and sentence on GA4's member routes (NEVER 401: see
// pullErrorStatus).
var ga4ErrorStatus = map[string]struct {
	status  int
	message string
}{
	dataimport.CodeNoProperties:        {http.StatusUnprocessableEntity, "This Google account can't see any Google Analytics 4 property."},
	dataimport.CodeNoWebStream:         {http.StatusUnprocessableEntity, "This property has no web data stream, so it holds no website history to import."},
	dataimport.CodeNoDataInRange:       {http.StatusUnprocessableEntity, "Google Analytics has no data for this property on the days Pulse can import."},
	dataimport.CodeReconnectRequired:   {http.StatusUnprocessableEntity, "Pulse can no longer read Google Analytics with this connection. Connect again."},
	dataimport.CodeUserMetricsDisabled: {http.StatusUnprocessableEntity, "This property has user metrics turned off in Google Analytics. Turn them on, then try again."},
	dataimport.CodeSourceUnavailable:   {http.StatusBadGateway, "Google Analytics didn't answer as expected. Try again in a few minutes."},
	ga4.CodeReportIncompatible:         {http.StatusUnprocessableEntity, "Google Analytics can't produce a report Pulse needs for this property."},
	ga4.CodeStreamNotFound:             {http.StatusUnprocessableEntity, "That isn't one of this property's web data streams."},
	ga4.CodeInvalidSelection:           {http.StatusBadRequest, "Choose at least one web data stream and one hostname."},
	ga4.CodeBadSourceTimezone:          {http.StatusUnprocessableEntity, "This property's reporting timezone isn't one Pulse can read."},
	upload.CodeNativeOverlap:           {http.StatusUnprocessableEntity, "The range reaches a day Pulse has measured."},
	codePropertyNotFound:               {http.StatusUnprocessableEntity, "This Google account can't see that property."},
	ga4.CodeNoMatchingProperty: {http.StatusUnprocessableEntity,
		"None of this Google account's Google Analytics properties has a web data stream for this site's domain. Use another Google account, or add the domain to a web data stream."},
	ga4.CodeSeveralMatchingProperties: {http.StatusUnprocessableEntity,
		"More than one of this Google account's Google Analytics properties has a web data stream for this site's domain, so Pulse can't tell which to import."},
	dataimport.CodePropertyMismatch: {http.StatusUnprocessableEntity, "That isn't the property Pulse found for this site. Start the import again."},
}

// ga4RedirectURI is the OAuth redirect URI: PulseAppURL and the fixed path, never the request's host.
func ga4RedirectURI(cfg *config.Config) string {
	return strings.TrimRight(cfg.PulseAppURL, "/") + ga4CallbackPath
}

// anyPullSourceRegistered reports whether any pull adapter is registered here.
func (h *dataImportRoutes) anyPullSourceRegistered() bool {
	return len(h.registry.Sources()) > 0
}

type ga4AuthURLRequest struct {
	ImportID *string `json:"import_id"`
}

// ga4AuthURL is POST /sites/:id/data-imports/ga4/auth-url (M5-b): the consent URL, with a state naming
// the site, the organization, the caller and — for a reconnect — the import. A site that already has
// an import is refused here, before the person is sent to Google, and so is a new import that must
// wait for the site's first visit (refuseBeforeFirstVisit); a reconnect does not wait.
func (p *pullRoutes) ga4AuthURL(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	var req ga4AuthURLRequest
	if !decodeImportBody(c, &req, codeInvalidRequest) {
		return
	}
	if req.ImportID == nil && p.refuseBeforeFirstVisit(c, site) {
		return
	}
	if !p.ga4.OAuth().Configured() {
		importError(c, http.StatusServiceUnavailable, "not_configured", "Google Analytics import is not configured.", nil)
		return
	}
	ctx := c.Request.Context()
	importID := ""
	if req.ImportID != nil {
		imp, ok := p.ga4Import(c, site, *req.ImportID)
		if !ok {
			return
		}
		importID = imp.ID
	} else if cur, err := p.db.GetSiteDataImport(ctx, site.ID); err != nil {
		importInternal(c, "failed to load the site's import", err, site.ID)
		return
	} else if cur != nil {
		p.importExists(c, cur.ID)
		return
	}
	org, _ := c.Get("organizationID")
	orgID, _ := org.(string)
	user := actingUser(c)
	if user == nil || orgID == "" {
		importError(c, http.StatusForbidden, "forbidden", "A signed-in member must start the connection.", nil)
		return
	}
	now := time.Now()
	state, err := jwt.NewWithClaims(jwt.SigningMethodHS256, ga4ImportState{
		SiteID: site.ID, OrgID: orgID, UserID: *user, ImportID: importID,
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{AudienceGA4ImportState},
			ExpiresAt: jwt.NewNumericDate(now.Add(ga4StateTTL)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}).SignedString([]byte(p.cfg.JWTSecret))
	if err != nil {
		importInternal(c, "failed to sign a GA4 state", err, site.ID)
		return
	}
	c.JSON(http.StatusOK, gin.H{"url": p.ga4.OAuth().AuthCodeURL(ga4RedirectURI(p.cfg), state, ga4Scopes)})
}

// ga4Import resolves a GA4 import of this site that can still be reconnected or listed: 404 for
// anything else, 409 once it has finished.
func (p *pullRoutes) ga4Import(c *gin.Context, site *database.Site, id string) (*database.DataImport, bool) {
	if _, err := uuid.Parse(id); err != nil {
		importNotFound(c)
		return nil, false
	}
	imp, err := p.db.GetSiteDataImportByID(c.Request.Context(), id, site.ID)
	if err != nil {
		importInternal(c, "failed to load an import", err, site.ID)
		return nil, false
	}
	if imp == nil || imp.Status == database.DataImportCancelled || imp.Source != sourceid.GA4 {
		importNotFound(c)
		return nil, false
	}
	if imp.Status == database.DataImportCompleted {
		importError(c, http.StatusConflict, upload.CodeImportNotActive, "This import has finished: there is nothing to reconnect.", nil)
		return nil, false
	}
	return imp, true
}

// ga4ResolveProperty is POST /sites/:id/data-imports/:importId/ga4/property (ruling 29-09-2026,
// replacing M5-c's picker): the property the SERVER chooses for the site — the one whose web stream is
// the site's domain or its www. variant — as {property_id, name, stream_host}. None, or several, is a
// 422 naming the web-stream hosts found (no_matching_property, several_matching_properties). Nothing is
// stored: the import stays awaiting_property, so a reconnect with another Google account can fix it,
// and confirm resolves again rather than trusting the id it is sent.
func (p *pullRoutes) ga4ResolveProperty(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	imp := p.siteServedImport(c, site)
	if imp == nil {
		return
	}
	var req struct{}
	if !decodeImportBody(c, &req, codeInvalidRequest) {
		return
	}
	if imp.Source != sourceid.GA4 {
		importNotFound(c)
		return
	}
	if imp.Status != database.DataImportAwaitingProperty {
		importError(c, http.StatusConflict, upload.CodeImportNotActive, "This import already has its property.", nil)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	prop, err := p.pull.ResolveProperty(ctx, imp, site)
	if errors.Is(err, dataimport.ErrNotAPullImport) {
		importNotFound(c)
		return
	}
	if err != nil {
		pullSourceError(c, sourceid.GA4, err, site.ID)
		return
	}
	// * stream_ids: the matched property's WEB streams, which confirm (and plan-preview) require.
	ids := make([]string, 0, len(prop.Streams))
	for _, st := range prop.Streams {
		ids = append(ids, st.ID)
	}
	c.JSON(http.StatusOK, gin.H{"property_id": prop.ID, "name": prop.Name, "stream_host": ga4.StreamHost(prop.URL), "stream_ids": ids})
}

// ga4PlanPreviewRequest is POST …/ga4/plan-preview's body: exactly confirm's, without the event map.
type ga4PlanPreviewRequest struct {
	PropertyID *string   `json:"property_id"`
	StreamIDs  *[]string `json:"stream_ids"`
	Hostnames  *[]string `json:"hostnames"`
}

// ga4PlanPreviewTotals is the preview's "In the property" figures.
type ga4PlanPreviewTotals struct {
	Visitors  int64 `json:"visitors"`
	Visits    int64 `json:"visits"`
	Pageviews int64 `json:"pageviews"`
	Events    int64 `json:"events"`
}

// ga4PlanPreviewOut is the confirm screen's plan (state 5A). Days are on the SOURCE's calendar;
// native_start is the source-calendar day Pulse's own measurement starts, null when it has none.
type ga4PlanPreviewOut struct {
	RangeStart     string               `json:"range_start"`
	RangeEnd       string               `json:"range_end"`
	Days           int                  `json:"days"`
	SourceTimezone string               `json:"source_timezone"`
	SiteTimezone   string               `json:"site_timezone"`
	HistoryClipped bool                 `json:"history_clipped"`
	NativeStart    *string              `json:"native_start"`
	Totals         ga4PlanPreviewTotals `json:"totals"`
}

// ga4PlanPreview is POST /sites/:id/data-imports/:importId/ga4/plan-preview {property_id, stream_ids,
// hostnames}: what confirming would plan — the range (the adapter's own Plan, the code confirm runs, so
// they cannot disagree), whether the history window clipped it, the timezones, where Pulse's own
// measurement starts, and the property's totals over the range from one report. READ-ONLY: nothing is
// stored, no state changes, nothing is audited. Confirm's guards and errors (the property re-resolved
// server-side; report_incompatible, no_data_in_range, quota_waiting with wait_until, reconnect_required).
func (p *pullRoutes) ga4PlanPreview(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	imp := p.siteServedImport(c, site)
	if imp == nil {
		return
	}
	var req ga4PlanPreviewRequest
	if !decodeImportBody(c, &req, codeInvalidRequest) {
		return
	}
	if req.PropertyID == nil || *req.PropertyID == "" || req.StreamIDs == nil || req.Hostnames == nil {
		importError(c, http.StatusBadRequest, codeInvalidRequest, "property_id, stream_ids and hostnames are required", nil)
		return
	}
	if imp.Source != sourceid.GA4 {
		importNotFound(c)
		return
	}
	if imp.Status != database.DataImportAwaitingProperty {
		pullError(c, database.ErrDataImportStale, site.ID)
		return
	}
	selection, err := json.Marshal(ga4.Selection{StreamIDs: *req.StreamIDs, Hostnames: *req.Hostnames})
	if err != nil {
		importInternal(c, "failed to encode a selection", err, site.ID)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	pv, err := p.pull.PlanPreview(ctx, imp, site, *req.PropertyID, selection)
	if errors.Is(err, dataimport.ErrNotAPullImport) {
		importNotFound(c)
		return
	}
	if err != nil {
		pullSourceError(c, sourceid.GA4, err, site.ID)
		return
	}
	start, err1 := time.Parse(time.DateOnly, pv.Plan.RangeStart)
	end, err2 := time.Parse(time.DateOnly, pv.Plan.RangeEnd)
	loc, err3 := time.LoadLocation(pv.Plan.SourceTimezone)
	if err1 != nil || err2 != nil || err3 != nil {
		importInternal(c, "a plan the preview cannot read", errors.Join(err1, err2, err3), site.ID)
		return
	}
	out := ga4PlanPreviewOut{
		RangeStart: pv.Plan.RangeStart, RangeEnd: pv.Plan.RangeEnd, Days: int(end.Sub(start).Hours()/24) + 1,
		SourceTimezone: pv.Plan.SourceTimezone, SiteTimezone: upload.SiteTimezone(site), HistoryClipped: pv.Plan.HistoryClipped,
		Totals: ga4PlanPreviewTotals{Visitors: pv.Totals.Visitors, Visits: pv.Totals.Visits, Pageviews: pv.Totals.Pageviews, Events: pv.Totals.Events},
	}
	if pv.NativeStartAt != nil {
		day := pv.NativeStartAt.In(loc).Format(time.DateOnly)
		out.NativeStart = &day
	}
	c.JSON(http.StatusOK, out)
}

type ga4HostnameOut struct {
	Host      string  `json:"host"`
	Pageviews int64   `json:"pageviews"`
	Share     float64 `json:"share"`
	// Suggested marks the hostnames kept by default: the site's domain and its "www." variant (M5-d).
	Suggested bool `json:"suggested"`
}

// ga4Hostnames is POST /sites/:id/data-imports/:importId/ga4/hostnames {property_id} (M5-d): the
// hostnames the property measured over the range the plan will cover, web streams only, with their
// share of pageviews. Confirm's guards and errors; nothing is stored.
func (p *pullRoutes) ga4Hostnames(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	imp := p.siteServedImport(c, site)
	if imp == nil {
		return
	}
	var req previewRequest
	if !decodeImportBody(c, &req, codeInvalidRequest) {
		return
	}
	if req.PropertyID == nil || *req.PropertyID == "" {
		importError(c, http.StatusBadRequest, codeInvalidRequest, "property_id is required", nil)
		return
	}
	if imp.Source != sourceid.GA4 {
		importNotFound(c)
		return
	}
	if imp.Status != database.DataImportAwaitingProperty {
		pullError(c, database.ErrDataImportStale, site.ID)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	rep, err := p.pull.Hostnames(ctx, imp, site, *req.PropertyID)
	if errors.Is(err, dataimport.ErrNotAPullImport) {
		importNotFound(c)
		return
	}
	if err != nil {
		pullSourceError(c, sourceid.GA4, err, site.ID)
		return
	}
	domain := strings.TrimPrefix(strings.ToLower(strings.TrimSuffix(site.Domain, ".")), "www.")
	out := make([]ga4HostnameOut, 0, len(rep.Hosts))
	for _, h := range rep.Hosts {
		share := 0.0
		if rep.Total > 0 {
			share = float64(h.Pageviews) / float64(rep.Total)
		}
		out = append(out, ga4HostnameOut{Host: h.Host, Pageviews: h.Pageviews, Share: share,
			Suggested: domain != "" && (h.Host == domain || h.Host == "www."+domain)})
	}
	c.JSON(http.StatusOK, gin.H{"hostnames": out, "total_pageviews": rep.Total})
}

// MountGA4Callback registers GET /ga4/callback on g (the /api/v1/integrations group, public: Google
// redirects the browser to it) when the import surface can run (a usable ENCRYPTION_KEY), GA4's Google
// client is configured and its adapter is registered. Behind the data-import-disabled kill switch like
// every other import route, and open only to the ga4-import beta: the callback has no session, so the
// organisation is the one its verified state names (serve). Either closed, it answers the router's 404.
func MountGA4Callback(g *gin.RouterGroup, cfg *config.Config, flags features.Flags, db *database.Client,
	rdb *redis.Client, resolver *permissions.Resolver, registry *dataimport.Registry) bool {
	if !cfg.ImportKeyUsable() || !cfg.GA4ClientConfigured() {
		return false
	}
	a, ok := registry.Get(sourceid.GA4)
	if !ok {
		return false
	}
	adapter, ok := a.(*ga4.Adapter)
	if !ok {
		return false
	}
	h := &ga4Callback{db: db, cfg: cfg, flags: flags, resolver: resolver, adapter: adapter}
	g.GET("/ga4/callback", KillSwitchGate(flags, features.DataImportDisabled, features.FailOpen),
		TieredRateLimitMiddleware(rdb, cfg, "expensive"), h.serve)
	return true
}

type ga4Callback struct {
	db  *database.Client
	cfg *config.Config
	// flags carries the ga4-import beta, evaluated for the verified state's organisation and person.
	flags    features.Flags
	resolver *permissions.Resolver
	adapter  *ga4.Adapter
}

// land redirects to the site's Import tab with a fixed code: FrontendURL, a path built from the
// VERIFIED state's site id, and one of the ga4* literals — nothing from the request.
func (h *ga4Callback) land(c *gin.Context, siteID, code string) {
	c.Redirect(http.StatusFound, strings.TrimRight(h.cfg.FrontendURL, "/")+"/sites/"+siteID+"/settings?tab=import&ga4="+code)
}

// serve is GET /api/v1/integrations/ga4/callback (M5-b). Its only input is the verified state: the
// site, the organization, the member and the import come from it, never from the query. Then:
// Google's own error (a cancelled consent is denied); a new import that must wait for the site's
// first visit is first_visit_required, with no code exchanged; the code exchanged; no refresh token is
// no_refresh_token and analytics.readonly not granted is denied (nothing stored either way); a test
// refresh; userinfo's subject and address; the credential sealed; a new awaiting_property import, or
// — for a reconnect — the SAME row, audited with account_changed and never the address.
//
// 🔑 A refused grant is REVOKED at Google, never left standing (principle 7): no refresh token,
// analytics.readonly unticked, a member who lost integrations.manage, a reconnect with an account that
// cannot see the import's property. GA4 has its OWN Google client (ruling 29-09-2026, reversing
// D7), so a revoke here can never cut the account's Search Console connection. Google revokes the
// whole (account, GA4 client) grant by any of its tokens, so a refusal revokes only when no live import
// of the same account holds it (refuse: reference counting).
func (h *ga4Callback) serve(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	root := strings.TrimRight(h.cfg.FrontendURL, "/") + "/?ga4=" + ga4InvalidState

	claims, ok := h.verify(c.Query("state"))
	if !ok {
		c.Redirect(http.StatusFound, root)
		return
	}
	// * The beta, for the organisation the verified state names (a callback has no session): outside it
	// * the route answers as if it were not mounted, before any site is read or any code exchanged, so
	// * a grant Google issued is never stored for a team the beta does not include.
	if !h.flags.Enabled(features.GA4Import, features.Subject{UserID: claims.UserID, OrganizationID: claims.OrgID}) {
		respondAsUnmounted(c)
		return
	}
	site, err := h.db.GetSiteByID(ctx, claims.SiteID)
	if err != nil || site == nil || site.DeletedAt != nil || site.OrganizationID == nil || *site.OrganizationID != claims.OrgID {
		c.Redirect(http.StatusFound, root)
		return
	}
	if e := c.Query("error"); e != "" {
		if e == "access_denied" {
			h.land(c, site.ID, ga4Denied)
		} else {
			h.land(c, site.ID, ga4Error)
		}
		return
	}
	code := c.Query("code")
	if code == "" {
		h.land(c, site.ID, ga4Error)
		return
	}
	// * A new import waits for the site's first visit (importWaitsForFirstVisit), read from the row loaded above. The
	// * consent screen may have opened before the team had the beta, or before this rule, so the callback asks again.
	// * It answers before the code is exchanged, as the ga4-import beta does: no token is held, so there is nothing to
	// * store or revoke. A reconnect (the state names its import) does not wait.
	if claims.ImportID == "" && importWaitsForFirstVisit(h.flags, site, time.Now()) {
		h.land(c, site.ID, ga4FirstVisitRequired)
		return
	}
	oauth := h.adapter.OAuth()
	tok, err := oauth.Exchange(ctx, code, ga4RedirectURI(h.cfg))
	if err != nil {
		slog.Warn("ga4 connect: the code exchange failed", "site_id", site.ID, "error", err)
		h.land(c, site.ID, ga4Error)
		return
	}
	// * From here Google has issued a grant. Whose it is decides whether a refusal may revoke it: Google
	// * revokes the whole (account, GA4 client) grant, which another live import of the account may hold.
	who, err := oauth.UserInfo(ctx, tok.AccessToken)
	if err != nil {
		// * The account is unknown, so whether another import holds its grant is too: nothing is
		// * revoked and nothing stored.
		slog.Warn("ga4 connect: userinfo failed", "site_id", site.ID, "error", err)
		h.land(c, site.ID, ga4Error)
		return
	}
	if tok.RefreshToken == "" {
		h.refuse(ctx, site.ID, claims.ImportID, who.Sub, tok.AccessToken)
		h.land(c, site.ID, ga4NoRefreshToken)
		return
	}
	if !tok.HasScope(googleoauth.ScopeAnalyticsReadonly) {
		h.refuse(ctx, site.ID, claims.ImportID, who.Sub, tok.RefreshToken)
		h.land(c, site.ID, ga4Denied)
		return
	}
	if !h.stillAllowed(ctx, claims) {
		h.refuse(ctx, site.ID, claims.ImportID, who.Sub, tok.RefreshToken)
		h.land(c, site.ID, ga4Forbidden)
		return
	}
	// * §3.3 step 2's test refresh: a grant that cannot refresh now would fail the first step.
	refreshed, err := oauth.Refresh(ctx, tok.RefreshToken)
	if err != nil {
		slog.Warn("ga4 connect: the test refresh failed", "site_id", site.ID, "error", err)
		h.land(c, site.ID, ga4Error)
		return
	}
	plain, err := ga4.EncodeCredential(refreshed, who.Sub)
	if err != nil {
		h.land(c, site.ID, ga4Error)
		return
	}
	sealed, err := dataimport.SealCredential(h.cfg.EncryptionKey, plain)
	if err != nil {
		slog.Error("ga4 connect: failed to seal a credential", "site_id", site.ID, "error", err)
		h.land(c, site.ID, ga4Error)
		return
	}
	identity := ga4.Options{GoogleSub: who.Sub, GoogleEmail: who.Email}
	patch, _ := json.Marshal(identity)
	var label *string
	if who.Email != "" {
		label = &who.Email
	}
	user := claims.UserID
	// * The audit writer reads the actor from the context: the state's member.
	c.Set("userID", user)

	if claims.ImportID != "" {
		h.reconnect(ctx, c, site, claims.ImportID, sealed, plain, patch, identity, label, &user, refreshed.RefreshToken)
		return
	}
	if cur, err := h.db.GetSiteDataImport(ctx, site.ID); err != nil {
		h.land(c, site.ID, ga4Error)
		return
	} else if cur != nil {
		h.land(c, site.ID, ga4ImportExists)
		return
	}
	imp, err := h.db.CreateDataImport(ctx, database.NewDataImport{
		SiteID: site.ID, Source: sourceid.GA4, ConnectedByUserID: &user, SourceAccountLabel: label,
		EncryptedCredential: sealed, SourceOptions: patch,
	})
	if errors.Is(err, database.ErrDataImportExists) {
		h.land(c, site.ID, ga4ImportExists)
		return
	}
	if err != nil {
		slog.Error("ga4 connect: failed to create the import", "site_id", site.ID, "error", err)
		h.land(c, site.ID, ga4Error)
		return
	}
	// * 🔴 No address in the payload (§3.9, Limited Use): the import id, the site and the source only.
	auditDataImport(c, h.db, site, dataimport.AuditConnected, imp, nil)
	h.land(c, site.ID, ga4Connected)
}

// reconnect stores a new credential on the SAME import (M5-b). A planned import must still be readable
// by the account now connected; the audit says whether the account changed — the stored subject diffed
// against the new one — and never names either address.
func (h *ga4Callback) reconnect(ctx context.Context, c *gin.Context, site *database.Site, importID string, sealed, plain,
	patch []byte, identity ga4.Options, label *string, user *string, refreshToken string) {
	existing, err := h.db.GetSiteDataImportByID(ctx, importID, site.ID)
	if err != nil {
		h.land(c, site.ID, ga4Error)
		return
	}
	if existing == nil || existing.Source != sourceid.GA4 || existing.Status == database.DataImportCancelled ||
		existing.Status == database.DataImportCompleted {
		h.land(c, site.ID, ga4ImportNotActive)
		return
	}
	if existing.SourcePropertyID != nil {
		props, err := h.adapter.ListProperties(ctx, dataimport.Job{SiteID: site.ID, Credential: plain})
		if err != nil {
			var te *dataimport.TerminalError
			if errors.As(err, &te) && te.Code == dataimport.CodeNoProperties {
				h.land(c, site.ID, ga4PropertyNotFound)
				return
			}
			h.land(c, site.ID, ga4Error)
			return
		}
		if !hasProperty(props, *existing.SourcePropertyID) {
			// * The NEW grant is refused; the stored credential is not touched — and when it is this same
			// * account's, it holds the grant, which is then kept (reference counting).
			h.refuse(ctx, site.ID, existing.ID, identity.GoogleSub, refreshToken)
			h.land(c, site.ID, ga4PropertyNotFound)
			return
		}
	}
	previous := ga4.DecodeOptions(existing.SourceOptions)
	accountChanged := previous.GoogleSub != identity.GoogleSub
	options := mergeOptions(existing.SourceOptions, patch)
	imp, err := h.db.ReconnectDataImportAccount(ctx, existing.ID, site.ID, sealed, options, patch, label, user)
	if errors.Is(err, database.ErrDataImportStale) {
		h.land(c, site.ID, ga4ImportNotActive)
		return
	}
	if err != nil {
		slog.Error("ga4 connect: failed to reconnect an import", "site_id", site.ID, "import_id", existing.ID, "error", err)
		h.land(c, site.ID, ga4Error)
		return
	}
	auditDataImport(c, h.db, site, dataimport.AuditReconnected, imp, map[string]any{
		"previous_status": existing.Status, "account_changed": accountChanged,
	})
	h.land(c, site.ID, ga4Reconnected)
}

// refuse drops a grant the callback refuses (ruling 29-09-2026, REFERENCE COUNTING): it is
// revoked at Google only when no import — any site, any organization, this import's own row included —
// still holds a credential of the same Google account; otherwise the new tokens are discarded and the
// grant stays live for that import. Best effort: a failure is logged (never the token), and when the
// count cannot be read nothing is revoked. A kept grant is logged as an outcome with the import id and
// never the account.
func (h *ga4Callback) refuse(ctx context.Context, siteID, importID, sub, token string) {
	if token == "" || sub == "" {
		return
	}
	holders, err := h.db.CountDataImportCredentialHolders(ctx, sourceid.GA4, ga4.GrantOptionKey, sub)
	if err != nil {
		slog.Warn("ga4 connect: could not count a refused grant's holders; not revoked", "site_id", siteID, "error", err)
		return
	}
	if holders > 0 {
		if importID == "" {
			importID = "none"
		}
		safelog.Printf("ga4 connect: refused grant kept for an import that still holds it; new tokens discarded, not revoked import_id=%s site_id=%s",
			importID, siteID)
		return
	}
	if err := h.adapter.OAuth().Revoke(ctx, token); err != nil && !errors.Is(err, googleoauth.ErrTokenInvalid) {
		slog.Warn("ga4 connect: failed to revoke a refused grant", "site_id", siteID, "error", err)
	}
}

// GA4OAuthClient is the GA4 import's Google OAuth client: GA4's OWN app (GA4_GOOGLE_CLIENT_ID,
// GA4_GOOGLE_CLIENT_SECRET), never Search Console's (ruling 29-09-2026). main registers the GA4
// adapter with it.
func GA4OAuthClient(cfg *config.Config) *googleoauth.Client {
	return googleoauth.New(cfg.GA4GoogleClientID, cfg.GA4GoogleClientSecret)
}

// verify parses the state: HS256 ONLY (the method guard — not another algorithm over the same secret),
// this audience only, unexpired, and every id a uuid.
func (h *ga4Callback) verify(raw string) (*ga4ImportState, bool) {
	if raw == "" {
		return nil, false
	}
	var claims ga4ImportState
	tok, err := jwt.ParseWithClaims(raw, &claims, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return []byte(h.cfg.JWTSecret), nil
	}, jwt.WithAudience(AudienceGA4ImportState), jwt.WithExpirationRequired())
	if err != nil || !tok.Valid {
		return nil, false
	}
	for _, id := range []string{claims.SiteID, claims.OrgID, claims.UserID} {
		if _, err := uuid.Parse(id); err != nil {
			return nil, false
		}
	}
	if claims.ImportID != "" {
		if _, err := uuid.Parse(claims.ImportID); err != nil {
			return nil, false
		}
	}
	return &claims, true
}

// stillAllowed re-checks, at the callback, that the member who started the connection still holds
// integrations.manage on the site: the consent screen may have stayed open for minutes.
func (h *ga4Callback) stillAllowed(ctx context.Context, claims *ga4ImportState) bool {
	if h.resolver == nil {
		return false
	}
	roleID, err := h.db.GetMemberRoleID(ctx, claims.OrgID, claims.UserID)
	if err != nil || roleID == "" {
		return false
	}
	has, err := h.resolver.HasPermission(ctx, roleID, permissions.IntegrationsManage)
	if err != nil || !has {
		return false
	}
	scoped, err := h.resolver.IsSiteScoped(ctx, roleID)
	if err != nil {
		return false
	}
	if scoped {
		granted, err := h.db.HasSiteGrant(ctx, roleID, claims.SiteID)
		return err == nil && granted
	}
	return true
}

// mergeOptions is existing source options with patch's keys over them.
func mergeOptions(existing, patch json.RawMessage) json.RawMessage {
	out := map[string]json.RawMessage{}
	_ = json.Unmarshal(existing, &out)
	var p map[string]json.RawMessage
	_ = json.Unmarshal(patch, &p)
	for k, v := range p {
		out[k] = v
	}
	b, err := json.Marshal(out)
	if err != nil {
		return patch
	}
	return b
}
