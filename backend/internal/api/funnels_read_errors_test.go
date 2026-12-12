package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The single-funnel stats, trends and breakdown answer a failed read as every other analytics read does
// (respondAnalyticsReadError), and a funnel that is not the site's with 404. They answered 500 for every failure but a
// retired Postgres read: a scan over the guard's budget was a 500 where the list answers 422 asking for a shorter
// range, and an unavailable or busy ClickHouse a 500 where the list answers 503 with Retry-After. The handlers need a
// database for the site check, so the mapping they share is what is tested. The body never carries the error's text.
//
// MUTATION CHECK: answer 500 in respondFunnelReadError for anything that is not sql.ErrNoRows (the old mapping) and
// every case but "not the site's funnel" and "other" fails.
func TestRespondFunnelReadError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "secret-internal-detail"
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantRetry  bool
		wantBody   string
	}{
		{"not the site's funnel", fmt.Errorf("get funnel stats: get funnel by id: %w", sql.ErrNoRows), http.StatusNotFound, false, "Funnel not found"},
		{"over the scan guard's budget", fmt.Errorf("funnels: %w (%s)", chdash.ErrTooManyRows, secret), http.StatusUnprocessableEntity, false, "Choose a shorter range"},
		{"retired Postgres read", fmt.Errorf("funnels: %w (%s)", database.ErrPostgresEventsRetired, secret), http.StatusUnprocessableEntity, false, "Choose a shorter range"},
		{"ClickHouse unavailable", fmt.Errorf("funnels: %w (%s)", database.ErrClickHouseUnavailable, secret), http.StatusServiceUnavailable, true, "temporarily unavailable"},
		{"ClickHouse behind", fmt.Errorf("funnels: %w (%s)", chdash.ErrWatermarkStale, secret), http.StatusServiceUnavailable, true, "temporarily unavailable"},
		{"other", errors.New(secret), http.StatusInternalServerError, false, "Failed to get "},
	}
	for _, what := range []string{"funnel stats", "funnel trends", "funnel breakdown"} {
		for _, tc := range cases {
			t.Run(what+"/"+tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				respondFunnelReadError(c, tc.err, what, "site", "funnel")
				if w.Code != tc.wantStatus {
					t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
				}
				if got := w.Header().Get("Retry-After") != ""; got != tc.wantRetry {
					t.Errorf("Retry-After present = %v, want %v", got, tc.wantRetry)
				}
				if !strings.Contains(w.Body.String(), tc.wantBody) {
					t.Errorf("body %s, want it to say %q", w.Body.String(), tc.wantBody)
				}
				if tc.name == "other" && !strings.Contains(w.Body.String(), "Failed to get "+what) {
					t.Errorf("a generic failure lost the route's own message: %s", w.Body.String())
				}
				if strings.Contains(w.Body.String(), secret) {
					t.Errorf("body leaks the underlying error: %s", w.Body.String())
				}
			})
		}
	}
}
