package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/engagementbuffer"
	"github.com/gin-gonic/gin"
)

// TestUpdateMetricsHandler_AppliesTheUpdateEvenIfTheClientDisconnected is the PULSE-220
// regression: UpdateMetricsHandler reads the whole request body (and validates every field) BEFORE
// it ever touches the database, so by the time it calls db.UpdateEventMetrics the client's own
// input has nothing left to contribute — the write depends only on what was already decided. A
// client that disconnects in that window (closes the tab, navigates away, a flaky mobile network)
// cancels c.Request.Context(), and the fix (context.WithoutCancel) must keep the write alive
// through that cancellation rather than losing the beacon.
//
// Since PULSE-351 the handler hands the update to the engagement buffer and the write happens on
// the buffer's flush, which never sees the request context at all; the test drives a real buffer
// and flushes it, so it still proves the end-to-end property: a beacon from a client that has
// already gone reaches the row. DB-backed (real UPDATE against a real `events` row) — self-skips
// without TEST_DATABASE_URL (dbtesting.OpenDB). Selected in .woodpecker/test.yml's ./internal/api/
// allowlist; see scripts/check-ci-test-selection.sh.
func TestUpdateMetricsHandler_AppliesTheUpdateEvenIfTheClientDisconnected(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	// A real events row this beacon will target — created with a background context (this seed
	// step is not what is under test) and no duration yet, so a later GREATEST(COALESCE(duration,
	// 0), $1) write is unambiguous: any non-zero duration on the row afterwards came from the
	// beacon this test sends.
	event := &database.Event{
		SiteID:     site.ID,
		SessionID:  "cancel-test-session",
		EventName:  "pageview",
		Path:       "/",
		DeviceType: "desktop",
		Timestamp:  time.Now().UTC(),
	}
	// events is RANGE-partitioned by month and nothing in a fresh test database creates the
	// current month's partition (the partition manager does that in production), so create it
	// here, like every other events-touching test in this package, instead of relying on an
	// earlier CI step having done it.
	ensureEventPartition(t, db, event.Timestamp)
	if err := db.CreateEvent(context.Background(), event); err != nil {
		t.Fatalf("seed CreateEvent: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE id = $1`, event.ID) })

	buf := engagementbuffer.New(db, engagementbuffer.Config{})
	router := gin.New()
	router.POST("/metrics", UpdateMetricsHandler(buf))

	body := `{"event_id":"` + event.ID + `","duration":42.5}`

	// The request's own context is already cancelled by the time ServeHTTP runs it through the
	// handler — modelling a client that disconnected right after the full body reached us.
	// ShouldBindJSON only reads an in-memory buffer, so binding and every validation step above
	// the write succeed regardless; only the write itself is sensitive to this, which is exactly
	// what the fix (and this test) is about.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/metrics", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s) — the client's disconnect must not turn an otherwise-successful beacon into a server error", w.Code, w.Body.String())
	}

	if err := buf.FlushNow(context.Background()); err != nil {
		t.Fatalf("flush engagement buffer: %v", err)
	}
	if n := buf.Len(); n != 0 {
		t.Fatalf("engagement buffer still holds %d events after a flush — the row was not found", n)
	}

	var gotDuration *float64
	if err := db.DB().QueryRow(`SELECT duration FROM events WHERE id = $1`, event.ID).Scan(&gotDuration); err != nil {
		t.Fatalf("read back duration: %v", err)
	}
	if gotDuration == nil {
		t.Fatalf("duration is still NULL after the beacon — the update was never applied, even though the handler answered 200")
	}
	if *gotDuration != 42.5 {
		t.Fatalf("duration = %v, want 42.5 — the update ran against the wrong value or not at all", *gotDuration)
	}
}

// outageApplier is the real database behind a switch: while down, every write fails the way a
// failover's does (no primary to take it).
type outageApplier struct {
	db   *database.Client
	mu   sync.Mutex
	down bool
}

func (o *outageApplier) setDown(v bool) { o.mu.Lock(); o.down = v; o.mu.Unlock() }

func (o *outageApplier) ApplyEngagementBatch(ctx context.Context, b []database.EngagementUpdate) (int, int, []string, error) {
	o.mu.Lock()
	down := o.down
	o.mu.Unlock()
	if down {
		return 0, 0, nil, errors.New("dial tcp: connect: connection refused")
	}
	return o.db.ApplyEngagementBatch(ctx, b)
}

// TestEngagementBeaconsSurviveADatabaseOutage is PULSE-351's acceptance test (pulse-backend#1087):
// beacons posted while every write fails are all answered 200, held, and applied once the database
// is back — each row ending exactly as if every beacon had been written in turn with
// UpdateEventMetrics (the pre-buffer path, run on twin rows as the reference). Before the buffer,
// each of these beacons was a 500 and lost (12,722 in the 07-10-2026 switchover).
//
// Mutation: make a failed flush drop its batch instead of keeping it, and this fails.
func TestEngagementBeaconsSurviveADatabaseOutage(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	now := time.Now().UTC()
	ensureEventPartition(t, db, now)

	seed := func(session string) string {
		e := &database.Event{SiteID: site.ID, SessionID: session, EventName: "pageview", Path: "/", DeviceType: "desktop", Timestamp: now}
		if err := db.CreateEvent(context.Background(), e); err != nil {
			t.Fatalf("seed: %v", err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE id = $1`, e.ID) })
		return e.ID
	}

	app := &outageApplier{db: db}
	buf := engagementbuffer.New(app, engagementbuffer.Config{})
	router := gin.New()
	router.POST("/engagement", UpdateMetricsHandler(buf))
	post := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/engagement", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("beacon answered %d during the outage, want 200", w.Code)
		}
	}

	type beacon struct {
		dur, vis float64
		scroll   int
		eng      *float64
	}
	e := func(v float64) *float64 { return &v }
	sequences := [][]beacon{
		{{10, 6, 30, e(5)}, {25, 20, 60, e(18)}, {12, 8, 40, nil}},
		{{3, 3, 10, nil}, {7, 5, 15, e(4)}},
		{{60, 59, 100, e(55)}},
	}

	app.setDown(true)
	var got, ref []string
	for n, seq := range sequences {
		g, r := seed(fmt.Sprintf("outage-got-%d", n)), seed(fmt.Sprintf("outage-ref-%d", n))
		got, ref = append(got, g), append(ref, r)
		for _, b := range seq {
			body := fmt.Sprintf(`{"event_id":"%s","duration":%v,"visible_duration":%v,"scroll_depth":%d`, g, b.dur, b.vis, b.scroll)
			if b.eng != nil {
				body += fmt.Sprintf(`,"engaged_duration":%v`, *b.eng)
			}
			post(body + "}")
			sd := b.scroll
			if err := db.UpdateEventMetrics(context.Background(), r, b.dur, &b.vis, &sd, b.eng); err != nil {
				t.Fatalf("reference UpdateEventMetrics: %v", err)
			}
		}
	}
	// The outage: every flush attempt fails, nothing is lost.
	for i := 0; i < 3; i++ {
		if err := buf.FlushNow(context.Background()); err == nil {
			t.Fatal("flush during the outage: want an error")
		}
	}
	if n := buf.Len(); n != len(sequences) {
		t.Fatalf("buffer holds %d events during the outage, want %d", n, len(sequences))
	}

	app.setDown(false)
	if err := buf.FlushNow(context.Background()); err != nil {
		t.Fatalf("flush after the outage: %v", err)
	}
	if n := buf.Len(); n != 0 {
		t.Fatalf("buffer still holds %d events after the database came back", n)
	}
	read := func(id string) [4]sql.NullFloat64 {
		var r [4]sql.NullFloat64
		if err := db.DB().QueryRow(`SELECT duration, visible_duration, scroll_depth::float8, engaged_duration FROM events WHERE id = $1`, id).
			Scan(&r[0], &r[1], &r[2], &r[3]); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return r
	}
	for i := range got {
		if g, r := read(got[i]), read(ref[i]); g != r {
			t.Errorf("event %d: buffered row %v, beacon-by-beacon row %v", i, g, r)
		}
	}
}
