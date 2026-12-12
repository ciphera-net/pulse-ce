//go:build community

package api

import (
	"context"
	"net/http"
	"time"
)

// verifyByIntrospection is Cloud's staging path (SESSION_VERIFY=introspect, session_introspect.go), which asks Ciphera
// ID about each session. The Community Edition verifies its sessions locally and its config refuses any other mode,
// so this is never reached; if it ever were, it refuses the request.
func verifyByIntrospection(_ context.Context, _ string, _ time.Time) (string, int, string) {
	return "", http.StatusUnauthorized, "Invalid token"
}
