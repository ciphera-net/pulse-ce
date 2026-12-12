//go:build !community

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/jobs"
)

func TestParseMonth(t *testing.T) {
	if m, err := parseMonth(""); err != nil || !m.IsZero() {
		t.Errorf("empty means the last whole month: %v %v", m, err)
	}
	if m, err := parseMonth("2026-11-01"); err != nil || m.Format("2006-01-02") != "2026-11-01" || m.Location() != time.UTC {
		t.Errorf("a first day: %v %v", m, err)
	}
	for _, bad := range []string{"2026-11-02", "2026-11-30", "2026-11", "01-11-2026", "november", "2026-11-01T00:00:00Z", "2026-13-01"} {
		if _, err := parseMonth(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// TestMonthlySummaryRoutesRefuseBadInput: the test send is a write, so X-Operator-Id is required before anything is
// read or sent, and every id must be a UUID. (The member check and the send are pinned in internal/jobs.)
func TestMonthlySummaryRoutesRefuseBadInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	job := jobs.NewMonthlySummaryJob(nil, nil, nil, jobs.MonthlySummaryConfig{}, time.Now)
	r := gin.New()
	r.GET("/preview", AdminMonthlySummaryPreviewHandler(job))
	r.POST("/test-send", AdminMonthlySummaryTestSendHandler(job))

	do := func(method, path, body string, header map[string]string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range header {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	const org, user = "11111111-1111-4111-8111-111111111111", "33333333-3333-4333-8333-333333333333"
	good, _ := json.Marshal(map[string]string{"organization_id": org, "user_id": user})
	op := map[string]string{OperatorIDHeader: "55555555-5555-4555-8555-555555555555"}

	for _, tc := range []struct {
		name, method, path, body string
		header                   map[string]string
	}{
		{"preview without an organization", http.MethodGet, "/preview", "", nil},
		{"preview with a slug", http.MethodGet, "/preview?organization_id=ciphera", "", nil},
		{"preview on the 2nd", http.MethodGet, "/preview?organization_id=" + org + "&month=2026-11-02", "", nil},
		{"test send without an operator", http.MethodPost, "/test-send", string(good), nil},
		{"test send with a non-UUID operator", http.MethodPost, "/test-send", string(good), map[string]string{OperatorIDHeader: "me"}},
		{"test send to a non-UUID user", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"someone"}`, op},
		{"test send on the 2nd", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"` + user + `","month":"2026-11-02"}`, op},
		{"test send with a malformed body", http.MethodPost, "/test-send", `{`, op},
	} {
		if got := do(tc.method, tc.path, tc.body, tc.header); got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, got)
		}
	}
}
