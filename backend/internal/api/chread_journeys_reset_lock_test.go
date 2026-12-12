package api

// PUL-17, PR review (MEDIUM): a site data reset ran without any lock a rebuild of the same site
// respected, so a rebuild's day could land after the reset and bring back what it reported
// deleted. The reset now holds the site's Journeys lock across the ClickHouse tombstones and
// journey_day_state (resetSiteDataLocked). Postgres only: the ClickHouse side is a fake writer that
// stops a rebuild exactly between its store write and its completion row.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/journeys"
)

// resetGateWriter records day writes and resets in order and holds the first day write open,
// after recording it, until release is closed.
type resetGateWriter struct {
	mu       sync.Mutex
	ops      []string
	gateNext bool
	entered  chan struct{}
	release  chan struct{}
}

func (w *resetGateWriter) WriteDay(ctx context.Context, _ string, day time.Time, _ []database.SessionFlowRecord, _ map[database.TransitionKey]int) error {
	w.mu.Lock()
	w.ops = append(w.ops, "write "+day.Format("2006-01-02"))
	gate := w.gateNext
	w.gateNext = false
	w.mu.Unlock()
	if gate {
		close(w.entered)
		select {
		case <-w.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (w *resetGateWriter) ResetSite(context.Context, string) error {
	w.mu.Lock()
	w.ops = append(w.ops, "reset")
	w.mu.Unlock()
	return nil
}
func (w *resetGateWriter) PurgeRetention(context.Context, string, time.Time) (uint64, error) {
	return 0, nil
}
func (w *resetGateWriter) GCSuperseded(context.Context) (uint64, error)      { return 0, nil }
func (w *resetGateWriter) SiteIDs(context.Context) ([]string, error)         { return nil, nil }
func (w *resetGateWriter) PurgeSite(context.Context, string) (uint64, error) { return 0, nil }

func (w *resetGateWriter) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.ops...)
}

// resetLockFixture is a site with one completed Journeys day backed by real pageviews (so a
// rebuild recomputes it to one session) and its journey_day_state completion row.
func resetLockFixture(t *testing.T) (*database.Client, string, string, time.Time) {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	for _, m := range []int{-1, 0} {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -3)
	for i, p := range []string{"/", "/next"} {
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
			VALUES (gen_random_uuid(), $1, 's', 'pageview', $2, 'desktop', $3, false)`,
			site.ID, p, day.Add(9*time.Hour+time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.DB().Exec(`INSERT INTO journey_day_state (site_id, day, completed_at, sessions) VALUES ($1, $2::date, NOW(), 1)`,
		site.ID, day.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{`DELETE FROM events WHERE site_id = $1`, `DELETE FROM journey_day_state WHERE site_id = $1`} {
			_, _ = db.DB().Exec(q, site.ID)
		}
	})
	return db, orgID, site.ID, day
}

func postJourneysReset(db *database.Client, orgID, siteID string) (int, http.Header) {
	r := gin.New()
	r.Use(setOrg(orgID))
	r.POST("/sites/:id/reset", ResetSiteDataHandler(db))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/sites/"+siteID+"/reset", bytes.NewBufferString(`{"modules":["journeys"]}`)))
	return w.Code, w.Header()
}

func journeysCompletedDays(t *testing.T, db *database.Client, siteID string) (done int) {
	t.Helper()
	if err := db.DB().QueryRow(`SELECT count(*) FROM journey_day_state WHERE site_id = $1`, siteID).Scan(&done); err != nil {
		t.Fatal(err)
	}
	return done
}

func TestJourneysResetWaitsForARebuildInFlight(t *testing.T) {
	db, orgID, siteID, day := resetLockFixture(t)
	w := &resetGateWriter{gateNext: true, entered: make(chan struct{}), release: make(chan struct{})}
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })

	rbDone := make(chan error, 1)
	go func() { _, err := journeys.RebuildRange(context.Background(), db, siteID, day, false); rbDone <- err }()
	select {
	case <-w.entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the rebuild never reached its ClickHouse write")
	}

	// The rebuild's day is written to ClickHouse and not yet recorded complete. Reset now.
	type result struct{ code int }
	resetDone := make(chan result, 1)
	go func() { code, _ := postJourneysReset(db, orgID, siteID); resetDone <- result{code} }()
	var res result
	resetWhileHeld := false
	select {
	case res = <-resetDone:
		resetWhileHeld = true
	case <-time.After(1500 * time.Millisecond):
	}
	opsWhileHeld := w.snapshot()
	close(w.release)
	if err := <-rbDone; err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if !resetWhileHeld {
		res = <-resetDone
	}

	if resetWhileHeld || len(opsWhileHeld) != 1 {
		t.Errorf("the reset ran while a rebuild held a day half-written: %v", opsWhileHeld)
	}
	if res.code != http.StatusOK {
		t.Fatalf("reset answered %d", res.code)
	}
	if done := journeysCompletedDays(t, db, siteID); done != 0 {
		t.Fatalf("after the reset journey_day_state still holds %d completion rows: the rebuild landed after it", done)
	}
	if ops := w.snapshot(); ops[len(ops)-1] != "reset" {
		t.Fatalf("ClickHouse's last operation is %q, want the reset (ops %v)", ops[len(ops)-1], ops)
	}
}

// A day write that keeps the site's lock past the reset's wait gets a clear 503, and nothing is
// deleted: no tombstone reaches ClickHouse and journey_day_state keeps its row.
func TestJourneysResetAnswers503WhenTheSiteStaysBusy(t *testing.T) {
	db, orgID, siteID, _ := resetLockFixture(t)
	w := &resetGateWriter{entered: make(chan struct{}), release: make(chan struct{})}
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })
	prev := resetJourneysLockWait
	resetJourneysLockWait = 300 * time.Millisecond
	t.Cleanup(func() { resetJourneysLockWait = prev })

	held, hold, holderDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		holderDone <- db.WithJourneysSiteLock(context.Background(), siteID, 0, func(context.Context) error {
			close(held)
			<-hold
			return nil
		})
	}()
	<-held
	code, hdr := postJourneysReset(db, orgID, siteID)
	close(hold)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	if code != http.StatusServiceUnavailable || hdr.Get("Retry-After") == "" {
		t.Fatalf("reset of a busy site answered %d (Retry-After %q), want 503 with Retry-After", code, hdr.Get("Retry-After"))
	}
	if done := journeysCompletedDays(t, db, siteID); done != 1 {
		t.Fatalf("a refused reset deleted rows: %d completion rows left, want 1", done)
	}
	if ops := w.snapshot(); len(ops) != 0 {
		t.Fatalf("a refused reset reached ClickHouse: %v", ops)
	}
}
