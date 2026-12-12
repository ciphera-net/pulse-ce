package reprocess_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/journeys"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
)

func seedSessionPageview(t *testing.T, c *database.Client, siteID, sessionID, path string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, false)`,
		id, siteID, sessionID, path, ts,
	); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// memJourneys is an in-memory Journeys store (a chjourneys.Writer): each (site, day)'s live rows,
// replaced whole by every write — the semantics of the ClickHouse store's generation pointer — and
// an empty write a tombstone. Installed as the process's journeys writer for the test.
type memJourneys struct {
	mu   sync.Mutex
	days map[string]memJourneyDay // "<site> <YYYY-MM-DD>"
}

type memJourneyDay struct {
	flows       []database.SessionFlowRecord
	transitions map[database.TransitionKey]int
}

func installMemJourneys(t *testing.T) *memJourneys {
	t.Helper()
	w := &memJourneys{days: map[string]memJourneyDay{}}
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })
	return w
}

func (w *memJourneys) WriteDay(_ context.Context, siteID string, day time.Time, flows []database.SessionFlowRecord, transitions map[database.TransitionKey]int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := siteID + " " + day.Format("2006-01-02")
	if len(flows) == 0 && len(transitions) == 0 {
		delete(w.days, key)
		return nil
	}
	w.days[key] = memJourneyDay{flows: flows, transitions: transitions}
	return nil
}
func (w *memJourneys) ResetSite(context.Context, string) error { return nil }
func (w *memJourneys) PurgeRetention(context.Context, string, time.Time) (uint64, error) {
	return 0, nil
}
func (w *memJourneys) GCSuperseded(context.Context) (uint64, error)      { return 0, nil }
func (w *memJourneys) SiteIDs(context.Context) ([]string, error)         { return nil, nil }
func (w *memJourneys) PurgeSite(context.Context, string) (uint64, error) { return 0, nil }

func (w *memJourneys) day(siteID string, day time.Time) (memJourneyDay, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	d, ok := w.days[siteID+" "+day.Format("2006-01-02")]
	return d, ok
}

// seedJourneyDay writes one day of Journeys the way the forward aggregator would have —
// CommitFlowDay: the day's rows to the store and its journey_day_state completion marker together
// — from the paths as they were stored BEFORE a regroup.
func seedJourneyDay(t *testing.T, c *database.Client, w *memJourneys, siteID string, day time.Time, sessionID string, seq []string) {
	t.Helper()
	ctx := context.Background()
	flows := []database.SessionFlowRecord{{
		SiteID: siteID, FlowDate: day, SessionID: sessionID, PageSequence: seq,
		EntryPath: seq[0], ExitPath: seq[len(seq)-1], Pageviews: len(seq),
	}}
	tr := map[database.TransitionKey]int{}
	for i := 0; i < len(seq)-1; i++ {
		tr[database.TransitionKey{FromPath: seq[i], ToPath: seq[i+1], StepIndex: i}]++
	}
	if err := c.CommitFlowDay(ctx, siteID, day, len(flows), func(ctx context.Context) error {
		return w.WriteDay(ctx, siteID, day, flows, tr)
	}); err != nil {
		t.Fatalf("seed journey day: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = $1`, siteID)
	})
}

func transitionsFor(t *testing.T, w *memJourneys, siteID string, day time.Time) map[string]int {
	t.Helper()
	out := map[string]int{}
	d, _ := w.day(siteID, day)
	for k, n := range d.transitions {
		out[k.FromPath+" -> "+k.ToPath] += n
	}
	return out
}

func exitPathFor(t *testing.T, w *memJourneys, siteID, sessionID string, day time.Time) string {
	t.Helper()
	d, _ := w.day(siteID, day)
	for _, f := range d.flows {
		if f.SessionID == sessionID {
			return f.ExitPath
		}
	}
	t.Fatalf("no flow for session %s on %s", sessionID, day.Format("2006-01-02"))
	return ""
}

// TestTriggerRebuildsJourneysForRegroupedPaths is PULSE-131's done-when: after a learned parent
// regroups stored paths, the Journeys tables for an already-aggregated day show the grouped path,
// and the OLD ungrouped transition key is gone rather than counted beside the new one (an upsert
// alone would have left it).
func TestTriggerRebuildsJourneysForRegroupedPaths(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	w := installMemJourneys(t)

	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2)
	session := uuid.New().String()
	seedSessionPageview(t, c, site.ID, session, "/landing", day.Add(10*time.Hour))
	seedSessionPageview(t, c, site.ID, session, "/orders/aB3dE9fG2h", day.Add(10*time.Hour+time.Minute))
	seedJourneyDay(t, c, w, site.ID, day, session, []string{"/landing", "/orders/aB3dE9fG2h"})

	learned := []pagerules.LearnedDynamicParent{{Template: "/orders", Children: 12, Share: 1, LearnedAt: now}}
	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, learned, true, 6, &now); err != nil || !ran {
		t.Fatalf("Trigger: ran=%v err=%v", ran, err)
	}

	if got := exitPathFor(t, w, site.ID, session, day); got != "/orders/:id" {
		t.Errorf("stored exit path = %q, want /orders/:id", got)
	}
	tr := transitionsFor(t, w, site.ID, day)
	if tr["/landing -> /orders/:id"] != 1 {
		t.Errorf("stored transitions = %v, want /landing -> /orders/:id = 1", tr)
	}
	if n, ok := tr["/landing -> /orders/aB3dE9fG2h"]; ok {
		t.Errorf("the old ungrouped transition survived the rebuild (count %d): %v", n, tr)
	}
}

// TestJourneysRebuildStaysInsideItsWindow pins both bounds of journeys.RebuildRange: a day after
// the forward aggregator's watermark is never written (writing it would move the watermark past
// days the forward aggregator has not processed), and the site-local day a mid-day "from" falls
// in is left alone (its raw events are only partly there, so replacing it would delete history).
func TestJourneysRebuildStaysInsideItsWindow(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	w := installMemJourneys(t)

	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	partial, inside, watermark, after := today.AddDate(0, 0, -4), today.AddDate(0, 0, -3), today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)

	for _, d := range []time.Time{partial, inside, watermark, after} {
		s := uuid.New().String()
		seedSessionPageview(t, c, site.ID, s, "/a", d.Add(12*time.Hour))
		seedSessionPageview(t, c, site.ID, s, "/orders/Qx7Lm2Np9R", d.Add(12*time.Hour+time.Minute))
		if !d.Equal(after) { // * the forward aggregator has written up to and including watermark.
			seedJourneyDay(t, c, w, site.ID, d, s, []string{"/a", "/orders/Qx7Lm2Np9R"})
		}
	}
	// * Regroup the stored events the way the reprocessor would, so a rebuilt day is visibly different.
	if _, err := c.DB().Exec(`UPDATE events SET path = '/orders/:id' WHERE site_id = $1 AND path = '/orders/Qx7Lm2Np9R'`, site.ID); err != nil {
		t.Fatalf("regroup events: %v", err)
	}

	days, err := journeys.RebuildRange(ctx, c, site.ID, partial.Add(6*time.Hour), true)
	if err != nil {
		t.Fatalf("RebuildRange: %v", err)
	}
	if days != 2 {
		t.Errorf("days replaced = %d, want 2 (inside and watermark only)", days)
	}
	if tr := transitionsFor(t, w, site.ID, partial); tr["/a -> /orders/Qx7Lm2Np9R"] != 1 || tr["/a -> /orders/:id"] != 0 {
		t.Errorf("the partial first day was rewritten: %v", tr)
	}
	for _, d := range []time.Time{inside, watermark} {
		if tr := transitionsFor(t, w, site.ID, d); tr["/a -> /orders/:id"] != 1 || len(tr) != 1 {
			t.Errorf("%s not rebuilt to the grouped path: %v", d.Format("2006-01-02"), tr)
		}
	}
	if d, ok := w.day(site.ID, after); ok {
		t.Errorf("RebuildRange wrote %d flows past the watermark; that day belongs to the forward aggregator", len(d.flows))
	}
}

// TestTriggerWithNoJourneysStoreSkipsTheJourneysRebuild: a deployment with no journeys writer
// (staging, local development) stores Journeys nowhere, so a page-rule reprocess has no Journeys to
// rebuild — it must not fail on them (which would also skip the dashboard rollups' dirty marks that
// follow), and must not touch the completion records left from before the Postgres tables were
// retired.
//
// MUTATION CHECK: removing RebuildRange's no-writer skip makes Trigger return "rebuild journeys:
// ... no journeys writer installed".
func TestTriggerWithNoJourneysStoreSkipsTheJourneysRebuild(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	chjourneys.SetWriter(nil)

	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2)
	session := uuid.New().String()
	seedSessionPageview(t, c, site.ID, session, "/landing", day.Add(10*time.Hour))
	seedSessionPageview(t, c, site.ID, session, "/orders/aB3dE9fG2h", day.Add(10*time.Hour+time.Minute))
	if _, err := c.DB().Exec(`INSERT INTO journey_day_state (site_id, day, completed_at, sessions) VALUES ($1, $2::date, NOW(), 5)`,
		site.ID, day.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = $1`, site.ID) })

	learned := []pagerules.LearnedDynamicParent{{Template: "/orders", Children: 12, Share: 1, LearnedAt: now}}
	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, learned, true, 6, &now); err != nil || !ran {
		t.Fatalf("Trigger with no journeys store: ran=%v err=%v, want ran and no error", ran, err)
	}
	var sessions int
	if err := c.DB().QueryRow(`SELECT sessions FROM journey_day_state WHERE site_id = $1`, site.ID).Scan(&sessions); err != nil || sessions != 5 {
		t.Fatalf("journey_day_state after the skipped rebuild = (%d, %v), want the untouched 5", sessions, err)
	}
}
