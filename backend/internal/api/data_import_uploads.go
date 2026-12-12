package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/ga4"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/dataimport/upload"
	"github.com/ciphera/pulse-backend/internal/dataimport/vocab"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// * Uploaded imports' routes (PULSE-107; design an internal note
// * §3.12b, the wire contract M2-r). The customer's browser parses an exported file and pushes only
// * per-day aggregates here, one (step, part) at a time (D9); internal/dataimport/upload re-applies
// * every rule to them, and database.ApplyDataImportBatch writes each exactly once.

// MountDataImportSurface registers the import routes on the member API group, behind the
// data-import-disabled kill switch (internal/features): while it is engaged every route below answers
// the router's own 404 and runs nothing, and the worker stops stepping imports, so the feature stops
// without a rollout (the MountMCPSurface shape). It fails OPEN: until Unleash has answered once, the
// routes serve. It takes the `protected` group, so every route already has session auth, membership,
// CSRF and the JSON content type, and lives under /api/v1/sites/:id/…, inside the edge's Shield
// bypass; the gate sits inside that chain, so with the switch engaged a member gets the 404 and a
// request without a session still gets the chain's 401, as on every member route. Writes need
// integrations.manage (§3.9); the window, the status and the sources list are for any member, as
// GSC's status is. registry is the pull-adapter registry (nil-safe): §3.10b M11-b's
// GET .../data-imports/sources reads it to decide which pull sources are available. Without a usable
// ENCRYPTION_KEY (development only: production and staging refuse to boot without one) it registers
// nothing. Returns whether it registered the routes (TestDataImportSurfaceIsOneFlag).
func MountDataImportSurface(g *gin.RouterGroup, cfg *config.Config, flags features.Flags, db *database.Client,
	rdb *redis.Client, resolver *permissions.Resolver, registry *dataimport.Registry) bool {
	if !cfg.ImportKeyUsable() {
		slog.Warn("data import routes are OFF: ENCRYPTION_KEY is not a 32-byte key " +
			"(development only; production and staging refuse to boot without one)")
		return false
	}
	// * The gate is the first handler of the group every route below is registered through, so a
	// * route added to the surface is gated by construction.
	g = g.Group("", KillSwitchGate(flags, features.DataImportDisabled, features.FailOpen))
	requirePerm := func(p permissions.Permission) gin.HandlerFunc { return RequirePermission(db, resolver, p) }
	h := &dataImportRoutes{db: db, cfg: cfg, flags: flags, registry: registry, now: time.Now}
	g.GET("/sites/:id/data-imports/sources", h.listSources)
	g.GET("/sites/:id/data-imports/upload-window", h.serveUploadWindow)
	g.POST("/sites/:id/data-imports", requirePerm(permissions.IntegrationsManage), h.createUpload)
	g.POST("/sites/:id/data-imports/:importId/batches",
		TieredRateLimitMiddleware(rdb, cfg, "standard"), requirePerm(permissions.IntegrationsManage), h.applyUploadBatch)
	g.GET("/sites/:id/data-imports/:importId", h.getUploadStatus)
	g.DELETE("/sites/:id/data-imports/:importId", requirePerm(permissions.IntegrationsManage), h.cancelUpload)

	// * The connected (pull) sources' routes, for every source with an adapter here (PULSE-117).
	pulled := h.mountPullRoutes(g, rdb, requirePerm)
	slog.Info("data import routes mounted", "sources", uploadEnabledSources(), "pull_sources", pulled,
		"kill_switch", features.DataImportDisabled)
	return true
}

func uploadEnabledSources() []string {
	var out []string
	for _, id := range sourceid.All() {
		if sourceid.UploadEnabled(id) {
			out = append(out, id)
		}
	}
	return out
}

type dataImportRoutes struct {
	db  *database.Client
	cfg *config.Config
	// flags carries the GA4 beta (ga4-import), evaluated per request for the request's team.
	flags    features.Flags
	registry *dataimport.Registry
	now      func() time.Time
}

// importError answers the member error shape plus the stable code (M2-r) and any extras.
func importError(c *gin.Context, status int, code, message string, extra gin.H) {
	body := gin.H{"error": message, "code": code}
	for k, v := range extra {
		body[k] = v
	}
	c.AbortWithStatusJSON(status, body)
}

func importRefusal(c *gin.Context, r *upload.Refusal) {
	var extra gin.H
	if r.Row {
		extra = gin.H{"table": r.Table, "index": r.Index}
	}
	importError(c, r.Status, r.Code, r.Message, extra)
}

func importNotFound(c *gin.Context) {
	importError(c, http.StatusNotFound, upload.CodeNotFound, "No import with that id on this site", nil)
}

func importInternal(c *gin.Context, what string, err error, siteID string) {
	slog.Error("data import: "+what, "error", err, "site_id", siteID)
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong with this import"})
}

// decodeImportBody reads a strict JSON body. The global 1 MiB reader is never loosened (M2-e): a body
// past it is 413 batch_too_large; any other failure is a 400 with `code`.
func decodeImportBody(c *gin.Context, v any, code string) bool {
	err := upload.DecodeStrict(c.Request.Body, v)
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		importError(c, http.StatusRequestEntityTooLarge, upload.CodeBatchTooLarge,
			"The request is larger than 1 MiB: send smaller batches", nil)
		return false
	}
	importError(c, http.StatusBadRequest, code, "The request body is not what this route accepts: "+err.Error(), nil)
	return false
}

// importSite is the site an upload route acts on: the caller's organization's (verifySiteOwnership,
// whose answers it keeps), and NOT soft-deleted. A deleted site takes no new history — native ingest
// refuses its events (GetSiteByDomain filters deleted_at) — so for the whole 7-day restore window its
// upload surface answers as a site that does not exist, exactly as verifySiteOwnership answers one; a
// restored site has it back as it was. verifySiteOwnership does not filter deleted_at (GetSiteByID
// reads every site), which the red team (PULSE-107) found let a batch write into a deleted one.
func (h *dataImportRoutes) importSite(c *gin.Context) *database.Site {
	siteID, ok := RequireUUIDParam(c, "id")
	if !ok {
		return nil
	}
	site := verifySiteOwnership(c, h.db, siteID)
	if site == nil {
		return nil
	}
	if site.DeletedAt != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
		return nil
	}
	return site
}

// siteUploadImport resolves :importId SCOPED TO THE SITE (M2-f): an upload import on this site that is
// not cancelled, else a 404 — for another site's id exactly as for an id that never existed.
func (h *dataImportRoutes) siteUploadImport(c *gin.Context, site *database.Site) *database.DataImport {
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
	if imp == nil || imp.Status == database.DataImportCancelled || !sourceid.IsUploadKind(imp.Kind) {
		importNotFound(c)
		return nil
	}
	return imp
}

// importCursor is a (step, part) on the wire.
type importCursor struct {
	Step int `json:"step"`
	Part int `json:"part"`
}

// importStatus is the status object (M2-r), returned by create, status, and upload-window's
// existing_import. The upload-only fields (fingerprint, totals, the browser's skip report) are null or
// empty for a connected import that sits in the site's one slot; the property it reads is null for an
// upload (PULSE-117 added it, additively, for the connected sources).
type importStatus struct {
	ID                 string          `json:"id"`
	Source             string          `json:"source"`
	Kind               string          `json:"kind"`
	Status             string          `json:"status"`
	ErrorCode          *string         `json:"error_code"`
	SourcePropertyID   *string         `json:"source_property_id"`
	SourcePropertyName *string         `json:"source_property_name"`
	SourceTimezone     *string         `json:"source_timezone"`
	RangeStart         *string         `json:"range_start"`
	RangeEnd           *string         `json:"range_end"`
	StepsTotal         *int            `json:"steps_total"`
	Cursor             importCursor    `json:"cursor"`
	Fingerprint        *string         `json:"fingerprint"`
	Totals             json.RawMessage `json:"totals"`
	Skipped            importSkipped   `json:"skipped"`
	VisitsAreVisitors  bool            `json:"visits_are_visitors"`
	// Upload is what the import was created able to take (PULSE-120 M12-c, §3.12m12b.4).
	Upload        importUploadCaps `json:"upload"`
	ImportThrough *string          `json:"import_through"`
	CreatedAt     time.Time        `json:"created_at"`
	StartedAt     *time.Time       `json:"started_at"`
	ProgressedAt  *time.Time       `json:"progressed_at"`
	FinishedAt    *time.Time       `json:"finished_at"`
	// WaitUntil is when a WAITING import resumes (a quota wait: "Paused until 14:00", PULSE-140 M5-k),
	// UTC; null in every other state.
	WaitUntil *time.Time `json:"wait_until"`
	// GoogleEmail is the Google account a GA4 import reads as (source_options.google_email), for the
	// signed-in line and the reconnect row; null for every other source. 🔴 THE MEMBER STATUS ROUTE
	// ONLY: it came from Google's API (Limited Use), so it is never in an audit payload, a log line, or
	// any Warden or /internal/admin surface (TestDataImportGoogleEmailIsNamedOnlyWhereTheCustomerSeesIt).
	GoogleEmail *string `json:"google_email"`
}

// importUploadCaps is the status object's `upload`: the plan capability bits a resuming client reads.
type importUploadCaps struct {
	// Events: the import takes events (flags.upload.events for an upload, a stored flags.event_map
	// for a connected import). False on every import made before M12: a resuming client then sends
	// no events table, and its fingerprint still matches the one the import was created with.
	Events bool `json:"events"`
}

// importSkipped splits the skip counts by who dropped the rows: the browser's parser (from create,
// flags.upload.skipped) and the server's pipeline (summed over batches, flags.skipped).
type importSkipped struct {
	Browser map[string]int64 `json:"browser"`
	Server  map[string]int64 `json:"server"`
}

// importFlags is what the status object reads from data_imports.flags.
type importFlags struct {
	Upload *struct {
		Fingerprint       *string          `json:"fingerprint"`
		Totals            json.RawMessage  `json:"totals"`
		Skipped           map[string]int64 `json:"skipped"`
		VisitsAreVisitors bool             `json:"visits_are_visitors"`
		// Events and EventMap: absent before M12 — false and nil, an events-less import (M12-c).
		Events   bool               `json:"events"`
		EventMap map[string]*string `json:"event_map"`
	} `json:"upload"`
	Skipped map[string]int64 `json:"skipped"`
	// EventMap is a connected (pull) import's confirmed event map (§3.12m12b.5); absent = no events.
	EventMap *map[string]*string `json:"event_map"`
}

func dayPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(time.DateOnly)
	return &s
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// statusObject builds the status object. importThrough is the site's sites.import_through: this is the
// site's live import (a cancelled one is never served), so the bound is this import's.
func statusObject(imp *database.DataImport, importThrough *time.Time) importStatus {
	var flags importFlags
	if len(imp.Flags) > 0 {
		if err := json.Unmarshal(imp.Flags, &flags); err != nil {
			slog.Error("data import: flags do not decode", "import_id", imp.ID, "error", err)
		}
	}
	out := importStatus{
		ID: imp.ID, Source: imp.Source, Kind: imp.Kind, Status: imp.Status, ErrorCode: imp.ErrorCode,
		SourcePropertyID: imp.SourcePropertyID, SourcePropertyName: imp.SourcePropertyName,
		SourceTimezone: imp.SourceTimezone, RangeStart: dayPtr(imp.RangeStart), RangeEnd: dayPtr(imp.RangeEnd),
		StepsTotal: imp.StepsTotal, Cursor: importCursor{Step: imp.CursorStep, Part: int(imp.CursorOffset)},
		Skipped:       importSkipped{Browser: map[string]int64{}, Server: map[string]int64{}},
		ImportThrough: dayPtr(importThrough), CreatedAt: imp.CreatedAt.UTC(),
		StartedAt: utcPtr(imp.StartedAt), ProgressedAt: utcPtr(imp.ProgressedAt), FinishedAt: utcPtr(imp.FinishedAt),
	}
	if flags.Upload != nil {
		out.Fingerprint, out.Totals, out.VisitsAreVisitors = flags.Upload.Fingerprint, flags.Upload.Totals, flags.Upload.VisitsAreVisitors
		if flags.Upload.Skipped != nil {
			out.Skipped.Browser = flags.Upload.Skipped
		}
		out.Upload.Events = flags.Upload.Events
	}
	if flags.EventMap != nil {
		out.Upload.Events = true
	}
	if flags.Skipped != nil {
		out.Skipped.Server = flags.Skipped
	}
	if imp.Status == database.DataImportWaiting && imp.NextAttemptAt != nil {
		out.WaitUntil = utcPtr(imp.NextAttemptAt)
	}
	if imp.Source == sourceid.GA4 {
		if email := ga4.DecodeOptions(imp.SourceOptions).GoogleEmail; email != "" {
			out.GoogleEmail = &email
		}
	}
	return out
}

// serveUploadWindow is GET /sites/:id/data-imports/upload-window?source=X[&source_timezone=Z]: what
// the server will accept, BEFORE the browser uploads anything (M2-g), so the confirm screen shows
// the true range. Any member may read it.
//
// `site_domain` (M9-j′, additive) is the server's identity check for the site being imported into:
// an intra-file consistency check alone (comparing a row's hostname only against the file's own
// first row) cannot catch a wholesale upload of another property's export. site.Domain is already
// the stored ASCII/punycode form (an IDN site never stores Unicode — see displayDomainFor in
// internal/database/sites.go) and idna.Lookup.ToASCII already lower-cases it at write time, but we
// lower-case again here so the wire contract does not depend on that always holding.
func (h *dataImportRoutes) serveUploadWindow(c *gin.Context) {
	site := h.importSite(c)
	if site == nil {
		return
	}
	source := c.Query("source")
	kind, known := sourceid.KindOf(source)
	if !known || !sourceid.IsUploadKind(kind) || !sourceid.UploadEnabled(source) {
		importError(c, http.StatusUnprocessableEntity, upload.CodeSourceNotEnabled, "This source cannot be uploaded yet", nil)
		return
	}
	tz, given := c.GetQuery("source_timezone")
	if !given {
		tz = upload.SiteTimezone(site)
	}
	loc, r := upload.CheckSourceTimezone(tz, kind, site)
	if r != nil {
		importRefusal(c, r)
		return
	}
	ctx := c.Request.Context()
	nativeAt, err := h.db.FirstCountedPageviewAt(ctx, site.ID)
	if err != nil {
		importInternal(c, "failed to read the first counted pageview", err, site.ID)
		return
	}
	w := upload.ComputeWindow(site, loc, h.now(), nativeAt)
	existing, err := h.db.GetSiteDataImport(ctx, site.ID)
	if err != nil {
		importInternal(c, "failed to load the site's import", err, site.ID)
		return
	}
	var existingStatus *importStatus
	if existing != nil {
		s := statusObject(existing, site.ImportThrough)
		existingStatus = &s
	}
	c.JSON(http.StatusOK, gin.H{
		"source":          source,
		"kind":            kind,
		"site_domain":     strings.ToLower(site.Domain),
		"site_timezone":   upload.SiteTimezone(site),
		"source_timezone": loc.String(),
		"allowed_from":    w.From,
		"allowed_through": w.Through,
		"collect": gin.H{
			"page_paths":        site.CollectPagePaths,
			"referrers":         site.CollectReferrers,
			"device_info":       site.CollectDeviceInfo,
			"geo_data":          site.CollectGeoData,
			"screen_resolution": site.CollectScreenResolution,
			"audience_data":     site.CollectAudienceData,
		},
		"existing_import": existingStatus,
	})
}

// createUpload is POST /sites/:id/data-imports (M2-h), in its order: the request's shape and
// source; no other import on the site; the window computed NOW, which the range must lie inside
// (the browser clips, never the server); the plan tiling the range under the caps; then the import,
// straight to pending, in one statement — and data_import_started. Before all of them, for a team
// with the setup flow's beta, a site Pulse has counted no visit from is refused (refuseBeforeFirstVisit):
// every create starts a new import.
func (h *dataImportRoutes) createUpload(c *gin.Context) {
	site := h.importSite(c)
	if site == nil {
		return
	}
	if h.refuseBeforeFirstVisit(c, site) {
		return
	}
	var req upload.CreateRequest
	if !decodeImportBody(c, &req, upload.CodeInvalidPlan) {
		return
	}
	in, r := upload.ValidateCreate(&req)
	if r != nil {
		importRefusal(c, r)
		return
	}
	ctx := c.Request.Context()
	if existing, err := h.db.GetSiteDataImport(ctx, site.ID); err != nil {
		importInternal(c, "failed to load the site's import", err, site.ID)
		return
	} else if existing != nil {
		h.importExists(c, existing.ID)
		return
	}
	loc, r := upload.CheckSourceTimezone(in.SourceTimezone, in.Kind, site)
	if r != nil {
		importRefusal(c, r)
		return
	}
	nativeAt, err := h.db.FirstCountedPageviewAt(ctx, site.ID)
	if err != nil {
		importInternal(c, "failed to read the first counted pageview", err, site.ID)
		return
	}
	w := upload.ComputeWindow(site, loc, h.now(), nativeAt)
	if !w.Contains(in.RangeStart, in.RangeEnd) {
		importError(c, http.StatusUnprocessableEntity, upload.CodeRangeOutsideWindow,
			"The range reaches days this site cannot import: clip it to the allowed window",
			gin.H{"allowed_from": w.From, "allowed_through": w.Through})
		return
	}
	imp, err := h.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{
		SiteID: site.ID, Source: in.Source, SourceTimezone: loc.String(), RangeStart: in.RangeStart, RangeEnd: in.RangeEnd,
		NativeStartAt: nativeAt, Steps: in.Steps, Upload: in.Upload, StartedByUserID: importStarter(c),
	})
	switch {
	case errors.Is(err, database.ErrDataImportExists):
		existing, lookupErr := h.db.GetSiteDataImport(ctx, site.ID)
		if lookupErr != nil || existing == nil {
			importInternal(c, "failed to load the import that won the race", lookupErr, site.ID)
			return
		}
		h.importExists(c, existing.ID)
		return
	case errors.Is(err, database.ErrDataImportPlanTooLarge):
		importError(c, http.StatusUnprocessableEntity, upload.CodePlanTooLarge,
			"The plan is too large: at most 5,000 steps, 50 parts per step and 10,000 parts", nil)
		return
	case errors.Is(err, database.ErrDataImportInvalidPlan):
		importError(c, http.StatusBadRequest, upload.CodeInvalidPlan, "The plan does not tile the range: "+err.Error(), nil)
		return
	case errors.Is(err, database.ErrDataImportNativeOverlap):
		// * Unreachable once the window check has passed: the window ends the day before the same
		// * native day. The shared assertion stands behind it (§3.8).
		importError(c, http.StatusConflict, upload.CodeNativeOverlap, "The range reaches a day Pulse has measured", nil)
		return
	case err != nil:
		importInternal(c, "failed to create an upload", err, site.ID)
		return
	}
	auditDataImport(c, h.db, site, dataimport.AuditStarted, imp, map[string]any{
		"range_start": in.RangeStart, "range_end": in.RangeEnd, "totals": in.Totals,
	})
	c.JSON(http.StatusCreated, statusObject(imp, nil))
}

func (h *dataImportRoutes) importExists(c *gin.Context, id string) {
	importError(c, http.StatusConflict, upload.CodeImportExists,
		"This site already has an import: delete it before starting another", gin.H{"import_id": id})
}

// batchVerdict is the state stage of a batch (M2-l(1)): whether (step, part) is the cursor of an
// import that may take it.
type batchVerdict struct {
	proceed bool
	status  int
	body    gin.H
}

// judgeBatch is stage 1 against the import as it is: a failed import takes a batch only when it was
// abandoned (the batch revives it); the fingerprint must be the stored one; (step, part) must exist in
// the plan; below the cursor is a replay (200, nothing written), above it is out of order (409 with
// the expected cursor), at it proceeds.
func judgeBatch(imp *database.DataImport, steps []database.UploadStep, step, part int, fingerprint string) batchVerdict {
	switch imp.Status {
	case database.DataImportPending, database.DataImportRunning, database.DataImportCompleted:
	case database.DataImportFailed:
		if imp.ErrorCode == nil || *imp.ErrorCode != database.DataImportErrUploadAbandoned {
			return batchVerdict{status: http.StatusConflict, body: gin.H{"error": "This import has stopped and cannot take more batches: delete it and start again",
				"code": upload.CodeImportNotActive}}
		}
	default:
		return batchVerdict{status: http.StatusConflict, body: gin.H{"error": "This import cannot take batches", "code": upload.CodeImportNotActive}}
	}
	var flags importFlags
	_ = json.Unmarshal(imp.Flags, &flags)
	if flags.Upload == nil || flags.Upload.Fingerprint == nil || *flags.Upload.Fingerprint != fingerprint {
		return batchVerdict{status: http.StatusConflict, body: gin.H{
			"error": "This batch is from a different file than the import was started with: delete it and start again",
			"code":  upload.CodePlanMismatch}}
	}
	if step < 0 || part < 0 || step >= len(steps) || part >= steps[step].Parts {
		return batchVerdict{status: http.StatusBadRequest, body: gin.H{"error": "The plan has no such step and part", "code": upload.CodeInvalidBatch}}
	}
	next := nextCursor(imp)
	at := importCursor{Step: imp.CursorStep, Part: int(imp.CursorOffset)}
	if step < at.Step || (step == at.Step && part < at.Part) {
		return batchVerdict{status: http.StatusOK, body: gin.H{"already_applied": true, "next": next, "status": imp.Status}}
	}
	if step > at.Step || part > at.Part || imp.Status == database.DataImportCompleted {
		return batchVerdict{status: http.StatusConflict, body: gin.H{"error": "Batches must be sent in order",
			"code": upload.CodeBatchOutOfOrder, "expected": next}}
	}
	return batchVerdict{proceed: true}
}

// nextCursor is the cursor on the wire: null once every step is applied.
func nextCursor(imp *database.DataImport) *importCursor {
	if imp.StepsTotal == nil || imp.CursorStep >= *imp.StepsTotal {
		return nil
	}
	return &importCursor{Step: imp.CursorStep, Part: int(imp.CursorOffset)}
}

// applyUploadBatch is POST /sites/:id/data-imports/:importId/batches (M2-i): the body within the 1
// MiB reader and 5,000 rows; the import's state and cursor; the pipeline; then one transaction that
// writes the rows, advances the cursor and — after the last part — completes the import.
func (h *dataImportRoutes) applyUploadBatch(c *gin.Context) {
	site := h.importSite(c)
	if site == nil {
		return
	}
	if _, err := uuid.Parse(c.Param("importId")); err != nil {
		importNotFound(c)
		return
	}
	var req upload.BatchRequest
	if !decodeImportBody(c, &req, upload.CodeInvalidBatch) {
		return
	}
	if req.Step == nil || req.Part == nil || req.Fingerprint == nil {
		importError(c, http.StatusBadRequest, upload.CodeInvalidBatch, "step, part and fingerprint are required", nil)
		return
	}
	if n := req.Rows.Count(); n > upload.MaxImportBatchRows {
		importError(c, http.StatusRequestEntityTooLarge, upload.CodeBatchTooLarge,
			"A batch carries at most 5,000 rows across its tables", nil)
		return
	}
	imp := h.siteUploadImport(c, site)
	if imp == nil {
		return
	}
	steps, err := database.DecodeUploadSteps(imp.Plan)
	if err != nil {
		importInternal(c, "an upload's plan does not decode", err, site.ID)
		return
	}
	step, part := *req.Step, *req.Part
	if v := judgeBatch(imp, steps, step, part, *req.Fingerprint); !v.proceed {
		c.AbortWithStatusJSON(v.status, v.body)
		return
	}

	ctx := c.Request.Context()
	loc := time.UTC
	if imp.SourceTimezone != nil {
		if l, err := time.LoadLocation(*imp.SourceTimezone); err == nil {
			loc = l
		}
	}
	// * The live native day, read for every batch: Pulse may have been installed mid-upload, or a
	// * released conviction may have moved its first pageview earlier since the plan was made.
	nativeAt, err := h.db.FirstCountedPageviewAt(ctx, site.ID)
	if err != nil {
		importInternal(c, "failed to read the first counted pageview", err, site.ID)
		return
	}
	scope := upload.Scope{
		Site: site, Vocab: vocab.For(imp.Source),
		RangeStart: imp.RangeStart.Format(time.DateOnly), RangeEnd: imp.RangeEnd.Format(time.DateOnly),
		StepStart: steps[step].Start, StepEnd: steps[step].End,
		HistoryFloor: database.RetentionFloorDay(site, h.now()), NativeDay: upload.NativeDay(nativeAt, loc),
	}
	// * The capability bit and the map are the ones stored at create (M12-c): an import created
	// * without events never takes them, whatever a later client sends.
	var flags importFlags
	if err := json.Unmarshal(imp.Flags, &flags); err != nil {
		importInternal(c, "an upload's flags do not decode", err, site.ID)
		return
	}
	if flags.Upload != nil && flags.Upload.Events {
		scope.Events, scope.EventMap = true, flags.Upload.EventMap
	}
	out, r := upload.Process(scope, req.Rows)
	if r != nil {
		importRefusal(c, r)
		return
	}
	res, err := h.db.ApplyDataImportBatch(ctx, database.DataImportBatch{
		ImportID: imp.ID, SiteID: site.ID, Step: step, Part: part, Fingerprint: *req.Fingerprint,
		Rows: out.Rows, Skipped: out.Skipped,
	})
	if errors.Is(err, database.ErrDataImportStale) {
		// * The import moved between the read and the write — another tab applied this batch, the
		// * sweep abandoned it, someone deleted it. Judge the batch again against what it is now.
		again, err := h.db.GetSiteDataImportByID(ctx, imp.ID, site.ID)
		if err != nil {
			importInternal(c, "failed to reload an import", err, site.ID)
			return
		}
		if again == nil || again.Status == database.DataImportCancelled {
			importNotFound(c)
			return
		}
		v := judgeBatch(again, steps, step, part, *req.Fingerprint)
		if v.proceed {
			// * Still at this cursor yet refused: the write lost to a state change the read cannot see.
			v = batchVerdict{status: http.StatusConflict, body: gin.H{"error": "The import changed: fetch its status and resume",
				"code": upload.CodeBatchOutOfOrder, "expected": nextCursor(again)}}
		}
		c.AbortWithStatusJSON(v.status, v.body)
		return
	}
	if errors.Is(err, database.ErrDataImportCountOutOfRange) {
		// * Every row is within 0…1,000,000,000 (stage 2), but added up — rows the server merged, or
		// * a key the browser sent in more than one batch (M2-d) — a count passed what its column
		// * holds. The batch cannot apply however often it is retried: a client bug, never a 500.
		importError(c, http.StatusBadRequest, upload.CodeInvalidBatch,
			"A count in this batch, added to what the import already holds, is larger than a count can be", nil)
		return
	}
	if err != nil {
		importInternal(c, "failed to apply a batch", err, site.ID)
		return
	}
	// * Only now, with the batch committed: every path above that returns has stored nothing, and a
	// * batch may reach the pipeline more than once — a concurrent copy of it loses the cursor above
	// * and answers already_applied — so a miss counted before the write counted per attempt.
	out.RecordPlaceNameMisses()

	applied := out.Kept
	applied.Dimensions -= res.FoldedDimensions
	applied.Acquisition -= res.FoldedAcquisition
	applied.Events -= res.FoldedEvents
	skipped := out.Skipped
	if folded := res.FoldedDimensions + res.FoldedAcquisition + res.FoldedEvents; folded > 0 {
		skipped[database.SkipFoldedIntoOther] += folded
	}
	var next *importCursor
	if res.Next.Step < res.StepsTotal {
		next = &importCursor{Step: res.Next.Step, Part: int(res.Next.Offset)}
	}
	if res.Status == database.DataImportCompleted {
		auditDataImport(c, h.db, site, dataimport.AuditCompleted, imp, map[string]any{
			"range_start": scope.RangeStart, "range_end": scope.RangeEnd,
		})
	}
	c.JSON(http.StatusOK, gin.H{"applied": applied, "skipped": skipped, "next": next, "status": res.Status})
}

// getUploadStatus is GET /sites/:id/data-imports/:importId: the status object, for resuming after a
// closed tab (M2-j), and for polling a connected import (PULSE-117). Any member may read it.
func (h *dataImportRoutes) getUploadStatus(c *gin.Context) {
	site := h.importSite(c)
	if site == nil {
		return
	}
	imp := h.siteServedImport(c, site)
	if imp == nil {
		return
	}
	c.JSON(http.StatusOK, statusObject(imp, site.ImportThrough))
}

// cancelUpload is DELETE /sites/:id/data-imports/:importId: CancelDataImport hides the rows at once
// and the worker purges them; data_import_cancelled is audited (M2-j).
func (h *dataImportRoutes) cancelUpload(c *gin.Context) {
	site := h.importSite(c)
	if site == nil {
		return
	}
	imp := h.siteServedImport(c, site)
	if imp == nil {
		return
	}
	if _, err := h.db.CancelDataImport(c.Request.Context(), imp.ID, ""); err != nil {
		if errors.Is(err, database.ErrDataImportStale) {
			importNotFound(c)
			return
		}
		importInternal(c, "failed to cancel an import", err, site.ID)
		return
	}
	auditDataImport(c, h.db, site, dataimport.AuditCancelled, imp, nil)
	c.Status(http.StatusNoContent)
}

// importStarter is the member whose request starts an import (M13-f), or nil when the request
// carries no user id a uuid column can hold. Nil never refuses the create: the import is the
// customer's, and a notification addressed to the site's integrations.manage members instead is
// strictly better than no import at all.
func importStarter(c *gin.Context) *string {
	uid, ok := c.Get("userID")
	if !ok {
		return nil
	}
	s, ok := uid.(string)
	if !ok {
		return nil
	}
	if _, err := uuid.Parse(s); err != nil {
		return nil
	}
	return &s
}

// auditDataImport writes one org_audit_log row for an upload, as the member who acted. The payload
// names the import, the site and the source, and never a file name: none reaches the server.
func auditDataImport(c *gin.Context, db *database.Client, site *database.Site, action string, imp *database.DataImport, extra map[string]any) {
	if site.OrganizationID == nil {
		return
	}
	var actor *string
	if uid, ok := c.Get("userID"); ok {
		if s, ok := uid.(string); ok && s != "" {
			actor = &s
		}
	}
	payload := map[string]any{"import_id": imp.ID, "site_id": site.ID, "source": imp.Source}
	for k, v := range extra {
		payload[k] = v
	}
	if err := db.InsertAuditLog(c.Request.Context(), *site.OrganizationID, actor, nil, action, dataimport.AuditResourceType, payload); err != nil {
		slog.Error("audit log write failed", "action", action, "import_id", imp.ID, "error", err)
	}
}
