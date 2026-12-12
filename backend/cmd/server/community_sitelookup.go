//go:build community

package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"

	"github.com/ciphera/pulse-backend/internal/ceauth"
	"github.com/gin-gonic/gin"
)

// setupState is what the site look-up's guard needs from the edition's accounts (ceauth.Service).
type setupState interface {
	SetupOpen(ctx context.Context) (bool, error)
	SetupCodeMatches(code string) bool
}

// siteLookupGuard keeps the public site look-up (POST /api/tools/site-lookup and its picture) to the first run (review
// F6, an internal note). The dashboard asks it only while the server has no
// account: the first person gives the site, then makes the account, and an invited person skips the site. After that
// it would let anyone on the internet make this server fetch a homepage and, with the browser profile, load it in
// Chrome, so both routes answer 404 once the first account exists, as routes that were never mounted would. Before
// that they take the setup code (review F1, internal/ceauth/setupcode.go), as the first account does: the first run's
// page sends it, and nobody else has it.
func (c *cloudServices) siteLookupGuard(limit gin.HandlerFunc) gin.HandlerFunc {
	if c.auth == nil {
		// * Accounts are mounted before this (main.go); without them no first run can happen either.
		return func(ctx *gin.Context) { ctx.AbortWithStatus(http.StatusNotFound) }
	}
	return guardToFirstRun(c.auth, limit)
}

// guardToFirstRun answers 404 once state says the first account exists, and runs limit (which runs the handler) only
// before that, and only for a request that carries the setup code (403 and the first run's own sentence otherwise).
// The closed answer is remembered: accounts are not unmade in the normal course, so after the first run a request
// costs no database read. If every account is later removed, a restart opens it again, and until then the first-run
// page shows "use this address", which never blocks it. A failed read answers 503 and keeps nothing.
func guardToFirstRun(state setupState, limit gin.HandlerFunc) gin.HandlerFunc {
	var closed atomic.Bool
	return func(ctx *gin.Context) {
		if closed.Load() {
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
		open, err := state.SetupOpen(ctx.Request.Context())
		if err != nil {
			slog.Error("site look-up: count accounts", "error", err)
			ctx.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "unavailable"})
			return
		}
		if !open {
			closed.Store(true)
			ctx.AbortWithStatus(http.StatusNotFound)
			return
		}
		if !state.SetupCodeMatches(ctx.GetHeader(ceauth.SetupCodeHeader)) {
			ctx.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": ceauth.SetupCodeRefused, "code": "setup_code"})
			return
		}
		limit(ctx)
	}
}
