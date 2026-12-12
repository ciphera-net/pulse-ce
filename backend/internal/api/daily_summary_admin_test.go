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

func TestParseSummaryDay(t *testing.T) {
	if d, err := parseSummaryDay(""); err != nil || !d.IsZero() {
		t.Errorf("empty means the day the last slot summarises: %v %v", d, err)
	}
	if d, err := parseSummaryDay("2026-11-25"); err != nil || d.Format("2006-01-02") != "2026-11-25" || d.Location() != time.UTC {
		t.Errorf("a day: %v %v", d, err)
	}
	for _, bad := range []string{"25-11-2026", "yesterday", "2026-11-25T00:00:00Z", "2026-13-01"} {
		if _, err := parseSummaryDay(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// TestDailySummaryRoutesRefuseBadInput: the test send is a write, so X-Operator-Id is required before anything is read
// or sent, and every id must be a UUID. (The member check and the send are pinned in internal/jobs.)
func TestDailySummaryRoutesRefuseBadInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	job := jobs.NewDailySummaryJob(nil, nil, nil, nil, jobs.DailySummaryConfig{}, time.Now)
	r := gin.New()
	r.GET("/preview", AdminDailySummaryPreviewHandler(job))
	r.POST("/test-send", AdminDailySummaryTestSendHandler(job))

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
		{"preview on a day that is not a date", http.MethodGet, "/preview?organization_id=" + org + "&day=yesterday", "", nil},
		{"test send without an operator", http.MethodPost, "/test-send", string(good), nil},
		{"test send with a non-UUID operator", http.MethodPost, "/test-send", string(good), map[string]string{OperatorIDHeader: "me"}},
		{"test send to a non-UUID user", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"someone"}`, op},
		{"test send on a day that is not a date", http.MethodPost, "/test-send", `{"organization_id":"` + org + `","user_id":"` + user + `","day":"25 November"}`, op},
		{"test send with a malformed body", http.MethodPost, "/test-send", `{`, op},
	} {
		if got := do(tc.method, tc.path, tc.body, tc.header); got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, got)
		}
	}
}

func TestDailySummaryErrorStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for err, want := range map[error]int{
		jobs.ErrDailySummaryNoSites:   http.StatusNotFound,
		jobs.ErrDailySummaryNotMember: http.StatusUnprocessableEntity,
		jobs.ErrDailySummaryQuiet:     http.StatusConflict,
		jobs.ErrDailySummaryHeld:      http.StatusServiceUnavailable,
		context.DeadlineExceeded:      http.StatusInternalServerError,
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		dailySummaryError(c, err)
		if w.Code != want {
			t.Errorf("%v: %d, want %d", err, w.Code, want)
		}
	}
}
