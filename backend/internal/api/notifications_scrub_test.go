//go:build !community

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestInternalScrubUserNotificationsHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const secret = "test-internal-secret"
	cfg := &config.Config{InternalSecretID: secret}
	// NewTestClient returns a non-nil *Client that panics on actual query
	// execution — fine here because the handler's DB call will error out and
	// we only exercise the auth / validation paths without a live DB.
	db := database.NewTestClient()

	// * Mirrors how main.go wires /internal: the X-Internal-Secret check lives on the
	// * group, not in the handler.
	setup := func() *gin.Engine {
		r := gin.New()
		g := r.Group("/internal")
		g.Use(InternalAuthMiddleware(cfg))
		g.POST("/users/:user_id/scrub-notifications",
			InternalScrubUserNotificationsHandler(db, cfg, nil))
		return r
	}

	validUserID := uuid.New().String()

	t.Run("missing secret returns 401", func(t *testing.T) {
		r := setup()
		req := httptest.NewRequest(http.MethodPost,
			"/internal/users/"+validUserID+"/scrub-notifications", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d", w.Code)
		}
	})

	t.Run("wrong secret returns 401", func(t *testing.T) {
		r := setup()
		req := httptest.NewRequest(http.MethodPost,
			"/internal/users/"+validUserID+"/scrub-notifications", nil)
		req.Header.Set("X-Internal-Secret", "wrong-secret")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d", w.Code)
		}
	})

	t.Run("invalid user_id returns 400", func(t *testing.T) {
		r := setup()
		req := httptest.NewRequest(http.MethodPost,
			"/internal/users/not-a-uuid/scrub-notifications", nil)
		req.Header.Set("X-Internal-Secret", secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("expected 400, got %d", w.Code)
		}
	})

	// With a valid secret and UUID the handler reaches the DB call which will
	// fail because NewTestClient has no real connection. The handler converts
	// that to a 500 (non-panic), demonstrating the error path is exercised.
	t.Run("valid secret + uuid reaches db (returns 500 without real DB)", func(t *testing.T) {
		r := setup()
		req := httptest.NewRequest(http.MethodPost,
			"/internal/users/"+validUserID+"/scrub-notifications", nil)
		req.Header.Set("X-Internal-Secret", secret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		// 200 (live DB) or 500 (no DB) are both acceptable; anything else is a bug.
		if w.Code != http.StatusOK && w.Code != http.StatusInternalServerError {
			t.Errorf("expected 200 or 500, got %d", w.Code)
		}
	})
}
