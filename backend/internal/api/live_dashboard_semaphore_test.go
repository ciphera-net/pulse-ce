package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestLiveDashboardPollDoesNotWaitOnASiteBusyWithATodayBuild pins PULSE-223: a
// ?minutes=N live poll must never queue behind a Today (or any other period) build
// of the SAME site, because the two no longer share a semaphore (buildDashboard now
// routes a live build through its own liveQuerySem instead of getSiteQuerySem /
// globalQuerySem — see stats.go).
//
// The incident this guards: a high-traffic site's live dashboard measured p95 7s / max
// 10.3s although its own 21 queries, run in isolation, take ~30ms — because every
// build of a site, live or Today, drew from the SAME 10-slot per-site channel, and a
// Today build's up-to-~13s hold on most/all of those slots (PULSE-208's raw full-day
// scan) queued a live poll behind it.
//
// This test simulates "a Today build is mid-flight" the same way
// TestDashboardWarmerNeverTakesTheRequestPathsQuerySlots simulates a busy warmer
// target: hold every one of the site's and the pod's request-path query slots before
// issuing the live request, so the ONLY way the live request can complete is by using
// a pool those slots do not touch.
//
// MUTATION CHECK: remove `live: isLive` from either dashboardBuildInput{} literal in
// GetDashboardHandler (stats.go) — the request then falls back to the shared
// getSiteQuerySem/globalQuerySem, every slot of which this test holds for the whole
// run, and it times out instead of completing. Confirmed by reverting PULSE-223's
// `case in.live` branch in buildDashboard: this test fails (times out) against that
// code and passes against the fix.
func TestLiveDashboardPollDoesNotWaitOnASiteBusyWithATodayBuild(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)
	markReplicaHealthy(t, db)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	// * Hold every per-site AND global request-path slot, exactly as a Today build's
	// * 21 in-flight goroutines would while it scans a full day of events.
	siteSem := getSiteQuerySem(site.ID)
	for i := 0; i < cap(siteSem); i++ {
		siteSem <- struct{}{}
	}
	for i := 0; i < cap(globalQuerySem); i++ {
		globalQuerySem <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < cap(siteSem); i++ {
			<-siteSem
		}
		for i := 0; i < cap(globalQuerySem); i++ {
			<-globalQuerySem
		}
	})

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dashboardCache))

	// * A deliberately short deadline: a live build's own queries take ~30ms in the
	// * incident's own measurement, and liveQuerySem is never contended by the
	// * request-path slots held above. If the fix regresses, the request blocks on
	// * the full siteSem/globalQuerySem channel sends until this context is done,
	// * which this bound catches well before the test's own timeout would.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?minutes=5&interval=minute&limit=10", nil).WithContext(ctx)
	w := httptest.NewRecorder()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		r.ServeHTTP(w, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the live request did not return within 5s while every one of the site's and the pod's request-path query slots were held — it is queuing behind them")
	}
	elapsed := time.Since(start)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	// * Not just "eventually 200" — it must not have been riding the 3s context
	// * deadline to get there (which is what happens when ctx.Done() unblocks a
	// * queued send and the query is retried/succeeds right at the wire). A real
	// * isolated build completes in well under a second against an empty site.
	if elapsed >= 2*time.Second {
		t.Fatalf("live request took %s with every request-path slot held — too close to the 3s context deadline to be isolated from it", elapsed)
	}
}
