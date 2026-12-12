package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The demo site is read-only for its own team (an internal note §5b E8).
//
// It is a synthetic site: its rows are written only by its own generator, and its .example domain resolves
// nowhere. Its team's one member is a real account that holds every permission, so without this fence a reset, a
// delete, a goal or funnel edit, a connection, an import or a report link would corrupt the public demo or reach
// the outside world. Every other site behaves exactly as before.

// DemoSiteStore is the one question DemoSiteReadOnly asks the database; *database.Client answers it.
type DemoSiteStore interface {
	IsDemoSite(ctx context.Context, siteID string) (bool, error)
}

const (
	demoSiteReadOnlyMessage = "The demo site is read-only"
	// demoSiteReadOnlyCode rides on the 403: the dashboard reads a 403 with no code as "this site is in another
	// team" (the note on ResolveTeam), and this one is nothing of the kind.
	demoSiteReadOnlyCode = "DEMO_SITE_READ_ONLY"
	// demoSiteCheckFailedMessage answers a lookup that could not run: the write is refused, not guessed at.
	demoSiteCheckFailedMessage = "Something went wrong on our side. Try again in a moment."

	// demoSitePath is every route the fence covers: this one and everything under it. The pin in
	// cmd/server/demo_site_readonly_test.go keeps it equal to where main.go mounts the protected group.
	demoSitePath = "/api/v1/sites/:id"
)

// demoSiteReadOnlyPosts are the two POSTs under /sites/:id that write nothing to the site, so the demo's own team
// keeps them: the ticket that opens the realtime stream, and the funnel preview (it runs a definition and stores
// nothing). They are matched by route, before any lookup. Widening this list is a decision about what the demo
// may be asked to change, not a routing edit.
var demoSiteReadOnlyPosts = map[string]bool{
	demoSitePath + "/realtime/ticket": true,
	demoSitePath + "/funnels/preview": true,
}

// DemoSiteReadOnly refuses every write under /api/v1/sites/:id when the site is the demo site: 403, whoever asks and
// whatever they are permitted. GET, HEAD and OPTIONS pass, and so do the two read-only POSTs above; an ordinary
// site, and any route outside /sites/:id, passes untouched.
//
// 🔴 MOUNT IT ON `protected` AFTER its authentication, team, CSRF and content-type middleware and BEFORE the first route
// registered on the group: gin gives a group's middleware only to the routes registered after the Use call.
// cmd/server/demo_site_readonly_test.go pins the order and replays every write route of the real route set through it.
//
// A :id that is not a uuid passes through to its handler, which answers it as it always did. The id is looked up as
// the handlers read it, trimmed (RequireUUIDParam trims), and in the one stored form of every spelling uuid.Parse
// takes, so no spelling of the demo site's id reaches a handler. A lookup that fails is a 500 and the write never
// reaches the handler: the fence fails closed.
func DemoSiteReadOnly(store DemoSiteStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		path := c.FullPath()
		if path != demoSitePath && !strings.HasPrefix(path, demoSitePath+"/") {
			c.Next()
			return
		}
		if c.Request.Method == http.MethodPost && demoSiteReadOnlyPosts[path] {
			c.Next()
			return
		}

		siteID := strings.TrimSpace(c.Param("id"))
		if id, err := uuid.Parse(siteID); err == nil {
			siteID = id.String()
		}
		isDemo, err := store.IsDemoSite(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("demo site fence: could not tell whether the site is the demo site; refusing the write", "error", err, "siteID", siteID)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": demoSiteCheckFailedMessage})
			return
		}
		if isDemo {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": demoSiteReadOnlyMessage, "code": demoSiteReadOnlyCode})
			return
		}
		c.Next()
	}
}
