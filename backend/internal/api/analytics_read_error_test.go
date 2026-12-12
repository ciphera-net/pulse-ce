package api

import (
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

// TestRespondAnalyticsReadError pins how a failed analytics read answers since PUL-16 removed the
// Postgres fallback: ClickHouse down, busy, behind or slow is temporary (503 + Retry-After); a
// request over the row guard is too large (422, asking for a shorter range); anything else keeps
// the route's generic 500. The body never carries the underlying error text. An import whose
// ClickHouse copy is not ready is temporary too, with a message of its own.
//
// MUTATION CHECK: collapsing respondAnalyticsReadError to the old blanket 500 fails every case
// but "other"; dropping its ErrImportedHistoryNotReady case leaves the generic temporary 503 (the
// helper still lists the sentinel) and fails the "imported history not ready" case on its message.
func TestRespondAnalyticsReadError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	secret := "secret-internal-detail"
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantRetry  bool
	}{
		{"unavailable", fmt.Errorf("lists: %w (%s)", database.ErrClickHouseUnavailable, secret), http.StatusServiceUnavailable, true},
		{"busy", fmt.Errorf("stage: %w (%s)", errDashboardCHBusy, secret), http.StatusServiceUnavailable, true},
		{"stale watermark", fmt.Errorf("lists: %w (%s)", chdash.ErrWatermarkStale, secret), http.StatusServiceUnavailable, true},
		{"too many rows", fmt.Errorf("event_properties: %w (%s)", chdash.ErrTooManyRows, secret), http.StatusUnprocessableEntity, false},
		// * An import whose ClickHouse copy is not ready: temporary, so a retry is told to come back.
		{"imported history not ready", fmt.Errorf("stats: %w (%s)", database.ErrImportedHistoryNotReady, secret), http.StatusServiceUnavailable, true},
		{"other", errors.New(secret), http.StatusInternalServerError, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			respondAnalyticsReadError(c, tc.err, "Failed to get top pages")
			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if got := w.Header().Get("Retry-After") != ""; got != tc.wantRetry {
				t.Errorf("Retry-After present = %v, want %v", got, tc.wantRetry)
			}
			if strings.Contains(w.Body.String(), secret) {
				t.Errorf("body leaks the underlying error: %s", w.Body.String())
			}
			if tc.name == "other" && !strings.Contains(w.Body.String(), "Failed to get top pages") {
				t.Errorf("a generic failure lost the route's own message: %s", w.Body.String())
			}
			// * The wait says what it is for, and is not the generic "temporarily unavailable".
			if tc.name == "imported history not ready" && !strings.Contains(w.Body.String(), "Imported history is still being prepared") {
				t.Errorf("a copy that is not ready answered without saying so: %s", w.Body.String())
			}
			if tc.name != "imported history not ready" && strings.Contains(w.Body.String(), "Imported history") {
				t.Errorf("%s answered with the imported-history message: %s", tc.name, w.Body.String())
			}
		})
	}
}
