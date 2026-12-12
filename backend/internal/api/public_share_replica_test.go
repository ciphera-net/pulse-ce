package api

import (
	"database/sql"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestPublicShareRoutesCarryReadReplicaMiddleware pins that the anonymous share
// surface (RegisterPublicShareRoutes) now carries ReadReplicaMiddleware exactly like
// the authenticated dashboard routes do: an anonymous shared dashboard is GET,
// read-only, and has no account to rate-limit by, so a popular share link is exactly
// the load the primary must not carry.
//
// Same black-box technique as the authenticated-route test: WithRelaxedDeadline's
// marker cannot be read back from outside package database, so this proves the
// middleware ran the only way a caller outside that package can — by forcing a real
// query past its own short per-query timeout (GetSiteByID's 3s) with a table lock,
// and checking the anonymous route still comes back successfully because the replica
// is healthy and the deadline was relaxed to 20s.
//
// MUTATION CHECK: remove `replica` from the public.GET(...) chains in
// RegisterPublicShareRoutes (reverting to the pre-fix registration) and this fails —
// with no ReadReplicaMiddleware on the route, the request's context is never marked
// WithReadReplica or WithRelaxedDeadline, so GetSiteByID's 3s timeout cancels the
// query while the 5s lock is still held and the anonymous route answers 500.
func TestPublicShareRoutesCarryReadReplicaMiddleware(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	// The production 3 s deadline IS what the mutation check relies on; under the test floor (30 s)
	// the route would answer 200 without the middleware too.
	dbtesting.WithoutDeadlineFloor(t)

	primary, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open primary: %v", err)
	}
	t.Cleanup(func() { _ = primary.Close() })

	db := database.NewClientFromDB(primary)
	db.SetReadReplica(dsn) // self-pointed: a real health check, not a mock
	t.Cleanup(func() { db.SetReadReplica("") })
	if !db.ReplicaHealthy() {
		t.Fatal("replica health check failed against the test database; cannot exercise the healthy path")
	}

	const lockHold = 5 * time.Second
	lockConn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open lock connection: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	tx, err := lockConn.Begin()
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	if _, err := tx.Exec("LOCK TABLE sites IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock sites: %v", err)
	}
	// releaseStarted is the instant the lock's release BEGINS. The request is judged against it,
	// not against a stopwatch started later: a query that really waited on the lock cannot finish
	// before the rollback starts, whatever the router's own setup cost. (Measuring `elapsed` from
	// just before ServeHTTP failed a real wait at 4.994s on a loaded CI node: setup took longer
	// than the query's post-release tail.)
	var releaseStarted time.Time
	released := make(chan struct{})
	go func() {
		time.Sleep(lockHold)
		releaseStarted = time.Now()
		_ = tx.Rollback()
		close(released)
	}()
	t.Cleanup(func() { <-released })

	gin.SetMode(gin.TestMode)
	router := gin.New()
	dashboardHandler := func(c *gin.Context) {
		site, err := db.GetSiteByID(c.Request.Context(), "00000000-0000-0000-0000-000000000000")
		if err != nil {
			c.JSON(500, map[string]string{"error": err.Error()})
			return
		}
		c.JSON(200, map[string]any{"site": site})
	}
	g := NewPublicShareGroup(router, (*redis.Client)(nil), &config.Config{}, "/api/v1/public")
	// The gate's own site read goes to a fake store, so the measured query is the handler's, as before; in
	// production ReadReplicaMiddleware runs before the gate, so the gate's read gets the replica too.
	const replicaTestSite = "2f9d8bac-7ebf-4fdb-8acd-fe8f9aabbcc7"
	registerPublicShareRoutes(g, (*redis.Client)(nil), &config.Config{}, db, fakeShareSites{
		replicaTestSite: {ID: replicaTestSite, IsPublic: true, SharePages: []string{SharePageDashboard}},
	}, []PublicShareRoute{ShareRoute("/sites/:id/dashboard", SharePageDashboard, dashboardHandler)})

	req := httptest.NewRequest("GET", "/api/v1/public/sites/"+replicaTestSite+"/dashboard", nil)
	w := httptest.NewRecorder()
	start := time.Now()
	router.ServeHTTP(w, req)
	end := time.Now()
	elapsed := end.Sub(start)

	if w.Code != 200 {
		t.Fatalf("anonymous /dashboard returned %d after %v (body %q) — a healthy replica should have "+
			"relaxed the 3s per-query deadline past the %v table lock on this route too, not let it be "+
			"cut short", w.Code, elapsed, w.Body.String(), lockHold)
	}
	<-released
	if end.Before(releaseStarted) {
		t.Fatalf("request returned after %v, %v before the lock's release began — the query did not "+
			"actually wait on the lock, so this run proves nothing", elapsed, releaseStarted.Sub(end))
	}
}
