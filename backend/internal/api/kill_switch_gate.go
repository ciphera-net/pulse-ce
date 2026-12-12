package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/features"
)

// killSwitchKeyPrefix is where a request keeps its answer to a kill switch (see killSwitchEngaged).
const killSwitchKeyPrefix = "killswitch:"

// killSwitchEngaged says whether the kill switch flag is engaged for this request, and asks the
// Flags once per request. Two middleware can gate on the same switch (CORS, which runs before
// routing, and the gate on the route), and they must agree about one request: asked twice, a flip
// between the two questions would hand a request half of each answer.
func killSwitchEngaged(c *gin.Context, flags features.Flags, flag string, failClosed bool) bool {
	key := killSwitchKeyPrefix + flag
	if v, ok := c.Get(key); ok {
		if engaged, ok := v.(bool); ok {
			return engaged
		}
	}
	engaged := flags.Disabled(flag, failClosed)
	c.Set(key, engaged)
	return engaged
}

// KillSwitchGate serves the routes behind it until the kill switch flag is engaged. Engaged, it
// answers exactly as the router answers a path nothing is mounted on, and nothing behind it runs:
// not the handler, and not the authentication, rate limiting and logging in front of the handler
// either, which would otherwise answer 401, 400 or 429 to a request that should be a plain 404.
//
// The surfaces it guards are mounted at boot, so the router cannot stop answering them by itself,
// and tests pin each one's off state byte for byte against the router's own 404. failClosed is what
// the switch does until the rules have loaded (features.FailOpen for a surface that serves
// callers, which keeps serving while Unleash has never answered).
//
// 🔑 Mount it FIRST on a group (router.Group("", gate)) and register the surface through that
// group: a route added later is then gated by construction, not by its author remembering to.
//
// Two limits, both pinned in kill_switch_gate_test.go. gin redirects a trailing-slash variant of
// a registered path to the registered path before any middleware runs, so with the switch engaged
// "POST /oauth/token/" is that redirect and then the 404, not the 404 itself. And the 404 is
// written here, in the middle of the chain, where the router writes it after the whole chain has
// run: a middleware that edited headers after c.Next() would not reach this answer. None in this
// server does (the chain is built in cmd/server/main.go).
func KillSwitchGate(flags features.Flags, flag string, failClosed bool) gin.HandlerFunc {
	if flags == nil {
		// * A gate without Flags would never engage, and a kill switch that cannot be flipped is
		// * worse than a server that does not start.
		panic("api: KillSwitchGate needs the feature flags that carry " + flag)
	}
	return func(c *gin.Context) {
		if killSwitchEngaged(c, flags, flag, failClosed) {
			respondAsUnmounted(c)
			return
		}
		c.Next()
	}
}

// respondAsUnmounted writes what gin writes when no route matches (its serveError with the default
// 404 body), for a request that did match one. The tests compare it with a real unmounted path, so
// a gin upgrade that changes the answer fails there.
func respondAsUnmounted(c *gin.Context) {
	c.Abort()
	c.Status(http.StatusNotFound)
	c.Writer.Header()["Content-Type"] = []string{gin.MIMEPlain}
	_, _ = c.Writer.WriteString("404 page not found")
}
