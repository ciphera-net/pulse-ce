//go:build !community

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestCEPingHandler: a well-formed check-in is recorded and answered with the configured release; anything else is
// refused before it is recorded.
func TestCEPingHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	type rec struct{ id, version string }
	var got []rec
	record := func(_ context.Context, id, version string) error { got = append(got, rec{id, version}); return nil }
	cfg := &config.Config{CELatestVersion: "1.3.0", CELatestSecurity: true,
		CEReleaseURL: "https://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0"}
	r := gin.New()
	r.POST("/api/v1/ce/ping", CEPingHandler(record, cfg))
	call := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ce/ping", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	const id = "0b8f4e0e-3c1a-4d5e-9f00-112233445566"
	w := call(`{"install_id":"` + id + `","version":"1.2.0"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("a good check-in: %d %s", w.Code, w.Body)
	}
	var ans cePingAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil || ans.LatestVersion != "1.3.0" || !ans.Security ||
		ans.ReleaseURL == "" {
		t.Errorf("answer %s (%v)", w.Body, err)
	}
	if len(got) != 1 || got[0] != (rec{id, "1.2.0"}) {
		t.Errorf("recorded %v", got)
	}
	for _, bad := range []string{
		`{"install_id":"not-an-id","version":"1.2.0"}`,
		`{"install_id":"` + id + `","version":"1.2"}`,
		`{"install_id":"` + id + `","version":"1.2.0","sites":3}`,
		`{"install_id":"` + id + `","version":"` + strings.Repeat("9", 600) + `"}`,
		`not json`,
	} {
		if w := call(bad); w.Code != http.StatusBadRequest {
			t.Errorf("%.60s: %d, want 400", bad, w.Code)
		}
	}
	if len(got) != 1 {
		t.Errorf("a refused check-in was recorded: %v", got)
	}
	// * No release configured: the answer names none.
	if ans := cePingAnswerFor(&config.Config{}); ans != (cePingAnswer{}) {
		t.Errorf("no release configured: %+v", ans)
	}
	if ans := cePingAnswerFor(&config.Config{CELatestVersion: "1.3.0", CEReleaseURL: "http://insecure.example"}); ans.ReleaseURL != "" {
		t.Errorf("a release address that is not https was answered: %+v", ans)
	}
}
