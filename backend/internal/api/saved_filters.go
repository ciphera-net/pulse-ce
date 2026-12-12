package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

const (
	// MaxSavedFilterNameLen and MaxSavedFiltersLen are the runes a saved filter's name and filters string may
	// hold; they match the CHECK constraints of migration 274.
	MaxSavedFilterNameLen = 60
	MaxSavedFiltersLen    = 2000
)

// * SavedFiltersStore is what the saved-filters handlers need of the database.
type SavedFiltersStore interface {
	SiteAccessStore
	ListSavedFilters(ctx context.Context, siteID string) ([]database.SavedFilter, error)
	CreateSavedFilter(ctx context.Context, siteID, name, filters string) (*database.SavedFilter, error)
	DeleteSavedFilter(ctx context.Context, siteID, savedFilterID string) (string, error)
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// MountSavedFiltersSurface registers the saved-filters routes on the team-scoped group, after the team is resolved.
// Listing needs only the site's team; saving and deleting need sites.edit. They were the saved-filters beta until
// 16-11-2026, when saved filters went to every team, and no flag gates them any more.
func MountSavedFiltersSurface(g *gin.RouterGroup, db SavedFiltersStore,
	requirePerm func(permissions.Permission) gin.HandlerFunc) {
	g.GET("/sites/:id/saved-filters", ListSavedFiltersHandler(db))
	g.POST("/sites/:id/saved-filters", requirePerm(permissions.SitesEdit), CreateSavedFilterHandler(db))
	g.DELETE("/sites/:id/saved-filters/:savedFilterID", requirePerm(permissions.SitesEdit), DeleteSavedFilterHandler(db))
}

// * savedFilterError writes a 4xx with the flat {"error": "..."} shape funnels use, plus a machine code.
func savedFilterError(c *gin.Context, status int, code, message string) {
	c.JSON(status, gin.H{"error": message, "code": code})
}

// * ListSavedFiltersHandler lists a site's saved filters, newest first.
func ListSavedFiltersHandler(db SavedFiltersStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		list, err := db.ListSavedFilters(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to list saved filters", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list saved filters"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"saved_filters": list})
	}
}

// * CreateSavedFilterRequest is the body of a create.
type CreateSavedFilterRequest struct {
	Name    string `json:"name"`
	Filters string `json:"filters"`
}

// validSavedFilterName trims name and says whether it is 1 to 60 runes with no control character.
func validSavedFilterName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	if n < 1 || n > MaxSavedFilterNameLen {
		return "", false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return name, true
}

// validSavedFilters says whether filters is a set a page can read: one that parses with the parser the dashboard's
// routes use for their `filters` query parameter (ParsePageFilters: dimension filters and event conditions), or a
// set saved on the Search page (validSearchSet), and holds at least one filter. A view still on ParseFilters refuses
// a condition when the set is applied there, with its own 400; each page lists only the sets it reads.
func validSavedFilters(filters string) bool {
	if n := utf8.RuneCountInString(filters); n < 1 || n > MaxSavedFiltersLen {
		return false
	}
	raw := strings.TrimSpace(filters)
	if parsed, msg := parsePageFilterString(raw); msg == "" && !parsed.Empty() {
		return true
	}
	return validSearchSet(raw)
}

// validSearchSet says whether raw is a set saved on the Search page (beta new-search): at least one keyword filter,
// which only the Search reads take (parseSearchFilterString's rules for it), and beside the keywords only the Search
// page's other kinds, a page, a country or a device, which the dashboard reads as they are (the page keeps the
// dashboard's own values: a country by its two letters). Version 2 only, never Match any: the Search page writes no
// other. A set mixing a keyword with a kind only the dashboard reads fits neither page and is refused.
func validSearchSet(raw string) bool {
	if !strings.HasPrefix(raw, filtersV2Prefix) {
		return false
	}
	var rest []string
	keywords := 0
	for _, part := range strings.Split(strings.TrimPrefix(raw, filtersV2Prefix), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kind, _, _ := strings.Cut(part, "|")
		if strings.TrimSpace(kind) != "keyword" {
			rest = append(rest, part)
			continue
		}
		if f, msg := parseSearchFilterString(filtersV2Prefix + part); msg != "" || len(f) != 1 {
			return false
		}
		keywords++
	}
	if keywords == 0 {
		return false
	}
	if len(rest) == 0 {
		return true
	}
	parsed, msg := parsePageFilterString(filtersV2Prefix + strings.Join(rest, ","))
	if msg != "" || parsed.HasEvents() || parsed.Any {
		return false
	}
	for _, f := range parsed.Dimensions {
		if f.Dimension != "page" && f.Dimension != "country" && f.Dimension != "device" {
			return false
		}
	}
	return true
}

// * CreateSavedFilterHandler saves the filters that are on under a name.
func CreateSavedFilterHandler(db SavedFiltersStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}

		var req CreateSavedFilterRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			savedFilterError(c, http.StatusBadRequest, "invalid_request", "Invalid request body")
			return
		}
		name, ok := validSavedFilterName(req.Name)
		if !ok {
			savedFilterError(c, http.StatusBadRequest, "invalid_name", "name must be 1 to 60 characters with no control characters")
			return
		}
		if !validSavedFilters(req.Filters) {
			savedFilterError(c, http.StatusBadRequest, "invalid_filters", "filters must be a valid, non-empty filters string of at most 2000 characters")
			return
		}

		saved, err := db.CreateSavedFilter(c.Request.Context(), siteID, name, req.Filters)
		switch {
		case errors.Is(err, database.ErrSavedFilterNameTaken):
			savedFilterError(c, http.StatusConflict, "name_taken", "a saved filter with this name already exists on this site")
			return
		case errors.Is(err, database.ErrSavedFilterLimit):
			savedFilterError(c, http.StatusConflict, "limit_reached", "this site already has the most saved filters it can hold: delete one first")
			return
		case err != nil:
			slog.Error("failed to create saved filter", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save filters"})
			return
		}

		writeSavedFilterAudit(c, db, "saved_filter_created", siteID, saved.ID, saved.Name)
		c.JSON(http.StatusCreated, gin.H{"saved_filter": saved})
	}
}

// * DeleteSavedFilterHandler deletes a saved filter of this site.
func DeleteSavedFilterHandler(db SavedFiltersStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		savedFilterID, ok := RequireUUIDParam(c, "savedFilterID")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}

		name, err := db.DeleteSavedFilter(c.Request.Context(), siteID, savedFilterID)
		if errors.Is(err, database.ErrSavedFilterNotFound) {
			savedFilterError(c, http.StatusNotFound, "not_found", "Saved filter not found")
			return
		}
		if err != nil {
			slog.Error("failed to delete saved filter", "error", err, "siteID", siteID, "savedFilterID", savedFilterID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete saved filter"})
			return
		}

		writeSavedFilterAudit(c, db, "saved_filter_deleted", siteID, savedFilterID, name)
		c.Status(http.StatusNoContent)
	}
}

// * writeSavedFilterAudit appends a best-effort org_audit_log row, as writeFunnelAudit does.
func writeSavedFilterAudit(c *gin.Context, db SavedFiltersStore, action, siteID, savedFilterID, name string) {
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
	payload := map[string]string{"site_id": siteID, "saved_filter_id": savedFilterID, "name": name}
	if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorPtr, nil, action, "saved_filter", payload); err != nil {
		slog.Error("audit log write failed", "error", err, "action", action, "orgID", orgIDStr)
	}
}
