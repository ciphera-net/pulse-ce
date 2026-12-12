package api

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/funnelspec"
	"github.com/gin-gonic/gin"
)

const (
	MaxFunnelNameLen = 100
	// * The limits on a funnel's STEPS are funnelspec's (validateFunnelSteps delegates there); these are
	// * the same numbers under the names this package always had, so there is one place to change one.
	MaxFunnelStepNameLen = funnelspec.MaxStepNameLen
	MaxPropertyFilterKey = funnelspec.MaxPropertyFilterKey
	MaxPropertyFilterVal = funnelspec.MaxPropertyFilterVal
	MaxPropertyFilters   = funnelspec.MaxPropertyFilters
	MaxEventStepValueLen = funnelspec.MaxEventStepValueLen
	// * MaxFunnelsPerSite bounds funnel creation. GetFunnelsBySiteID reads at
	// * most 100, so an unbounded create could silently push funnels past what
	// * any surface would ever show; 50 fails loudly long before that.
	MaxFunnelsPerSite = 50
	// * MinFunnelSteps: a one-step "funnel" is a pageview counter with a 100%
	// * conversion rate — creatable for months by accident, never meaningful.
	MinFunnelSteps = funnelspec.MinSteps
)

// * ListFunnelsHandler lists all funnels for a site
func ListFunnelsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		funnels, err := db.GetFunnelsBySiteID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to list funnels", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list funnels"})
			return
		}

		c.JSON(http.StatusOK, gin.H{"funnels": funnels})
	}
}

// * CreateFunnelRequest represents a create funnel request
type CreateFunnelRequest struct {
	Name        string                `json:"name" binding:"required"`
	Description string                `json:"description"`
	Steps       []database.FunnelStep `json:"steps" binding:"required,min=1"`
	// Visits are the conditions a visit must meet to count in the funnel (migration 291). Absent: a new funnel counts
	// every visit, and an edit keeps the funnel's visits as they are (a client that knows nothing of them, such as the
	// Funnels page without the beta, can never clear them). [] counts every visit.
	Visits *[]database.FunnelVisitCondition `json:"visits"`
}

// funnelVisitDimensions are the fields a funnel's visits may test: what every event of a visit carries (its source,
// campaign, place, device and setup), so one whole-visit filter on them keeps the visits they describe. A page or an
// event is a step's business, not the visits'.
var funnelVisitDimensions = map[string]bool{
	"utm_source": true, "utm_medium": true, "utm_campaign": true, "utm_term": true, "utm_content": true,
	"referrer": true, "channel": true,
	"country": true, "region": true, "city": true,
	"device": true, "browser": true, "os": true,
	"language": true, "timezone": true, "screen_resolution": true,
}

// Caps on one condition of a funnel's visits.
const (
	maxFunnelVisitValues   = 20
	maxFunnelVisitValueLen = 500
)

// validateFunnelVisits trims a funnel's visits and checks them: at most database.MaxFunnelVisitConditions
// conditions, each on a field funnelVisitDimensions names, with an operator the filters know (is, is_not, contains,
// not_contains) and one value or more. It answers the trimmed conditions, or the message a 400 carries.
func validateFunnelVisits(visits []database.FunnelVisitCondition) ([]database.FunnelVisitCondition, string) {
	if len(visits) > database.MaxFunnelVisitConditions {
		return nil, fmt.Sprintf("a funnel's visits can have at most %d conditions", database.MaxFunnelVisitConditions)
	}
	out := make([]database.FunnelVisitCondition, 0, len(visits))
	for i, v := range visits {
		dim := strings.TrimSpace(v.Dimension)
		op := strings.TrimSpace(v.Operator)
		if !funnelVisitDimensions[dim] {
			return nil, fmt.Sprintf("visits condition %d: a funnel's visits cannot be picked by %q", i+1, dim)
		}
		if !database.ValidOperator(op) {
			return nil, fmt.Sprintf("visits condition %d: the operator must be one of is, is_not, contains, not_contains", i+1)
		}
		values := make([]string, 0, len(v.Values))
		for _, x := range v.Values {
			x = strings.TrimSpace(x)
			if x == "" {
				continue
			}
			if len(x) > maxFunnelVisitValueLen {
				return nil, fmt.Sprintf("visits condition %d: a value can be at most %d characters", i+1, maxFunnelVisitValueLen)
			}
			values = append(values, x)
		}
		if len(values) == 0 {
			return nil, fmt.Sprintf("visits condition %d needs a value", i+1)
		}
		if len(values) > maxFunnelVisitValues {
			return nil, fmt.Sprintf("visits condition %d can have at most %d values", i+1, maxFunnelVisitValues)
		}
		out = append(out, database.FunnelVisitCondition{Dimension: dim, Operator: op, Values: values})
	}
	return out, ""
}

// * respondFunnelReadError answers a failed read of one saved funnel, what being "funnel stats", "funnel
// * trends" or "funnel breakdown": 404 when the funnel is not the site's, otherwise respondAnalyticsReadError's
// * answer, as the list and the preview already gave: the scan guard's 422, an unavailable or busy
// * ClickHouse's 503 with Retry-After, and "Failed to get <what>" (500) for anything else. These three reads
// * used to answer 500 for all of it but a retired Postgres read. What is logged is unchanged: every
// * failure but that one, as "failed to get <what>".
func respondFunnelReadError(c *gin.Context, err error, what, siteID, funnelID string) {
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Funnel not found"})
		return
	}
	if !errors.Is(err, database.ErrPostgresEventsRetired) {
		slog.Error("failed to get "+what, "error", err, "siteID", siteID, "funnelID", funnelID)
	}
	respondAnalyticsReadError(c, err, "Failed to get "+what)
}

// * writeFunnelAudit appends a best-effort org_audit_log row for a funnel
// * mutation. Best-effort by the audit surface's own convention (a failed
// * audit write never rolls back the mutation), but never silent.
func writeFunnelAudit(c *gin.Context, db *database.Client, action, siteID, funnelID, name string) {
	orgID, _ := c.Get("organizationID")
	orgIDStr, _ := orgID.(string)
	if orgIDStr == "" {
		return
	}
	var actorPtr *string
	if uid, ok := c.Get("userID"); ok {
		if uidStr, ok := uid.(string); ok && uidStr != "" {
			actorPtr = &uidStr
		}
	}
	payload := map[string]string{"site_id": siteID, "funnel_id": funnelID, "name": name}
	if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorPtr, nil, action, "funnel", payload); err != nil {
		slog.Error("audit log write failed", "error", err, "action", action, "orgID", orgIDStr)
	}
}

// * CreateFunnelHandler creates a new funnel
func CreateFunnelHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		var req CreateFunnelRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if msg := MaxLength(req.Name, MaxFunnelNameLen, "name"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if len(req.Steps) < MinFunnelSteps {
			BadRequest(c, "a funnel needs at least two steps. A single page or event is already counted on the dashboard.")
			return
		}
		funnelspec.Normalize(req.Steps)
		if msg := validateFunnelSteps(req.Steps); msg != "" {
			BadRequest(c, msg)
			return
		}

		// * Creation cap: fail loudly at MaxFunnelsPerSite instead of silently
		// * exceeding what the list read (LIMIT 100) would ever show.
		existing, err := db.GetFunnelsBySiteID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to count funnels", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create funnel"})
			return
		}
		if len(existing) >= MaxFunnelsPerSite {
			BadRequest(c, fmt.Sprintf("this site already has %d funnels — delete one first", MaxFunnelsPerSite))
			return
		}

		var visits []database.FunnelVisitCondition
		if req.Visits != nil {
			v, msg := validateFunnelVisits(*req.Visits)
			if msg != "" {
				BadRequest(c, msg)
				return
			}
			visits = v
		}

		funnel, err := db.CreateFunnelWithVisits(c.Request.Context(), siteID, req.Name, req.Description, req.Steps, visits)
		if err != nil {
			slog.Error("failed to create funnel", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create funnel"})
			return
		}

		writeFunnelAudit(c, db, "funnel_created", siteID, funnel.ID, funnel.Name)
		c.JSON(http.StatusCreated, funnel)
	}
}

// * GetFunnelHandler gets a funnel by ID
func GetFunnelHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		funnelID, ok := RequireUUIDParam(c, "funnelID")
		if !ok {
			return
		}

		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		funnel, err := db.GetFunnelByID(c.Request.Context(), funnelID, siteID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				c.JSON(http.StatusNotFound, gin.H{"error": "Funnel not found"})
				return
			}
			slog.Error("failed to get funnel", "error", err, "siteID", siteID, "funnelID", funnelID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get funnel"})
			return
		}

		c.JSON(http.StatusOK, funnel)
	}
}

// * UpdateFunnelHandler updates a funnel
func UpdateFunnelHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		funnelID, ok := RequireUUIDParam(c, "funnelID")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		var req CreateFunnelRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if msg := MaxLength(req.Name, MaxFunnelNameLen, "name"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if len(req.Steps) < MinFunnelSteps {
			BadRequest(c, "a funnel needs at least two steps. A single page or event is already counted on the dashboard.")
			return
		}
		funnelspec.Normalize(req.Steps)
		if msg := validateFunnelSteps(req.Steps); msg != "" {
			BadRequest(c, msg)
			return
		}

		// Visits absent: the funnel keeps its own (UpdateFunnel); sent, they replace them, [] for every visit.
		var funnel *database.Funnel
		var err error
		if req.Visits == nil {
			funnel, err = db.UpdateFunnel(c.Request.Context(), funnelID, siteID, req.Name, req.Description, req.Steps)
		} else {
			visits, msg := validateFunnelVisits(*req.Visits)
			if msg != "" {
				BadRequest(c, msg)
				return
			}
			funnel, err = db.UpdateFunnelWithVisits(c.Request.Context(), funnelID, siteID, req.Name, req.Description, req.Steps, visits)
		}
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				c.JSON(http.StatusNotFound, gin.H{"error": "Funnel not found"})
				return
			}
			slog.Error("failed to update funnel", "error", err, "siteID", siteID, "funnelID", funnelID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update funnel"})
			return
		}

		writeFunnelAudit(c, db, "funnel_updated", siteID, funnel.ID, funnel.Name)
		c.JSON(http.StatusOK, funnel)
	}
}

// * DeleteFunnelHandler deletes a funnel
func DeleteFunnelHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		funnelID, ok := RequireUUIDParam(c, "funnelID")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		// * Resolve the name BEFORE the delete so the audit row can carry it;
		// * best-effort — a missing row falls through to the delete's own 404.
		var funnelName string
		if f, err := db.GetFunnelByID(c.Request.Context(), funnelID, siteID); err == nil {
			funnelName = f.Name
		}

		if err := db.DeleteFunnel(c.Request.Context(), funnelID, siteID); err != nil {
			if err.Error() == "funnel not found" {
				c.JSON(http.StatusNotFound, gin.H{"error": "Funnel not found"})
				return
			}
			slog.Error("failed to delete funnel", "error", err, "siteID", siteID, "funnelID", funnelID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete funnel"})
			return
		}

		writeFunnelAudit(c, db, "funnel_deleted", siteID, funnelID, funnelName)
		c.JSON(http.StatusOK, gin.H{"message": "Funnel deleted successfully"})
	}
}

// * GetFunnelStatsHandler returns stats for a funnel
func GetFunnelStatsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		funnelID, ok := RequireUUIDParam(c, "funnelID")
		if !ok {
			return
		}

		// * Org-strict, like the funnel CRUD and list (decision D2,
		// * 17-08 audit): the old owner-or-PUBLIC fallthrough let any
		// * authenticated user read another tenant's funnel stats with
		// * arbitrary filters if the site was public.
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		// * Parse date range using shared helper (YYYY-MM-DD, consistent with all other endpoints)
		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")

		from, to, ok := memberRange(c, db, site, database.SurfaceFunnels, startDateStr, endDateStr, c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		// * Parse dimension filters (e.g. ?filters=browser|is|Chrome,country|is|US)
		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}
		// * Page-category steps hardcode event_name = 'pageview' into their
		// * match conditions, so an event_name filter from the shared filter
		// * bar would AND to an empty set and the whole funnel would read
		// * zero with a 200 — same rule as the other pageview-only handlers.
		pf.Dimensions = database.StripEventNameFilter(pf.Dimensions)

		stats, err := db.GetFunnelStats(chFunnelsSurfaceCtx(c.Request.Context(), siteID, from, to), funnelID, siteID, from, to, pf)
		if err != nil {
			respondFunnelReadError(c, err, "funnel stats", siteID, funnelID)
			return
		}

		c.JSON(http.StatusOK, stats)
	}
}

// * GetFunnelTrendsHandler returns conversion rate trends over time for a funnel
func GetFunnelTrendsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		funnelID, ok := RequireUUIDParam(c, "funnelID")
		if !ok {
			return
		}

		// * Org-strict, like the funnel CRUD and list (decision D2,
		// * 17-08 audit): the old owner-or-PUBLIC fallthrough let any
		// * authenticated user read another tenant's funnel stats with
		// * arbitrary filters if the site was public.
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		from, to, ok := memberRange(c, db, site, database.SurfaceFunnels, startDateStr, endDateStr, c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		interval := c.DefaultQuery("interval", "day")
		if interval != "day" && interval != "week" {
			BadRequest(c, "interval must be 'day' or 'week'")
			return
		}
		// * Past 120 days, degrade to weekly buckets — the response's Dates
		// * array reflects the actual bucketing. (Historically a COST cap:
		// * trends used to run one heavy funnel query per bucket. The 31-08
		// * single-scan rewrite removed the cost, but the degrade stays for
		// * chart density — 365 day-points in a 1,100px strip is sub-pixel.)
		if interval == "day" && to.Sub(from) > 120*24*time.Hour {
			interval = "week"
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}
		// * Page-category steps hardcode event_name = 'pageview' into their
		// * match conditions, so an event_name filter from the shared filter
		// * bar would AND to an empty set and the whole funnel would read
		// * zero with a 200 — same rule as the other pageview-only handlers.
		pf.Dimensions = database.StripEventNameFilter(pf.Dimensions)

		trends, err := db.GetFunnelTrends(chFunnelsSurfaceCtx(c.Request.Context(), siteID, from, to), funnelID, siteID, from, to, interval, pf)
		if err != nil {
			respondFunnelReadError(c, err, "funnel trends", siteID, funnelID)
			return
		}

		c.JSON(http.StatusOK, trends)
	}
}

// * PreviewFunnelRequest carries an unsaved funnel definition for the modal's
// * live preview. The range comes as query params, like every stats read.
type PreviewFunnelRequest struct {
	Steps []database.FunnelStep `json:"steps"`
	// Visits are the unsaved funnel's visits (CreateFunnelRequest.Visits), measured as they would count once saved.
	Visits []database.FunnelVisitCondition `json:"visits"`
}

// * PreviewFunnelHandler runs the funnel engine over an UNSAVED definition so
// * the modal can show what a funnel would measure before it exists. Nothing
// * is persisted. Gated on FunnelsManage like create/update — preview exists
// * to serve the create flow, and arbitrary step definitions mean arbitrary
// * (validated) regex scans, so it takes the writer's permission.
func PreviewFunnelHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		var req PreviewFunnelRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		if len(req.Steps) == 0 {
			BadRequest(c, "at least one step is required")
			return
		}
		for i := range req.Steps {
			req.Steps[i].Order = i
		}
		// * Preview deliberately allows a single step — it runs while the user
		// * is still composing; only create/update enforce MinFunnelSteps.
		funnelspec.Normalize(req.Steps)
		if msg := validateFunnelSteps(req.Steps); msg != "" {
			BadRequest(c, msg)
			return
		}
		visits, msg := validateFunnelVisits(req.Visits)
		if msg != "" {
			BadRequest(c, msg)
			return
		}

		from, to, ok := memberRange(c, db, site, database.SurfaceFunnels, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		// * The request's own context: a closed connection cancels the preview's queries.
		stats, err := db.PreviewFunnelStatsWithVisits(chFunnelsSurfaceCtx(c.Request.Context(), siteID, from, to), siteID, req.Steps, database.VisitFiltersOf(visits), from, to)
		if err != nil {
			slog.Error("failed to preview funnel", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to preview funnel")
			return
		}

		c.JSON(http.StatusOK, stats)
	}
}

// * GetAllFunnelStatsHandler returns chained stats for every funnel on the
// * site in one response — the list surface, which used to fan out one stats
// * request per funnel per poll. Org-strict like ListFunnels: this is a list
// * read, so it takes the list's authorization, not the looser per-funnel
// * public-site fallthrough.
func GetAllFunnelStatsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		from, to, ok := memberRange(c, db, site, database.SurfaceFunnels, c.DefaultQuery("start_date", ""), c.DefaultQuery("end_date", ""), c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}
		// * Page-category steps hardcode event_name = 'pageview' into their
		// * match conditions, so an event_name filter from the shared filter
		// * bar would AND to an empty set and the whole funnel would read
		// * zero with a 200 — same rule as the other pageview-only handlers.
		pf.Dimensions = database.StripEventNameFilter(pf.Dimensions)

		stats, err := db.GetAllFunnelStats(chFunnelsSurfaceCtx(c.Request.Context(), siteID, from, to), siteID, from, to, pf)
		if err != nil {
			if errors.Is(err, database.ErrPostgresEventsRetired) {
				respondAnalyticsReadError(c, err, "Failed to get funnel stats")
				return
			}
			slog.Error("failed to get all funnel stats", "error", err, "siteID", siteID)
			respondAnalyticsReadError(c, err, "Failed to get funnel stats")
			return
		}

		c.JSON(http.StatusOK, gin.H{"stats": stats})
	}
}

// * GetFunnelBreakdownHandler returns funnel stats broken down by a dimension at a specific step
func GetFunnelBreakdownHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		funnelID, ok := RequireUUIDParam(c, "funnelID")
		if !ok {
			return
		}

		// * Org-strict, like the funnel CRUD and list (decision D2,
		// * 17-08 audit): the old owner-or-PUBLIC fallthrough let any
		// * authenticated user read another tenant's funnel stats with
		// * arbitrary filters if the site was public.
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		startDateStr := c.DefaultQuery("start_date", "")
		endDateStr := c.DefaultQuery("end_date", "")
		from, to, ok := memberRange(c, db, site, database.SurfaceFunnels, startDateStr, endDateStr, c.DefaultQuery("period", ""))
		if !ok {
			return
		}

		stepStr := c.Query("step")
		step, err := strconv.Atoi(stepStr)
		if err != nil || step < 0 {
			BadRequest(c, "invalid step number")
			return
		}

		dimension := c.Query("dimension")
		if !database.ValidDimension(dimension) {
			BadRequest(c, "invalid dimension")
			return
		}

		pf, ok := ParsePageFilters(c)
		if !ok {
			return
		}
		if c.IsAborted() {
			return
		}
		// * Page-category steps hardcode event_name = 'pageview' into their
		// * match conditions, so an event_name filter from the shared filter
		// * bar would AND to an empty set and the whole funnel would read
		// * zero with a 200 — same rule as the other pageview-only handlers.
		pf.Dimensions = database.StripEventNameFilter(pf.Dimensions)

		breakdown, err := db.GetFunnelBreakdown(chFunnelsSurfaceCtx(c.Request.Context(), siteID, from, to), funnelID, siteID, step, dimension, from, to, pf)
		if err != nil {
			if errors.Is(err, database.ErrFunnelStepOutOfRange) {
				BadRequest(c, "step is out of range for this funnel")
				return
			}
			respondFunnelReadError(c, err, "funnel breakdown", siteID, funnelID)
			return
		}

		c.JSON(http.StatusOK, breakdown)
	}
}

// * validateFunnelSteps is funnelspec.Validate, the one definition of what a funnel's steps may be (it moved
// * there so the demo site's provisioning refuses exactly what POST /funnels refuses). The handlers above and
// * this package's tests call it under this name; the messages are unchanged.
func validateFunnelSteps(steps []database.FunnelStep) string { return funnelspec.Validate(steps) }
