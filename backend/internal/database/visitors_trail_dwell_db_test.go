package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The visitor trail's per-step dwell must be the row's own MEASURED time, not the raw
// wall-clock `duration` column.
//
// Until 04-09-2026 ListVisitEvents selected `duration` verbatim and VisitTrail.tsx rendered
// it, so a page a sleeping laptop had open showed "4h 47m" as its dwell — beside a dashboard
// that, after the visit-duration rebuild, reports six seconds for the same visit. Two numbers
// for one metric on two screens is the F16 defect; the trail now composes RowDwellExpr, the
// same literal PageTimeExpr uses for a page with no usable neighbour.
//
// The fixture is the production row that started the rebuild: 17 220 s of wall-clock against
// 6 s of visible time (the tab was open all night and looked at for six seconds).
//
// MUTATION CHECK: put the bare `duration` column back in ListVisitEvents' SELECT and this
// goes red with 17220 where 6 is expected.
func TestVisitTrailDwellIsMeasuredNotWallClock(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })
	ctx := context.Background()

	base := time.Now().UTC().Add(-30 * time.Hour).Truncate(time.Hour)
	sess := "vt-dwell-session"
	vid := "vt-dwell-visitor-key-0000000000"

	seed := func(at time.Time, path string, duration, visible, engaged *float64) {
		t.Helper()
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type,
				timestamp, duration, visible_duration, engaged_duration)
			VALUES (gen_random_uuid(), $1, $2, $3, 'pageview', $4, 'desktop', $5, $6, $7, $8)`,
			site.ID, sess, vid, path, at, duration, visible, engaged)
		if err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
	f := func(v float64) *float64 { return &v }

	// The overnight page: wall-clock says 4h47m, visible time says six seconds, and no
	// engaged measurement exists because an older tracker wrote it.
	seed(base, "/settings/account/security", f(17220), f(6), nil)
	// A page from the new tracker: the measurement wins over both bounds.
	seed(base.Add(30*time.Second), "/sites", f(400), f(400), f(11))
	// A page with no beacon at all: unmeasured is an em dash on the screen, so NULL here.
	seed(base.Add(60*time.Second), "/funnels", nil, nil, nil)

	events, total, err := db.ListVisitEvents(ctx, site.ID, vid, sess, 1, base.Add(-time.Hour), base.Add(3*time.Hour), 50, 0)
	if err != nil {
		t.Fatalf("ListVisitEvents: %v", err)
	}
	if total != 3 || len(events) != 3 {
		t.Fatalf("got %d events (total %d), want 3", len(events), total)
	}

	want := []struct {
		path string
		secs *float64
	}{
		{"/settings/account/security", f(6)},
		{"/sites", f(11)},
		{"/funnels", nil},
	}
	for i, w := range want {
		got := events[i].Duration
		switch {
		case w.secs == nil && got != nil:
			t.Errorf("step %d (%s): dwell = %v, want NULL — an unbeaconed step is an em dash, never a number", i, w.path, *got)
		case w.secs != nil && got == nil:
			t.Errorf("step %d (%s): dwell = NULL, want %v", i, w.path, *w.secs)
		case w.secs != nil && got != nil && *got != *w.secs:
			t.Errorf("step %d (%s): dwell = %v, want %v — the trail is showing the wall-clock column again", i, w.path, *got, *w.secs)
		}
	}
}
