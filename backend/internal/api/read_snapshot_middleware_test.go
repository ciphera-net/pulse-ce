package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestReadSnapshotMiddlewareStampsOneInstantForBothContexts (PULSE-308): a request through the
// middleware sees ONE snapshot, taken when it arrived, from every context a handler in this
// codebase reads from — c.Request.Context(), the *gin.Context itself (the engine has no
// ContextWithFallback, as cmd/server builds it), and a context derived from either — and reading
// it twice gives the same instant, not a later time.Now().
//
// Mutations: drop c.Set from the middleware -> the *gin.Context reads fail; drop the
// c.Request.WithContext line -> the request-context reads fail.
func TestReadSnapshotMiddlewareStampsOneInstantForBothContexts(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New() // ContextWithFallback stays false, exactly as cmd/server's router.
	r.Use(ReadSnapshotMiddleware())

	var arrived time.Time
	var fromReq, fromGin, fromDerivedReq, fromDerivedGin, again time.Time
	r.GET("/x", func(c *gin.Context) {
		fromReq = database.ReadSnapshotAt(c.Request.Context())
		fromGin = database.ReadSnapshotAt(c)
		dr, cancel1 := context.WithTimeout(c.Request.Context(), time.Minute)
		defer cancel1()
		dg, cancel2 := context.WithTimeout(c, time.Minute)
		defer cancel2()
		time.Sleep(5 * time.Millisecond) // a later time.Now() would now differ by >= 5 ms
		fromDerivedReq = database.ReadSnapshotAt(dr)
		fromDerivedGin = database.ReadSnapshotAt(dg)
		again = database.ReadSnapshotAt(c.Request.Context())
		c.Status(http.StatusNoContent)
	})

	arrived = time.Now()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d", w.Code)
	}

	if fromReq.Before(arrived) || fromReq.Sub(arrived) > time.Second {
		t.Fatalf("snapshot %v is not the request's arrival (~%v)", fromReq, arrived)
	}
	for name, got := range map[string]time.Time{
		"*gin.Context":               fromGin,
		"derived from request ctx":   fromDerivedReq,
		"derived from *gin.Context":  fromDerivedGin,
		"second read of request ctx": again,
	} {
		if !got.Equal(fromReq) {
			t.Errorf("%s: snapshot %v, want the request's one snapshot %v", name, got, fromReq)
		}
	}
}
