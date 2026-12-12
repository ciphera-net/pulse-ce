package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/gin-gonic/gin"
)

// * routerWithInternalAuth builds the same shape main.go does: a /internal group
// * with the auth middleware, and one route behind it that records whether it ran.
func routerWithInternalAuth(cfg *config.Config, reached *bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	g.POST("/thing", func(c *gin.Context) {
		*reached = true
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	return r
}

func TestInternalAuthMiddleware(t *testing.T) {
	const secret = "test-internal-secret"

	cases := []struct {
		name           string
		configured     string
		header         string
		sendHeader     bool
		wantStatus     int
		wantHandlerRun bool
	}{
		{
			name:           "correct secret reaches the handler",
			configured:     secret,
			header:         secret,
			sendHeader:     true,
			wantStatus:     http.StatusOK,
			wantHandlerRun: true,
		},
		{
			name:       "missing header is rejected",
			configured: secret,
			sendHeader: false,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "wrong secret is rejected",
			configured: secret,
			header:     "wrong-secret",
			sendHeader: true,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "a prefix of the secret is rejected",
			configured: secret,
			header:     secret[:len(secret)-1],
			sendHeader: true,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "the secret plus a suffix is rejected",
			configured: secret,
			header:     secret + "x",
			sendHeader: true,
			wantStatus: http.StatusUnauthorized,
		},
		// * Fail closed. An unset key must never widen into "allow all" —
		// * a deploy that forgets the secret should break the caller loudly, not open
		// * org deletion and ownership transfer to the internet.
		{
			name:       "unconfigured secret rejects even an empty header",
			configured: "",
			header:     "",
			sendHeader: true,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unconfigured secret rejects a supplied header",
			configured: "",
			header:     "anything",
			sendHeader: true,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unconfigured secret rejects a missing header",
			configured: "",
			sendHeader: false,
			wantStatus: http.StatusUnauthorized,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := false
			r := routerWithInternalAuth(&config.Config{InternalSecretWarden: tc.configured}, &reached)

			req := httptest.NewRequest(http.MethodPost, "/internal/thing", nil)
			if tc.sendHeader {
				req.Header.Set("X-Internal-Secret", tc.header)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status: got %d, want %d", w.Code, tc.wantStatus)
			}
			if reached != tc.wantHandlerRun {
				t.Errorf("handler reached = %v, want %v — an aborted request must not run the handler",
					reached, tc.wantHandlerRun)
			}
		})
	}
}

// * SEC-14: each caller's key opens only its own group. The router mirrors main.go:
// * an authenticated /internal parent, then one group per caller.
func routerWithCallerGroups(cfg *config.Config, reached *string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	id := g.Group("", RequireInternalCaller("users", InternalCallerID))
	id.GET("/users/:user_id/erase-blockers", func(c *gin.Context) { *reached = "users"; c.Status(http.StatusOK) })
	admin := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	admin.GET("/orgs", func(c *gin.Context) { *reached = "admin"; c.Status(http.StatusOK) })
	return r
}

func TestInternalCallerScoping(t *testing.T) {
	const (
		shared = "shared-secret-shared-secret-shared-00"
		warden = "warden-secret-warden-secret-warden-00"
		idKey  = "id-secret-id-secret-id-secret-id-00000"
	)
	full := &config.Config{InternalSecretWarden: warden, InternalSecretID: idKey}

	cases := []struct {
		name   string
		cfg    *config.Config
		path   string
		header string
		want   int
	}{
		{"warden key opens admin", full, "/internal/admin/orgs", warden, http.StatusOK},
		{"warden key is refused on the erasure group", full, "/internal/users/u/erase-blockers", warden, http.StatusForbidden},
		{"id key opens the erasure group", full, "/internal/users/u/erase-blockers", idKey, http.StatusOK},
		{"id key is refused on admin", full, "/internal/admin/orgs", idKey, http.StatusForbidden},
		{"unknown secret is unauthenticated", full, "/internal/admin/orgs", "nope", http.StatusUnauthorized},
		// * SEC-14 step 6: the estate-wide shared secret opens nothing here any more.
		{"the old shared secret opens neither admin", full, "/internal/admin/orgs", shared, http.StatusUnauthorized},
		{"the old shared secret opens neither erasure", full, "/internal/users/u/erase-blockers", shared, http.StatusUnauthorized},
		// * An unset per-caller key matches nothing, not the empty header.
		{"empty header is unauthenticated", full, "/internal/admin/orgs", "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := ""
			r := routerWithCallerGroups(tc.cfg, &reached)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("X-Internal-Secret", tc.header)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status: got %d, want %d", w.Code, tc.want)
			}
			if (tc.want == http.StatusOK) != (reached != "") {
				t.Fatalf("handler reached = %q with status %d", reached, w.Code)
			}
		})
	}
}
