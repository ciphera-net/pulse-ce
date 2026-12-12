//go:build community

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/gin-gonic/gin"
)

// /metrics answers a caller on loopback or a private network and 404s everyone else, through the server's own address
// chain (review F8).
func TestCommunityMetricsOnlyForPrivateCallers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(api.StoreClientIPMiddleware(), api.IPWiperMiddleware())
	r.GET("/metrics", (&cloudServices{}).metricsGuard(), func(c *gin.Context) { c.String(http.StatusOK, "metrics") })
	for remote, want := range map[string]int{
		"127.0.0.1:5000":     http.StatusOK,
		"10.0.3.4:5000":      http.StatusOK,
		"172.18.0.7:5000":    http.StatusOK,
		"192.168.1.20:5000":  http.StatusOK,
		"[::1]:5000":         http.StatusOK,
		"[fd00::5]:5000":     http.StatusOK,
		"203.0.113.9:5000":   http.StatusNotFound,
		"[2001:db8::1]:5000": http.StatusNotFound,
		"0.0.0.0:0":          http.StatusNotFound,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.RemoteAddr = remote
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("caller %s: %d, want %d", remote, w.Code, want)
		}
	}
}
