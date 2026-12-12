//go:build !community

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/jobs"
)

func TestParseYear(t *testing.T) {
	if y, err := parseYear(""); err != nil || !y.IsZero() {
		t.Errorf("empty means the last whole year: %v %v", y, err)
	}
	for in, want := range map[string]string{"2026-01-01": "2026-01-01", "2026": "2026-01-01", " 2027 ": "2027-01-01"} {
		if y, err := parseYear(in); err != nil || y.Format("2006-01-02") != want || y.Location() != time.UTC {
			t.Errorf("%q: %v %v", in, y, err)
		}
	}
	for _, bad := range []string{"2026-02-01", "2026-01-02", "2026-12-31", "2026-13", "26", "twenty", "2026-01-01T00:00:00Z", "01-01-2026"} {
		if _, err := parseYear(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// TestYearlySummaryRoutesRefuseBadInput: the test send is a write, so X-Operator-Id is required before anything is
// read or sent, and every id must be a UUID. (The member check and the send are pinned in internal/jobs.)
func TestYearlySummaryRoutesRefuseBadInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	job := jobs.NewYearlySummaryJob(nil, nil, nil, jobs.YearlySummaryConfig{}, time.Now)
	r := gin.New()
	r.GET("/preview", AdminYearlySummaryPreviewHandler(job))
	r.POST("/test-send", AdminYearlySummaryTestSendHandler(job))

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
		{"preview on the 2nd of January", http.MethodGet, "/preview?organization_id=" + org + "&year=2026-01-02", "", nil},
		{"preview on the 1st of a month", http.MethodGet, "/preview?organization_id=" + org + "&year=2026-02-01", "", nil},
		{"test send without an operator", http.MethodPost, "/test-send", string(good), nil},
		{"test send with a non-UUID operator", http.MethodPost, "/test-send", string(good), map[string]string{OperatorIDHeader: "me"}},
		{"test send to a non-UUID user", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"someone"}`, op},
		{"test send on the 2nd", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"` + user + `","year":"2026-01-02"}`, op},
		{"test send with a malformed body", http.MethodPost, "/test-send", `{`, op},
	} {
		if got := do(tc.method, tc.path, tc.body, tc.header); got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, got)
		}
	}
}

func TestYearlySummaryErrorStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for err, want := range map[error]int{
		jobs.ErrYearlySummaryNoSites:      http.StatusNotFound,
		jobs.ErrYearlySummaryNotMember:    http.StatusUnprocessableEntity,
		jobs.ErrYearlySummaryQuiet:        http.StatusConflict,
		jobs.ErrYearlySummaryDecemberOnly: http.StatusConflict,
		jobs.ErrYearlySummaryHeld:         http.StatusServiceUnavailable,
		context.DeadlineExceeded:          http.StatusInternalServerError,
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		yearlySummaryError(c, err)
		if w.Code != want {
			t.Errorf("%v: %d, want %d", err, w.Code, want)
		}
	}
}
