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

func TestParseWeek(t *testing.T) {
	if w, err := parseWeek(""); err != nil || !w.IsZero() {
		t.Errorf("empty means the last whole week: %v %v", w, err)
	}
	if w, err := parseWeek("2026-11-02"); err != nil || w.Format("2006-01-02") != "2026-11-02" || w.Location() != time.UTC {
		t.Errorf("a Monday: %v %v", w, err)
	}
	for _, bad := range []string{"2026-11-03", "02-11-2026", "monday", "2026-11-02T00:00:00Z"} {
		if _, err := parseWeek(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// TestWeeklySummaryRoutesRefuseBadInput: the test send is a write, so X-Operator-Id is required before anything is
// read or sent, and every id must be a UUID. (The member check and the send are pinned in internal/jobs.)
func TestWeeklySummaryRoutesRefuseBadInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	job := jobs.NewWeeklySummaryJob(nil, nil, nil, jobs.WeeklySummaryConfig{}, time.Now)
	r := gin.New()
	r.GET("/preview", AdminWeeklySummaryPreviewHandler(job))
	r.POST("/test-send", AdminWeeklySummaryTestSendHandler(job))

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
		{"preview on a Tuesday", http.MethodGet, "/preview?organization_id=" + org + "&week=2026-11-03", "", nil},
		{"test send without an operator", http.MethodPost, "/test-send", string(good), nil},
		{"test send with a non-UUID operator", http.MethodPost, "/test-send", string(good), map[string]string{OperatorIDHeader: "me"}},
		{"test send to a non-UUID user", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"someone"}`, op},
		{"test send with a malformed body", http.MethodPost, "/test-send", `{`, op},
	} {
		if got := do(tc.method, tc.path, tc.body, tc.header); got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, got)
		}
	}
}
