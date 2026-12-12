package api

import (
	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/features"
)

// RequireFeature closes a route while flag is off for the request's person and team (OPS-27).
// Mount it AFTER ResolveTeam/RequireTeam, so the team it evaluates is the one the request was
// authorised for, never a header the caller merely sent.
//
// 🔑 The dashboard hides a beta's screens using GET /api/v1/me's per-team `features`, but that
// list is advice, not a control: the frontend is a public repository, so the screen and the
// route it calls are visible to anyone. This is the control.
//
// A closed route answers exactly what the router answers for a path nothing is mounted on (the
// kill switches' respondAsUnmounted), not a 403 and not a JSON 404, so a beta's endpoints do not
// announce themselves. Machine requests (API keys) carry no user: they are evaluated for the team
// alone.
func RequireFeature(flags features.Flags, flag string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !flags.Enabled(flag, requestSubject(c)) {
			respondAsUnmounted(c)
			return
		}
		c.Next()
	}
}

// requestSubject is who a flag is evaluated for on a request: the signed-in person and the team
// ResolveTeam authorised, as AuthMiddleware and ResolveTeam leave them in the context.
func requestSubject(c *gin.Context) features.Subject {
	return features.Subject{UserID: c.GetString("userID"), OrganizationID: c.GetString("organizationID")}
}
