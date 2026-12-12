package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"syscall"

	"github.com/gin-gonic/gin"
)

// * RecoveryMiddleware answers a handler's panic with a 500, as gin.Recovery did, and logs the panic's value and its
// * stack: never the request. It takes gin.Recovery's place on every engine (R90, 04-12-2026).
// *
// * 🔴 Why not gin's. gin.Recovery prints the request's first line and every header but Authorization when the panic
// * is a broken connection, and for every panic in gin's debug mode, which is every environment but production
// * (main.go sets release mode only there). That is a report link's token or an install link's id in the path, a
// * session cookie, and the visitor's address in X-Forwarded-For, written to a log kept for days
// * (an internal note, X3 and O5). Nothing of gin's recovery is used here, so no
// * mode and no writer of gin's can bring the request back.
// *
// * A log line of it carries the route's pattern as it was registered ("/api/v1/public/reports/:token", never the
// * path that matched it), the method, the panic's value and the stack. A connection the client closed is no fault
// * of ours: it is one line naming its kind and nothing else (the error's text names the addresses of both ends), and
// * no answer is written to it, as gin did.
func RecoveryMiddleware() gin.HandlerFunc {
	return recoveryWith(slog.Default)
}

// recoveryWith is RecoveryMiddleware writing to logger (a test's own).
func recoveryWith(logger func() *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			route := c.FullPath()
			if kind := connectionGone(rec); kind != "" {
				logger().Warn("a handler stopped: the client's connection is gone", "route", route, "kind", kind)
				c.Abort()
				return
			}
			logger().Error("panic recovered", "route", route, "method", c.Request.Method,
				"error", fmt.Sprint(rec), "stack", string(debug.Stack()))
			c.AbortWithStatus(http.StatusInternalServerError)
		}()
		c.Next()
	}
}

// connectionGone names the kind of a panic that says the client's connection is gone ("broken_pipe",
// "connection_reset" or "aborted": the three gin treats so), "" for any other.
func connectionGone(rec any) string {
	err, ok := rec.(error)
	if !ok {
		return ""
	}
	switch {
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, http.ErrAbortHandler):
		return "aborted"
	}
	return ""
}
