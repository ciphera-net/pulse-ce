//go:build community

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestCommunityClientIPTrustsOnlyTheOperatorsProxies: in the Community Edition a forged X-Bunny-Client-IP or a
// forged first X-Forwarded-For entry never becomes the visitor's address.
func TestCommunityClientIPTrustsOnlyTheOperatorsProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if err := r.SetTrustedProxies([]string{"172.16.0.0/12"}); err != nil {
		t.Fatal(err)
	}
	r.Use(StoreClientIPMiddleware())
	r.GET("/ip", func(c *gin.Context) { c.String(http.StatusOK, getClientIP(c)) })

	cases := []struct {
		name, peer, xff, bunny, want string
	}{
		{"a visitor straight to the server, forging both headers", "203.0.113.9:5000", "5.6.7.8", "1.2.3.4", "203.0.113.9"},
		{"through the operator's proxy", "172.18.0.5:44321", "198.51.100.7", "", "198.51.100.7"},
		{"through the proxy, with a forged first entry", "172.18.0.5:44321", "6.6.6.6, 198.51.100.7", "", "198.51.100.7"},
		{"through the proxy, with a forged Bunny header", "172.18.0.5:44321", "198.51.100.7", "1.2.3.4", "198.51.100.7"},
		{"the proxy itself, no header", "172.18.0.5:44321", "", "", "172.18.0.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			req.RemoteAddr = tc.peer
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.bunny != "" {
				req.Header.Set("X-Bunny-Client-IP", tc.bunny)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if got := w.Body.String(); got != tc.want {
				t.Errorf("visitor address = %q, want %q", got, tc.want)
			}
		})
	}
}
