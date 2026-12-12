package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/ga4"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/matomo"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// * Connected (pull) imports' routes (PULSE-117, M10; design
// * an internal note §3.12m10 "Routes", amended by §3.12c
// * amendment 3): a source whose adapter is registered here mounts its routes with the import surface,
// * through MountDataImportSurface — there is no per-source gate for any source but GA4 (its beta).
// *
// *   POST /sites/:id/data-imports/matomo/connect    {base_url, token[, import_id]}  integrations.manage
// *   GET  /sites/:id/data-imports/matomo/properties ?import_id=…                    any member
// *   POST /sites/:id/data-imports/:importId/confirm {property_id[, event_map]}      integrations.manage
// *   POST /sites/:id/data-imports/:importId/events-preview {property_id}           integrations.manage
// *
// * plus the shared GET and DELETE of /sites/:id/data-imports/:importId, which serve a connected import
// * of a registered source beside an upload. Each resolves :importId SCOPED TO THE SITE (M2-f).

// pullRouteBudget bounds the calls a connect, a property list or a confirm makes to the customer's
// server: under the API server's 30 s WriteTimeout, so a slow Matomo ends in a named error rather than
// a connection the server has already given up on.
const pullRouteBudget = 25 * time.Second

// The codes the pull routes add to §3.8's vocabulary beside the connect form's (matomo.Code*).
const (
	// codeInvalidRequest: a body the route does not accept (unknown field, wrong type, a field missing).
	codeInvalidRequest = "invalid_request"
	// codePropertyNotFound: a property the stored (or new) token cannot see.
	codePropertyNotFound = "property_not_found"
	// codeOtherInstance: a reconnect of a planned import with a token for a different Matomo.
	codeOtherInstance = "matomo_other_instance"
)

// pullErrorStatus is each adapter code's status and sentence (§3.12m10 "Error codes this source adds",
// in the house voice: outcome first, never the source's raw text as the sentence).
//
// 🔴 NEVER 401. A 401 from this API means the caller's PULSE session is gone: the frontend's client
// answers one by refreshing the session and re-sending the request (lib/api/client.ts), which would
// re-send the pasted token to the customer's server and report "session expired". A token Matomo
// refuses is the request's content being wrong — 422.
var pullErrorStatus = map[string]struct {
	status  int
	message string
}{
	matomo.CodeBadURL:                {http.StatusBadRequest, "That doesn't look like a Matomo address. Enter it as https://yourmatomo.example.com."},
	matomo.CodeNotMatomo:             {http.StatusUnprocessableEntity, "Pulse can't find Matomo at this address. Check the URL and try again."},
	matomo.CodePrivateAddress:        {http.StatusUnprocessableEntity, "That address isn't reachable from the internet. Enter the public URL your Matomo is served at."},
	matomo.CodeBadPort:               {http.StatusUnprocessableEntity, "Matomo must be reachable at a normal https:// address, not a custom port."},
	matomo.CodeBadToken:              {http.StatusUnprocessableEntity, "Pulse can't sign in with this token. Check that you copied it in full and that it's still active in Matomo."},
	matomo.CodeBadSourceTimezone:     {http.StatusUnprocessableEntity, "This Matomo site's timezone is an offset Pulse can't read. Give it a named timezone in Matomo, then try again."},
	dataimport.CodeNoProperties:      {http.StatusUnprocessableEntity, "This token can't see any site in Matomo. Create a token for a user with View access to the site you want to import."},
	dataimport.CodeNoDataInRange:     {http.StatusUnprocessableEntity, "Matomo has no visits for this site on the days Pulse can import."},
	dataimport.CodeReconnectRequired: {http.StatusUnprocessableEntity, "Pulse can't sign in to Matomo with the token this import holds. Connect again with a new token."},
	dataimport.CodeSourceUnavailable: {http.StatusBadGateway, "Matomo didn't answer as expected. Try again in a few minutes."},
	upload.CodeNativeOverlap:         {http.StatusUnprocessableEntity, "The range reaches a day Pulse has measured."},
	codePropertyNotFound:             {http.StatusUnprocessableEntity, "This token can't see that Matomo site."},
}

// pullRoutes is the route set for the connected sources registered here.
type pullRoutes struct {
	*dataImportRoutes
	pull *dataimport.Pull
	// matomo is Matomo's adapter as a key connector, nil when it is not registered.
	matomo dataimport.KeyConnector
	// ga4 is GA4's adapter, nil unless it is registered and its Google client is configured. Its routes
	// are open only to organisations in the ga4-import beta (M5-i).
	ga4 *ga4.Adapter
}

// mountPullRoutes registers the pull routes for the sources registered here and returns their names;
// nothing when none is (a nil registry included).
func (h *dataImportRoutes) mountPullRoutes(g *gin.RouterGroup, rdb *redis.Client,
	requirePerm func(permissions.Permission) gin.HandlerFunc) []string {
	p := &pullRoutes{dataImportRoutes: h}
	var mounted []string
	if a, ok := h.registry.Get(sourceid.Matomo); ok {
		kc, isConnector := a.(dataimport.KeyConnector)
		_, isLister := a.(dataimport.PropertyLister)
		if isConnector && isLister {
			p.matomo = kc
			mounted = append(mounted, sourceid.Matomo)
		}
	}
	// * GA4 (PULSE-140, M5-i): its routes are a per-organisation beta, the ga4-import flag in Unleash,
	// * closed on the server (RequireFeature answers the router's 404 to every other team) and not only
	// * hidden in the frontend, because Google's 100-user cap on an unverified scope is one-way. They are
	// * registered when GA4's Google client is configured (always in production and staging).
	if a, ok := h.registry.Get(sourceid.GA4); ok && h.cfg.GA4ClientConfigured() {
		if ga, isGA4 := a.(*ga4.Adapter); isGA4 {
			p.ga4 = ga
			mounted = append(mounted, sourceid.GA4)
		}
	}
	// * The shared confirm and events preview serve a GA4 import that exists whatever the flag says
	// * (the adapter stays registered so it can finish), so they mount for any registered pull source.
	if len(mounted) == 0 && !h.anyPullSourceRegistered() {
		return nil
	}
	p.pull = dataimport.NewPull(h.db, h.cfg.EncryptionKey, h.registry)
	// * Every one of these calls the customer's server: the expensive tier, per endpoint.
	limit := TieredRateLimitMiddleware(rdb, h.cfg, "expensive")
	if p.matomo != nil {
		g.POST("/sites/:id/data-imports/matomo/connect", limit, requirePerm(permissions.IntegrationsManage), p.connectMatomo)
		g.GET("/sites/:id/data-imports/matomo/properties", limit, p.listMatomoProperties)
	}
	if p.ga4 != nil {
		// * The beta check comes first, so a team outside it gets the router's 404 and never the rate
		// * limiter's 429 or the permission check's 403.
		beta := RequireFeature(h.flags, features.GA4Import)
		g.POST("/sites/:id/data-imports/ga4/auth-url", beta, TieredRateLimitMiddleware(rdb, h.cfg, "standard"),
			requirePerm(permissions.IntegrationsManage), p.ga4AuthURL)
		g.POST("/sites/:id/data-imports/:importId/ga4/property", beta, limit, requirePerm(permissions.IntegrationsManage), p.ga4ResolveProperty)
		g.POST("/sites/:id/data-imports/:importId/ga4/hostnames", beta, limit, requirePerm(permissions.IntegrationsManage), p.ga4Hostnames)
		g.POST("/sites/:id/data-imports/:importId/ga4/plan-preview", beta, limit, requirePerm(permissions.IntegrationsManage), p.ga4PlanPreview)
	}
	g.POST("/sites/:id/data-imports/:importId/confirm", limit, requirePerm(permissions.IntegrationsManage), p.confirmProperty)
	g.POST("/sites/:id/data-imports/:importId/events-preview", limit, requirePerm(permissions.IntegrationsManage), p.previewEvents)
	return mounted
}

// siteServedImport resolves :importId SCOPED TO THE SITE (M2-f) for the routes every import kind
// shares: an upload, or a connected import whose source has an adapter here, not cancelled. Anything
// else — another site's id, an unknown one, a connected source this process cannot run — is a 404.
func (h *dataImportRoutes) siteServedImport(c *gin.Context, site *database.Site) *database.DataImport {
	importID := c.Param("importId")
	if _, err := uuid.Parse(importID); err != nil {
		importNotFound(c)
		return nil
	}
	imp, err := h.db.GetSiteDataImportByID(c.Request.Context(), importID, site.ID)
	if err != nil {
		importInternal(c, "failed to load an import", err, site.ID)
		return nil
	}
	if imp == nil || imp.Status == database.DataImportCancelled {
		importNotFound(c)
		return nil
	}
	if !sourceid.IsUploadKind(imp.Kind) {
		if _, ok := h.registry.Get(imp.Source); !ok {
			importNotFound(c)
			return nil
		}
	}
	return imp
}

// pullError answers an adapter's or the Pull service's error with its code, status and sentence, and
// the source's own message as `detail` where the adapter vouched for it (dataimport.SourceDetail).
func pullError(c *gin.Context, err error, siteID string) {
	pullSourceError(c, sourceid.Matomo, err, siteID)
}

// pullSourceError is pullError for a named source: GA4's codes and sentences name Google Analytics,
// never Matomo. A quota wait (a Google 429 while planning) is 503 quota_waiting with when it lifts.
func pullSourceError(c *gin.Context, source string, err error, siteID string) {
	var we *dataimport.WaitError
	if errors.As(err, &we) {
		importError(c, http.StatusServiceUnavailable, dataimport.CodeQuotaWaiting,
			"Google Analytics asked Pulse to wait so your own reports stay usable. Try again after the time given.",
			gin.H{"wait_until": we.Until.UTC()})
		return
	}
	var te *dataimport.TerminalError
	code := dataimport.CodeSourceUnavailable
	if errors.As(err, &te) && te.Code != "" {
		code = te.Code
	}
	switch {
	case errors.Is(err, dataimport.ErrUnknownProperty):
		code = codePropertyNotFound
	case errors.Is(err, database.ErrDataImportNativeOverlap):
		code = upload.CodeNativeOverlap
	case errors.Is(err, database.ErrDataImportStale):
		importError(c, http.StatusConflict, upload.CodeImportNotActive, "This import can't take that step now. Fetch its status and carry on from there.", nil)
		return
	}
	statuses := pullErrorStatus
	if source == sourceid.GA4 {
		statuses = ga4ErrorStatus
	}
	e, known := statuses[code]
	if !known {
		e = statuses[dataimport.CodeSourceUnavailable]
		code = dataimport.CodeSourceUnavailable
	}
	if e.status >= 500 {
		// * The cause names the customer's server's failure and never the token: an adapter puts no
		// * credential in an error (dataimport.Job).
		slog.Warn("data import: a connected source failed a member request", "site_id", siteID, "code", code, "error", err)
	}
	var extra gin.H
	if detail := dataimport.DetailOf(err); detail != "" {
		extra = gin.H{"detail": detail}
	}
	importError(c, e.status, code, e.message, extra)
}

// connectRequest is POST …/matomo/connect's body. import_id reconnects an existing import in place.
type connectRequest struct {
	BaseURL  *string `json:"base_url"`
	Token    *string `json:"token"`
	ImportID *string `json:"import_id"`
}

// connectMatomo is POST /sites/:id/data-imports/matomo/connect (M10-b): the address and the token are
// checked against the customer's Matomo before anything is stored — Connect IS the test — then the
// token is sealed and the import created awaiting its property (201), or, with import_id, stored on
// that import in place, which resumes it if it had failed (200). A connect without import_id makes a
// new import, so it first waits for the site's first visit (refuseBeforeFirstVisit), before Matomo is
// called; a reconnect does not.
func (p *pullRoutes) connectMatomo(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	var req connectRequest
	if !decodeImportBody(c, &req, codeInvalidRequest) {
		return
	}
	if req.ImportID == nil && p.refuseBeforeFirstVisit(c, site) {
		return
	}
	if req.BaseURL == nil || req.Token == nil {
		importError(c, http.StatusBadRequest, codeInvalidRequest, "base_url and token are required", nil)
		return
	}
	token := strings.TrimSpace(*req.Token)
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()

	var existing *database.DataImport
	if req.ImportID != nil {
		if _, err := uuid.Parse(*req.ImportID); err != nil {
			importNotFound(c)
			return
		}
		imp, err := p.db.GetSiteDataImportByID(ctx, *req.ImportID, site.ID)
		if err != nil {
			importInternal(c, "failed to load an import", err, site.ID)
			return
		}
		if imp == nil || imp.Status == database.DataImportCancelled || imp.Source != sourceid.Matomo {
			importNotFound(c)
			return
		}
		if imp.Status == database.DataImportCompleted {
			importError(c, http.StatusConflict, upload.CodeImportNotActive, "This import has finished: there is nothing to reconnect.", nil)
			return
		}
		existing = imp
	} else if cur, err := p.db.GetSiteDataImport(ctx, site.ID); err != nil {
		importInternal(c, "failed to load the site's import", err, site.ID)
		return
	} else if cur != nil {
		p.importExists(c, cur.ID)
		return
	}

	conn, err := p.matomo.Connect(ctx, *req.BaseURL, []byte(token))
	if err != nil {
		pullError(c, err, site.ID)
		return
	}
	if existing != nil && existing.SourcePropertyID != nil {
		// * A planned import reads one site of one Matomo: a token for another instance, or one that
		// * cannot see that site, would fail it again at its next step.
		if baseURLOf(conn.Options) != baseURLOf(existing.SourceOptions) {
			importError(c, http.StatusConflict, codeOtherInstance,
				"This import reads from a different Matomo. Connect with a token from the same Matomo, or delete this import and start again.", nil)
			return
		}
		if !hasProperty(conn.Properties, *existing.SourcePropertyID) {
			pullError(c, dataimport.ErrUnknownProperty, site.ID)
			return
		}
	}
	sealed, err := dataimport.SealCredential(p.cfg.EncryptionKey, []byte(token))
	if err != nil {
		importInternal(c, "failed to seal a credential", err, site.ID)
		return
	}
	actor := actingUser(c)

	if existing != nil {
		imp, err := p.db.ReconnectDataImport(ctx, existing.ID, site.ID, sealed, conn.Options, actor)
		if err != nil {
			if errors.Is(err, database.ErrDataImportStale) {
				pullError(c, err, site.ID)
				return
			}
			importInternal(c, "failed to reconnect an import", err, site.ID)
			return
		}
		auditDataImport(c, p.db, site, dataimport.AuditReconnected, imp, map[string]any{"previous_status": existing.Status})
		c.JSON(http.StatusOK, statusObject(imp, site.ImportThrough))
		return
	}
	imp, err := p.db.CreateDataImport(ctx, database.NewDataImport{
		SiteID: site.ID, Source: sourceid.Matomo, ConnectedByUserID: actor, EncryptedCredential: sealed, SourceOptions: conn.Options,
	})
	if errors.Is(err, database.ErrDataImportExists) {
		cur, lookupErr := p.db.GetSiteDataImport(ctx, site.ID)
		if lookupErr != nil || cur == nil {
			importInternal(c, "failed to load the import that won the race", lookupErr, site.ID)
			return
		}
		p.importExists(c, cur.ID)
		return
	}
	if err != nil {
		importInternal(c, "failed to create a connected import", err, site.ID)
		return
	}
	// * No base URL in the payload: an operator reading the audit log by default learns which tool, not
	// * where the customer runs it (M10-b step 5, GA4's account-address precedent).
	auditDataImport(c, p.db, site, dataimport.AuditConnected, imp, nil)
	c.JSON(http.StatusCreated, statusObject(imp, nil))
}

// matomoProperty is one site in the picker.
type matomoProperty struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MainURL  string `json:"main_url"`
	Timezone string `json:"timezone"`
}

// listMatomoProperties is GET /sites/:id/data-imports/matomo/properties?import_id=… (M10-c): the sites
// the import's stored token can see, and the one whose address matches the Pulse site's domain, if
// exactly one does. The import must be this site's, awaiting its property.
func (p *pullRoutes) listMatomoProperties(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	id := c.Query("import_id")
	if _, err := uuid.Parse(id); err != nil {
		importNotFound(c)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	imp, err := p.db.GetSiteDataImportByID(ctx, id, site.ID)
	if err != nil {
		importInternal(c, "failed to load an import", err, site.ID)
		return
	}
	if imp == nil || imp.Status == database.DataImportCancelled || imp.Source != sourceid.Matomo {
		importNotFound(c)
		return
	}
	if imp.Status != database.DataImportAwaitingProperty {
		importError(c, http.StatusConflict, upload.CodeImportNotActive, "This import already has its site.", nil)
		return
	}
	props, err := p.pull.Properties(ctx, imp)
	if err != nil {
		pullError(c, err, site.ID)
		return
	}
	out := make([]matomoProperty, 0, len(props))
	var suggested *string
	matches := 0
	for _, pr := range props {
		out = append(out, matomoProperty{ID: pr.ID, Name: pr.Name, MainURL: pr.URL, Timezone: pr.Timezone})
		if sameHost(pr.URL, site.Domain) {
			matches++
			idCopy := pr.ID
			suggested = &idCopy
		}
	}
	if matches != 1 {
		suggested = nil
	}
	c.JSON(http.StatusOK, gin.H{"properties": out, "suggested_id": suggested})
}

// confirmRequest is POST …/:importId/confirm's body. event_map is optional (PULSE-120 M12,
// §3.12m12b.5): the customer's mapping of the preview's source events, validated as an upload's;
// absent or null, the import reads no events.
type confirmRequest struct {
	PropertyID *string             `json:"property_id"`
	EventMap   *map[string]*string `json:"event_map"`
	// StreamIDs and Hostnames are GA4's choice beyond the property (M5-d), required for a GA4 import and
	// refused for any other.
	StreamIDs *[]string `json:"stream_ids"`
	Hostnames *[]string `json:"hostnames"`
}

// previewRequest is POST …/:importId/events-preview's body.
type previewRequest struct {
	PropertyID *string `json:"property_id"`
}

// previewEvent is one row of the events preview.
type previewEvent struct {
	SourceName string `json:"source_name"`
	Count      int64  `json:"count"`
}

// previewEvents is POST /sites/:id/data-imports/:importId/events-preview (PULSE-120 M12,
// §3.12m12b.5): the source events the property counted over the range confirming it would plan, most
// counted first, at most 10,000 — the confirm step's mapping reads them, because a pulled source's
// event names are not in the browser. Confirm's guards and errors, and nothing is stored.
func (p *pullRoutes) previewEvents(c *gin.Context) {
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
	if sourceid.IsUploadKind(imp.Kind) {
		importNotFound(c)
		return
	}
	if imp.Status != database.DataImportAwaitingProperty {
		pullError(c, database.ErrDataImportStale, site.ID)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	events, err := p.pull.EventsPreview(ctx, imp, site, *req.PropertyID)
	if errors.Is(err, dataimport.ErrNotAPullImport) {
		importNotFound(c)
		return
	}
	if err != nil {
		pullSourceError(c, imp.Source, err, site.ID)
		return
	}
	out := make([]previewEvent, len(events))
	for i, e := range events {
		out[i] = previewEvent{SourceName: e.SourceName, Count: e.Count}
	}
	c.JSON(http.StatusOK, gin.H{"events": out})
}

// confirmProperty is POST /sites/:id/data-imports/:importId/confirm (M10-d): the property is looked up
// again with the stored token, the adapter plans the range, and the plan is stored through
// StoreDataImportPlan's guards — the import is pending and the worker takes it. 200 with the status.
// Confirming is what starts a connected import, so an import awaiting its property waits for the
// site's first visit here too (refuseBeforeFirstVisit), before the source is read.
func (p *pullRoutes) confirmProperty(c *gin.Context) {
	site := p.importSite(c)
	if site == nil {
		return
	}
	imp := p.siteServedImport(c, site)
	if imp == nil {
		return
	}
	var req confirmRequest
	if !decodeImportBody(c, &req, codeInvalidRequest) {
		return
	}
	if req.PropertyID == nil || *req.PropertyID == "" {
		importError(c, http.StatusBadRequest, codeInvalidRequest, "property_id is required", nil)
		return
	}
	if sourceid.IsUploadKind(imp.Kind) {
		importNotFound(c)
		return
	}
	if imp.Status != database.DataImportAwaitingProperty {
		pullError(c, database.ErrDataImportStale, site.ID)
		return
	}
	if p.refuseBeforeFirstVisit(c, site) {
		return
	}
	var selection json.RawMessage
	if imp.Source == sourceid.GA4 {
		if req.StreamIDs == nil || req.Hostnames == nil {
			importError(c, http.StatusBadRequest, codeInvalidRequest, "stream_ids and hostnames are required", nil)
			return
		}
		b, err := json.Marshal(ga4.Selection{StreamIDs: *req.StreamIDs, Hostnames: *req.Hostnames})
		if err != nil {
			importInternal(c, "failed to encode a selection", err, site.ID)
			return
		}
		selection = b
	} else if req.StreamIDs != nil || req.Hostnames != nil {
		importError(c, http.StatusBadRequest, codeInvalidRequest, "stream_ids and hostnames are for a Google Analytics import only", nil)
		return
	}
	var eventMap json.RawMessage
	if req.EventMap != nil {
		m, r := upload.ValidateEventMap(*req.EventMap)
		if r != nil {
			importRefusal(c, r)
			return
		}
		b, err := json.Marshal(m)
		if err != nil {
			importInternal(c, "failed to encode an event map", err, site.ID)
			return
		}
		eventMap = b
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), pullRouteBudget)
	defer cancel()
	planned, _, err := p.pull.ConfirmSelected(ctx, imp, site, *req.PropertyID, eventMap, selection)
	if errors.Is(err, dataimport.ErrNotAPullImport) {
		importNotFound(c)
		return
	}
	if err != nil {
		pullSourceError(c, imp.Source, err, site.ID)
		return
	}
	extra := map[string]any{}
	if planned.RangeStart != nil && planned.RangeEnd != nil {
		extra["range_start"] = planned.RangeStart.Format(time.DateOnly)
		extra["range_end"] = planned.RangeEnd.Format(time.DateOnly)
	}
	if planned.StepsTotal != nil {
		extra["steps"] = *planned.StepsTotal
	}
	auditDataImport(c, p.db, site, dataimport.AuditStarted, planned, extra)
	c.JSON(http.StatusOK, statusObject(planned, site.ImportThrough))
}

// actingUser is the session's user id, nil when there is none.
func actingUser(c *gin.Context) *string {
	if uid, ok := c.Get("userID"); ok {
		if s, ok := uid.(string); ok && s != "" {
			return &s
		}
	}
	return nil
}

// baseURLOf is the base URL a connected import's source options name.
func baseURLOf(options json.RawMessage) string {
	var o struct {
		BaseURL string `json:"base_url"`
	}
	_ = json.Unmarshal(options, &o)
	return o.BaseURL
}

func hasProperty(props []dataimport.Property, id string) bool {
	for _, p := range props {
		if p.ID == id {
			return true
		}
	}
	return false
}

// sameHost reports whether a source's address is the Pulse site's domain, "www." and case aside —
// GA4's default-stream heuristic for Matomo's thinner API (M10-c).
func sameHost(address, domain string) bool {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Hostname() == "" {
		return false
	}
	norm := func(h string) string { return strings.TrimPrefix(strings.ToLower(strings.TrimSuffix(h, ".")), "www.") }
	return domain != "" && norm(u.Hostname()) == norm(domain)
}
