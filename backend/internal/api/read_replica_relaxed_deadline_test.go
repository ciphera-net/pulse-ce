package api

import (
	"database/sql"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestReadReplicaMiddlewareRelaxesDeadlineWhenReplicaHealthy pins PULSE-196's follow-on
// (the dashboard's "cold Today" 500 at 8s): ReadReplicaMiddleware must raise the
// per-query deadline to replicaRelaxedDeadline (20s) when the replica is healthy AT
// REQUEST START, so a query that legitimately runs past its own short per-query
// constant does not get cut off by our own timeout before Postgres would ever need to
// cancel it for replay conflict.
//
// There is no way to read WithRelaxedDeadline's marker back out of a context from
// outside package database (its key type is unexported), so this proves the effect the
// only way a black-box caller can: a real query is forced to block past the handler's
// own timeout (GetSiteByID asks for FastQueryTimeout, 3s) by holding an
// ACCESS EXCLUSIVE lock on the table it reads for longer than that — and the request
// must still succeed, because the relaxed floor (20s) covers the wait.
//
// MUTATION CHECK: remove the `db.ReplicaHealthy()` branch (or ReadReplicaMiddleware's
// db parameter entirely) and this fails — the 3s FastQueryTimeout cancels the query
// while the lock is still held, so the handler answers 500 instead of 200.
func TestReadReplicaMiddlewareRelaxesDeadlineWhenReplicaHealthy(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	// The production deadlines ARE the subject: under the test floor (30 s) the 3 s cut-off this
	// pair tells apart never fires.
	dbtesting.WithoutDeadlineFloor(t)

	primary, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open primary: %v", err)
	}
	t.Cleanup(func() { _ = primary.Close() })

	db := database.NewClientFromDB(primary)
	// A self-pointed replica: same database, so the health check is REAL (a genuine
	// round trip and pg_is_in_recovery() read), not a mock standing in for one.
	db.SetReadReplica(dsn)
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
	released := make(chan struct{})
	go func() {
		time.Sleep(lockHold)
		_ = tx.Rollback()
		close(released)
	}()
	t.Cleanup(func() { <-released })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/x", ReadReplicaMiddleware(db), func(c *gin.Context) {
		site, err := db.GetSiteByID(c.Request.Context(), "00000000-0000-0000-0000-000000000000")
		if err != nil {
			c.JSON(500, map[string]string{"error": err.Error()})
			return
		}
		c.JSON(200, map[string]any{"site": site})
	})

	req := httptest.NewRequest("GET", "/x", nil)
	w := httptest.NewRecorder()
	start := time.Now()
	r.ServeHTTP(w, req)
	elapsed := time.Since(start)

	if w.Code != 200 {
		t.Fatalf("request returned %d after %v (body %q) — a healthy replica should have relaxed the "+
			"3s per-query deadline past the %v table lock, not let it be cut short",
			w.Code, elapsed, w.Body.String(), lockHold)
	}
	if elapsed < lockHold {
		t.Fatalf("request returned after %v, before the %v lock was ever released — the query did not "+
			"actually wait on the lock, so this run proves nothing", elapsed, lockHold)
	}
}

// TestReadReplicaMiddlewareKeepsTodaysLimitsWhenReplicaUnhealthy is the control for the
// test above: with no healthy replica, ReadReplicaMiddleware must NOT touch the
// deadline. Without this, a change that relaxed every request regardless of replica
// health would pass the test above and go unnoticed — this is what catches it.
//
// MUTATION CHECK: drop the `db.ReplicaHealthy()` guard so the deadline is always
// relaxed — this test's request would then survive the lock and return 200 instead of
// 500, and it fails.
func TestReadReplicaMiddlewareKeepsTodaysLimitsWhenReplicaUnhealthy(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	// The production deadlines ARE the subject: under the test floor (30 s) the 3 s cut-off this
	// pair tells apart never fires.
	dbtesting.WithoutDeadlineFloor(t)

	primary, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open primary: %v", err)
	}
	t.Cleanup(func() { _ = primary.Close() })

	// No SetReadReplica call: no replica pool is configured, so ReplicaHealthy() is
	// false — the "unhealthy / unconfigured" path the middleware must leave alone.
	db := database.NewClientFromDB(primary)
	if db.ReplicaHealthy() {
		t.Fatal("no replica is configured, yet ReplicaHealthy() reports true")
	}

	const lockHold = 4 * time.Second // > FastQueryTimeout (3s), well under it mattering either way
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
	released := make(chan struct{})
	go func() {
		time.Sleep(lockHold)
		_ = tx.Rollback()
		close(released)
	}()
	t.Cleanup(func() { <-released })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/x", ReadReplicaMiddleware(db), func(c *gin.Context) {
		site, err := db.GetSiteByID(c.Request.Context(), "00000000-0000-0000-0000-000000000000")
		if err != nil {
			c.JSON(500, map[string]string{"error": err.Error()})
			return
		}
		c.JSON(200, map[string]any{"site": site})
	})

	req := httptest.NewRequest("GET", "/x", nil)
	w := httptest.NewRecorder()
	start := time.Now()
	r.ServeHTTP(w, req)
	elapsed := time.Since(start)

	if w.Code == 200 {
		t.Fatalf("request succeeded after %v with NO healthy replica — the %v lock should have outlived "+
			"the unrelaxed 3s deadline and failed the query, not let it through", elapsed, lockHold)
	}
	if elapsed >= lockHold {
		t.Fatalf("request took %v (>= the %v lock hold) — it should have been cut off by the "+
			"unrelaxed ~3s deadline well before the lock released", elapsed, lockHold)
	}
}
