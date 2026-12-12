package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestParsePagesTableInclude: include is optional, a comma-separated list whose one name is hours;
// an unknown name is a 400 written by the parser, an empty list includes nothing.
func TestParsePagesTableInclude(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		query     string
		wantHours bool
		wantOK    bool
	}{
		{"", false, true},
		{"include=", false, true},
		{"include=hours", true, true},
		{"include=hours,hours", true, true},
		{"include=hours,%20hours", true, true},
		{"include=bogus", false, false},
		{"include=hours,bogus", false, false},
		{"include=Hours", false, false},
		{"include=hours,", false, false},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/sites/x/pages/table?"+tc.query, nil)
		hours, ok := parsePagesTableInclude(c)
		if hours != tc.wantHours || ok != tc.wantOK {
			t.Errorf("%q: hours=%v ok=%v, want hours=%v ok=%v", tc.query, hours, ok, tc.wantHours, tc.wantOK)
		}
		if !tc.wantOK && w.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d, want 400", tc.query, w.Code)
		}
	}
}
