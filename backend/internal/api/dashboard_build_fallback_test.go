package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestDashboardBuildRetriesTheWholeBuildOnceOnAForcedReplicaFailure is the DB-backed
// end-to-end regression test for PULSE-223 review major finding 3: a dashboard build that
// hits a genuine (non-caller-cancelled) replica failure partway through must not surface an
// error, and must not answer from a mix of replica- and primary-served queries — it retries
// the WHOLE build exactly once, entirely on the primary.
//
// The replica pool here is a SEPARATE, single-connection *sql.DB (via
// database.Client.SetReadReplicaFromDB) whose session carries its own short
// statement_timeout, pointed at the SAME physical database as the primary. A second,
// unrelated connection holds an ACCESS EXCLUSIVE lock on `events` for lockHold — comfortably
// longer than the replica's statement_timeout, so whichever of the 21 queries reaches the
// replica first is cancelled by POSTGRES ITSELF ("canceling statement due to statement
// timeout"), independent of the request's own (undeadlined) ctx — ctx.Err() stays nil, which
// is exactly what makes this failure fallback-ELIGIBLE rather than "the caller gave up". Only
// ONE physical connection exists on the replica side, so the other 20 queries queue behind it
// in database/sql rather than opening their own; once the first failure cancels the build's
// remaining queries (WithBuildLevelFallback), they unblock via ctx cancellation instead of
// each separately timing out.
//
// Because the replica never actually returns a row in this run (every one of its queries
// either times out or is cancelled), the ONLY way the response can carry real data at all is
// the primary retry — so a marker pageview seeded ONLY on the primary-visible data (the single
// physical database, which the replica is BLOCKED from reading throughout) showing up in the
// final response is proof the retry ran, not proof of which server the bytes came from on
// their own; the metric assertion below is what distinguishes build-level from a hypothetical
// per-query retry (see its own comment).
//
// MUTATION CHECK: swap buildDashboard back to calling buildDashboardOnce directly (no
// WithBuildLevelFallback, no retry) — this FAILS: the handler returns 500 instead of 200.
// Separately, reverting buildDashboard to count the metric per FAILED QUERY instead of once
// per build (incrementing inside the per-query branch instead of once after the retry decision)
// would also fail the "+1, not more" assertion below, since several of the 21 queries hit the
// forced failure/cancellation in the same run. Both verified.
func TestDashboardBuildRetriesTheWholeBuildOnceOnAForcedReplicaFailure(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	// The marker: real data that can only reach the response via a build that actually
	// completes against the (unblocked) primary.
	const markerPath = "/pulse223-build-fallback-marker"
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, 'pageview', $3, 'desktop', now())`,
		site.ID, "pulse223-session-"+site.ID, markerPath); err != nil {
		t.Fatalf("seed marker pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// A single-connection, short-statement_timeout pool standing in for the replica — same
	// physical database, deliberately crippled so it can never actually answer while the lock
	// below is held.
	replicaRaw, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open replica pool: %v", err)
	}
	t.Cleanup(func() { _ = replicaRaw.Close() })
	replicaRaw.SetMaxOpenConns(1)
	replicaRaw.SetMaxIdleConns(1)
	const replicaStatementTimeout = "100ms"
	if _, err := replicaRaw.Exec("SET statement_timeout = '" + replicaStatementTimeout + "'"); err != nil {
		t.Fatalf("set replica statement_timeout: %v", err)
	}
	db.SetReadReplicaFromDB(replicaRaw)
	if !db.ReplicaHealthy() {
		t.Fatal("setup: replica did not report healthy after SetReadReplicaFromDB")
	}

	// Hold events locked for comfortably longer than the replica's 100ms statement_timeout, so
	// the forced failure happens WHILE primary queries (the retry) would also still be blocked
	// — proving the retry actually waits out the SAME real lock rather than racing it by luck.
	const lockHold = 450 * time.Millisecond
	lockConn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open lock connection: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	tx, err := lockConn.Begin()
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	if _, err := tx.Exec("LOCK TABLE events IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock events: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(lockHold)
		_ = tx.Rollback()
		close(released)
	}()
	t.Cleanup(func() { <-released })

	before := testutil.ToFloat64(metrics.ReplicaReadFallbacks.WithLabelValues("other"))

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))

	start := time.Now()
	w := httptest.NewRecorder()
	// No artificial deadline on the request context — the forced failure must come from
	// Postgres's own statement_timeout, never from the Go side giving up (that would make the
	// failure NOT fallback-eligible — see shouldFallBackToPrimary's ctx.Err() guard).
	req := httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil)
	req = req.WithContext(context.Background())
	r.ServeHTTP(w, req)
	elapsed := time.Since(start)

	if w.Code != http.StatusOK {
		t.Fatalf("GET /dashboard after a forced mid-build replica failure returned %d %q after %v, want 200 from the build-level retry",
			w.Code, w.Body.String(), elapsed)
	}
	if elapsed < lockHold-50*time.Millisecond {
		t.Fatalf("request returned after %v, before the %v lock was ever released — the retry did not actually "+
			"wait out the real lock on the primary, so this pass proves nothing", elapsed, lockHold)
	}

	var resp DashboardResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	found := false
	for _, p := range resp.TopPages {
		if p.Path == markerPath {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("marker path %q not present in TopPages — the retried build did not actually read the real (primary) data", markerPath)
	}

	after := testutil.ToFloat64(metrics.ReplicaReadFallbacks.WithLabelValues("other"))
	if after != before+1 {
		t.Errorf("pulse_replica_read_fallbacks_total{reason=\"other\"} = %v, want %v (+1, exactly ONCE for the whole build, not once per failed query)",
			after, before+1)
	}
}
