package journeys

// PUL-17, PR review (MEDIUM): two writers of one site's Journeys — here the forward aggregator and
// a rebuild of the same day — used to interleave, so the store kept whichever write published last
// (a day computed before a conviction could land after the rebuild that saw it) and the completion
// record disagreed with it. Every day write holds the site's Journeys lock across the store write
// and journey_day_state (database/journeys_lock.go). The interleaving is forced, not hoped for: the
// fake ClickHouse writer records a write and then holds it open, i.e. stops a writer exactly
// between its store write and its completion row.

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// gateWriter is a chjourneys.Writer that records every day write ("<day> <sessions>") in order and
// holds the first one open, after recording it, until release is closed.
type gateWriter struct {
	mu       sync.Mutex
	ops      []string
	last     map[string]string
	gateNext bool
	entered  chan struct{}
	release  chan struct{}
}

func newGateWriter() *gateWriter {
	return &gateWriter{last: map[string]string{}, gateNext: true, entered: make(chan struct{}), release: make(chan struct{})}
}

func (w *gateWriter) WriteDay(ctx context.Context, _ string, day time.Time, flows []database.SessionFlowRecord, _ map[database.TransitionKey]int) error {
	ids := make([]string, len(flows))
	for i, f := range flows {
		ids[i] = f.SessionID
	}
	sort.Strings(ids)
	d, sessions := day.Format("2006-01-02"), strings.Join(ids, ",")
	w.mu.Lock()
	w.ops = append(w.ops, d+" "+sessions)
	w.last[d] = sessions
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

func (w *gateWriter) ResetSite(context.Context, string) error {
	w.mu.Lock()
	w.ops = append(w.ops, "reset")
	w.mu.Unlock()
	return nil
}
func (w *gateWriter) PurgeRetention(context.Context, string, time.Time) (uint64, error) {
	return 0, nil
}
func (w *gateWriter) GCSuperseded(context.Context) (uint64, error)      { return 0, nil }
func (w *gateWriter) SiteIDs(context.Context) ([]string, error)         { return nil, nil }
func (w *gateWriter) PurgeSite(context.Context, string) (uint64, error) { return 0, nil }

func (w *gateWriter) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.ops...)
}

func (w *gateWriter) lastWrite(day string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last[day]
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestForwardAndRebuildOfOneDaySerialiseAcrossBothStores(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureJourneyEventPartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneySite(t, c, site.ID)
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -3)
	dayStr := day.Format("2006-01-02")
	jpv(t, c, site.ID, "keep", "/", "", "BE", "desktop", day.Add(9*time.Hour))
	jpv(t, c, site.ID, "keep", "/a", "", "BE", "desktop", day.Add(9*time.Hour+time.Minute))
	jpv(t, c, site.ID, "later-bot", "/", "", "BE", "desktop", day.Add(10*time.Hour))
	jpv(t, c, site.ID, "later-bot", "/b", "", "BE", "desktop", day.Add(10*time.Hour+time.Minute))
	// A completed LATER day puts the watermark past `day`, so a rebuild's range reaches it; the
	// forward write of the same day is forced by calling processDay directly (the forward
	// aggregator's gap-fill re-queue reached it on its own until it went with session_flows).
	seedRawCompletedDay(t, c, site.ID, day.AddDate(0, 0, 1), 1)

	w := newGateWriter()
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })

	f := NewFlowAggregator(c, time.Hour)
	fwdDone := make(chan error, 1)
	go func() { fwdDone <- f.processDay(ctx, site.ID, day, day.AddDate(0, 0, 1)) }()
	waitClosed(t, w.entered, "the forward write to reach ClickHouse")

	// The forward write's store half is done and its completion row is not. A session is convicted
	// now, so the rebuild computes a DIFFERENT day than the forward write is holding.
	convictSession(t, c, site.ID, "later-bot")
	rbDone := make(chan error, 1)
	go func() { _, err := RebuildRange(ctx, c, site.ID, day, false); rbDone <- err }()

	var rbErr error
	rebuiltWhileHeld := false
	select {
	case rbErr = <-rbDone:
		rebuiltWhileHeld = true
	case <-time.After(1500 * time.Millisecond):
	}
	opsWhileHeld := w.snapshot()
	close(w.release)
	if err := <-fwdDone; err != nil {
		t.Fatalf("forward: %v", err)
	}
	if !rebuiltWhileHeld {
		rbErr = <-rbDone
	}
	if rbErr != nil {
		t.Fatalf("rebuild: %v", rbErr)
	}

	if rebuiltWhileHeld || len(opsWhileHeld) != 1 {
		t.Errorf("the rebuild wrote while the forward write held the day half-written: %v", opsWhileHeld)
	}
	if got := w.lastWrite(dayStr); got != "keep" {
		t.Fatalf("the store's last write of %s holds %q, want keep (the rebuild, which saw the conviction, writes last; writes: %v)", dayStr, got, w.snapshot())
	}
	var sessions int
	if err := c.DB().QueryRow(`SELECT sessions FROM journey_day_state WHERE site_id = $1 AND day = $2::date`, site.ID, dayStr).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 {
		t.Fatalf("journey_day_state records %d sessions for %s, want 1 — the same writer's day as the store's (writes: %v)", sessions, dayStr, w.snapshot())
	}
}
