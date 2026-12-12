package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/eventname"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// A site's dashboard layout (PUL-88, migration 276): the ordered widgets a team arranged its dashboard into. One per
// site, shared by the whole team and shown on the site's share link (ruling W19, 24-11-2026).
//
// The server checks the SHAPE only. Which widgets exist and the sizes each draws are the dashboard's to know: it
// drops an entry it does not know, so a layout saved before a widget was retired still loads.
//
// Two people arranging at once (review I3, 27-11-2026): every member answer carries the layout's `revision`, and a
// save may name the revision it started from (`base`). A save whose base no longer matches is refused with 409 and
// the layout stored now, so the second Done is asked instead of silently replacing the first. A save without a base
// (the person chose to keep theirs, or copies a layout onto another site) writes whatever is stored.

const (
	// MaxDashboardLayoutEntries bounds a layout: the dashboard has under twenty widgets, and Funnels may repeat.
	MaxDashboardLayoutEntries = 40
	// MaxDashboardLayoutBytes matches migration 276's CHECK.
	MaxDashboardLayoutBytes = 8192
)

var (
	// A widget, and for one that may be there more than once its instance: `funnels`, `funnels:2`.
	dashboardWidgetIDRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}(:[1-9][0-9]{0,2})?$`)
	dashboardWidgetViewRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	dashboardWidgetSizes  = map[string]bool{"s": true, "m": true, "l": true, "xl": true, "row": true}
	// A revision, as the database writes it: microseconds since the epoch.
	dashboardLayoutRevisionRe = regexp.MustCompile(`^[0-9]{1,19}$`)
)

// DashboardLayoutEntry is one widget of a layout: which widget, its size, and for some widgets the view it shows
// (a compact block's Referrers or Countries, Key numbers' one number), the funnel it draws, or the event it counts
// (the one-event tile: an event name as Pulse stores one, internal/eventname).
type DashboardLayoutEntry struct {
	ID     string `json:"id"`
	Size   string `json:"size"`
	View   string `json:"view,omitempty"`
	Funnel string `json:"funnel,omitempty"`
	Event  string `json:"event,omitempty"`
}

// ParseDashboardLayout checks a layout's shape and returns it re-encoded (unknown keys refused, so nothing but these
// five fields is ever stored). The second value is a message for the 400 when it is not valid.
func ParseDashboardLayout(raw json.RawMessage) (json.RawMessage, string) {
	if len(raw) == 0 || len(raw) > MaxDashboardLayoutBytes {
		return nil, "layout must be a list of at most 8 KB"
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var entries []DashboardLayoutEntry
	if err := dec.Decode(&entries); err != nil || entries == nil {
		return nil, "layout must be a list of widgets, each with id and size"
	}
	if dec.More() {
		return nil, "layout must be a single list"
	}
	if len(entries) > MaxDashboardLayoutEntries {
		return nil, "layout holds too many widgets"
	}
	for _, e := range entries {
		switch {
		case !dashboardWidgetIDRe.MatchString(e.ID):
			return nil, "a widget id is not valid"
		case !dashboardWidgetSizes[e.Size]:
			return nil, "a widget size is not valid"
		case e.View != "" && !dashboardWidgetViewRe.MatchString(e.View):
			return nil, "a widget view is not valid"
		case e.Funnel != "" && uuid.Validate(e.Funnel) != nil:
			return nil, "a widget funnel is not valid"
		case e.Event != "" && (len(e.Event) > eventname.MaxLen || !eventname.Pattern.MatchString(e.Event)):
			return nil, "a widget event is not valid"
		}
	}
	out, err := json.Marshal(entries)
	if err != nil || len(out) > MaxDashboardLayoutBytes {
		return nil, "layout must be a list of at most 8 KB"
	}
	return out, ""
}

// * DashboardLayoutStore is what the dashboard-layout handlers need of the database.
type DashboardLayoutStore interface {
	SiteAccessStore
	GetSiteDashboardLayoutRevision(ctx context.Context, siteID string) (json.RawMessage, string, error)
	SetSiteDashboardLayout(ctx context.Context, siteID string, layout json.RawMessage, base *string) (string, bool, error)
	DeleteSiteDashboardLayout(ctx context.Context, siteID string, base *string) (bool, error)
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// MountDashboardLayoutSurface registers the dashboard-layout routes on the team-scoped group, after the team is
// resolved. Every team has them since 30-11-2026, when the dashboard widgets left their beta. Reading needs only the
// site's team; arranging and resetting need sites.edit, because the layout is the team's.
func MountDashboardLayoutSurface(g *gin.RouterGroup, db DashboardLayoutStore,
	requirePerm func(permissions.Permission) gin.HandlerFunc) {
	g.GET("/sites/:id/dashboard-layout", GetDashboardLayoutHandler(db))
	g.PUT("/sites/:id/dashboard-layout", requirePerm(permissions.SitesEdit), PutDashboardLayoutHandler(db))
	g.DELETE("/sites/:id/dashboard-layout", requirePerm(permissions.SitesEdit), DeleteDashboardLayoutHandler(db))
}

// layoutResponse is the share link's answer: the layout, null for the standard dashboard. A share link never writes,
// so it is given no revision.
func layoutResponse(c *gin.Context, layout json.RawMessage) {
	if layout == nil {
		layout = json.RawMessage("null")
	}
	c.JSON(http.StatusOK, gin.H{"layout": layout})
}

// memberLayoutResponse is the one answer shape of every member read and write: the layout (null for the standard
// dashboard) and its revision ("" for the standard dashboard), which a later save names as its base.
func memberLayoutResponse(c *gin.Context, status int, layout json.RawMessage, revision string, extra gin.H) {
	if layout == nil {
		layout = json.RawMessage("null")
	}
	body := gin.H{"layout": layout, "revision": revision}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(status, body)
}

// layoutConflict answers a save whose base no longer matches: 409, with the layout stored now and its revision, so
// the page can show theirs without another read.
func layoutConflict(c *gin.Context, db DashboardLayoutStore, siteID string) {
	layout, revision, err := db.GetSiteDashboardLayoutRevision(c.Request.Context(), siteID)
	if err != nil {
		slog.Error("failed to read dashboard layout after a conflict", "error", err, "siteID", siteID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the dashboard layout"})
		return
	}
	memberLayoutResponse(c, http.StatusConflict, layout, revision, gin.H{
		"error": "Someone else changed this layout.",
		"code":  "layout_changed",
	})
}

// validBase reports whether a save's base is "" (the standard dashboard) or a revision.
func validBase(base *string) bool {
	return base == nil || *base == "" || dashboardLayoutRevisionRe.MatchString(*base)
}

// * GetDashboardLayoutHandler answers a member with the site's layout.
func GetDashboardLayoutHandler(db DashboardLayoutStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		layout, revision, err := db.GetSiteDashboardLayoutRevision(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to read dashboard layout", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the dashboard layout"})
			return
		}
		memberLayoutResponse(c, http.StatusOK, layout, revision, nil)
	}
}

// * PutDashboardLayoutRequest is the body of an arrange. Base is the revision the arrangement started from ("" for
// the standard dashboard); left out, the save replaces whatever is stored.
type PutDashboardLayoutRequest struct {
	Layout json.RawMessage `json:"layout"`
	Base   *string         `json:"base"`
}

// * PutDashboardLayoutHandler stores the site's layout for the whole team.
func PutDashboardLayoutHandler(db DashboardLayoutStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		var req PutDashboardLayoutRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "code": "invalid_request"})
			return
		}
		layout, msg := ParseDashboardLayout(req.Layout)
		if msg != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": msg, "code": "invalid_layout"})
			return
		}
		if !validBase(req.Base) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "base is not a revision", "code": "invalid_layout"})
			return
		}
		revision, ok, err := db.SetSiteDashboardLayout(c.Request.Context(), siteID, layout, req.Base)
		if err != nil {
			slog.Error("failed to store dashboard layout", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save the dashboard layout"})
			return
		}
		if !ok {
			layoutConflict(c, db, siteID)
			return
		}
		writeDashboardLayoutAudit(c, db, "site_dashboard_layout_changed", siteID)
		memberLayoutResponse(c, http.StatusOK, layout, revision, nil)
	}
}

// * DeleteDashboardLayoutHandler puts the site back on the standard dashboard.
func DeleteDashboardLayoutHandler(db DashboardLayoutStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		// ?base= as for an arrange: the revision the reset started from, "" for the standard dashboard.
		var base *string
		if v, given := c.GetQuery("base"); given {
			base = &v
		}
		if !validBase(base) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "base is not a revision", "code": "invalid_layout"})
			return
		}
		ok, err := db.DeleteSiteDashboardLayout(c.Request.Context(), siteID, base)
		if err != nil {
			slog.Error("failed to reset dashboard layout", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reset the dashboard layout"})
			return
		}
		if !ok {
			layoutConflict(c, db, siteID)
			return
		}
		writeDashboardLayoutAudit(c, db, "site_dashboard_layout_reset", siteID)
		memberLayoutResponse(c, http.StatusOK, nil, "", nil)
	}
}

// * writeDashboardLayoutAudit appends a best-effort org_audit_log row naming who changed the team's layout. The
// layout itself is not copied into the log.
func writeDashboardLayoutAudit(c *gin.Context, db DashboardLayoutStore, action, siteID string) {
	orgIDStr := c.GetString("organizationID")
	if orgIDStr == "" {
		return
	}
	var actorPtr *string
	if uid := c.GetString("userID"); uid != "" {
		actorPtr = &uid
	}
	if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorPtr, nil, action, "site", map[string]string{"site_id": siteID}); err != nil {
		slog.Error("audit log write failed", "error", err, "action", action, "orgID", orgIDStr)
	}
}

// PublicDashboardLayoutStore is the one read the share link's layout route needs.
type PublicDashboardLayoutStore interface {
	GetSiteDashboardLayout(ctx context.Context, siteID string) (json.RawMessage, error)
}

// * PublicDashboardLayoutHandler answers a share link (and the demo) with the site's layout, the team's (W19), or null
// for the standard dashboard. The layout names widgets and their sizes; it carries no visitor data.
func PublicDashboardLayoutHandler(db PublicDashboardLayoutStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID := c.Param("id")
		site := publicShareSite(c, siteID)
		if site == nil {
			return
		}
		layout, err := db.GetSiteDashboardLayout(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to read dashboard layout for a share link", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the dashboard layout"})
			return
		}
		layoutResponse(c, layout)
	}
}
