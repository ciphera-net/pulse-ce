//go:build community

package ceauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/gin-gonic/gin"
)

// Through the server's own chain (StoreClientIPMiddleware, then IPWiperMiddleware), two callers are two addresses to
// the per-address counters, and one caller's failures do not lock out another (review F5). The control: after the
// wiper, gin's c.ClientIP() is 0.0.0.0 for both, which is what the counters read until 08-12-2026.
func TestCommunityPerAddressLimitsSeeEachCaller(t *testing.T) {
	gin.SetMode(gin.TestMode)
	limiter := newFailLimiter(nil)
	r := gin.New()
	r.Use(api.StoreClientIPMiddleware(), api.IPWiperMiddleware())
	r.POST("/fail/:n", func(c *gin.Context) {
		limiter.fail(c.Request.Context(), "account"+c.Param("n")+"@example.com", clientAddress(c))
		c.Status(http.StatusNoContent)
	})
	r.GET("/addr", func(c *gin.Context) {
		blocked, _ := limiter.blocked(c.Request.Context(), "fresh@example.com", clientAddress(c))
		c.String(http.StatusOK, clientAddress(c)+" "+c.ClientIP()+" "+strconv.FormatBool(blocked))
	})
	call := func(method, path, remote string) string {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = remote
		r.ServeHTTP(w, req)
		return w.Body.String()
	}
	const a, b = "203.0.113.9:41000", "198.51.100.7:42000"

	if got := call(http.MethodGet, "/addr", a); got != "203.0.113.9 0.0.0.0 false" {
		t.Fatalf("caller A sees %q, want its own address, gin's wiped one, and no block", got)
	}
	if got := call(http.MethodGet, "/addr", b); got != "198.51.100.7 0.0.0.0 false" {
		t.Fatalf("caller B sees %q, want its own address, gin's wiped one, and no block", got)
	}
	// * Caller A fails on as many accounts as one address may: A is blocked, B is not.
	for i := 0; i < failsPerAddress; i++ {
		call(http.MethodPost, "/fail/"+strconv.Itoa(i), a)
	}
	if got := call(http.MethodGet, "/addr", a); !strings.HasSuffix(got, " true") {
		t.Fatalf("caller A after %d failures: %q, want blocked", failsPerAddress, got)
	}
	if got := call(http.MethodGet, "/addr", b); !strings.HasSuffix(got, " false") {
		t.Fatalf("caller B after caller A's failures: %q, want not blocked (one bucket for everyone was the bug)", got)
	}
	// * And the bucket that would have been everyone's is empty.
	if blocked, _ := limiter.blocked(context.Background(), "fresh@example.com", "0.0.0.0"); blocked {
		t.Fatal("failures were counted against 0.0.0.0, the wiped address")
	}
}

// No ceauth handler reads gin's c.ClientIP() itself: after the wiper it is 0.0.0.0 for everyone (review F5).
// clientaddr.go's fallback is the one place allowed.
func TestCommunityNoHandlerReadsGinsClientIP(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "clientaddr.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		if strings.Contains(string(src), ".ClientIP()") {
			t.Errorf("%s reads c.ClientIP(); use clientAddress(c)", name)
		}
	}
	if checked < 10 {
		t.Fatalf("checked %d files, want the package's sources", checked)
	}
}
