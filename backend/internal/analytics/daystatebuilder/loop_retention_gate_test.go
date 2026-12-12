package daystatebuilder_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// TestLoopRetentionDisabledByDefaultNeverPurgesOnBoot is the review-finding regression test:
// Loop's retention branch used to run unconditionally, and lastRetention's own zero value made
// the VERY FIRST tick after boot always qualify (time.Since the zero time always exceeds any
// real RetentionInterval) — so bringing pulse-daystate up at all, regardless of
// DASHBOARD_CH_DAYSTATE/DAYSTATE_OPEN_DAY, ran a real, synchronous DELETE against the shared
// production `pulse.events` CDC mirror for every site with a non-zero data_retention_months
// within seconds of the pod starting. RetentionInterval is set to 1ms here — if the gate were
// not there, retention would have fired on literally the first loop iteration.
//
// Mutation check: removing `l.Cfg.RetentionEnabled &&` from loop.go's retention condition makes
// this test fail — the old event is gone after the loop runs.
func TestLoopRetentionDisabledByDefaultNeverPurgesOnBoot(t *testing.T) {
	pg := pgTestDB(t)
	ch := chTestDB(t)

	siteID := insertTestSite(t, pg)
	if _, err := pg.Exec(`UPDATE sites SET data_retention_months = 1 WHERE id = $1`, siteID); err != nil {
		t.Fatalf("set data_retention_months: %v", err)
	}

	// Comfortably older than a 1-month retention cutoff — exactly the kind of row
	// PurgeSiteRetention deletes once RunRetention actually runs. A state row, not an event: the
	// pass deletes no events since §4A.11 of the Phase 4 design (one deletion path for events).
	oldDay := time.Now().UTC().AddDate(0, -6, 0)
	insertTotalRow(t, ch, daystate.Settled, siteID, oldDay.Format("2006-01-02"), 1, oldDay)
	if n := totalRowCount(t, ch, daystate.Settled, siteID); n != 1 {
		t.Fatalf("precondition: ds_total rows = %d, want 1", n)
	}

	ctx, cancel := context.WithCancel(context.Background())

	loop := &daystatebuilder.Loop{
		Cfg: &daystatebuilder.Config{
			TickInterval: 20 * time.Millisecond,
			// 1ms: if RetentionEnabled's gate were missing, the FIRST tick would already
			// qualify (lastRetention's zero value), and every subsequent tick would qualify
			// again — this interval exists only to make a would-be-unguarded retention pass
			// as likely to fire as possible within this test's short run.
			RetentionInterval: time.Millisecond,
			// RetentionEnabled deliberately left unset (false, the zero value) — this test is
			// about the DEFAULT, never an explicit "on" this review has no reason to exercise.
			RecentClosedDays: 5,
			BackfillDays:     90,
		},
		CH:      ch,
		PG:      pg,
		Builder: daystate.NewBuilder(ch),
		Ready:   daystatebuilder.NewReadinessState(),
	}

	runErr := make(chan error, 1)
	go func() { runErr <- loop.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runErr:
		case <-time.After(5 * time.Second):
			t.Error("loop.Run did not return after ctx cancellation")
		}
	})

	// Several TickIntervals' worth of real wall-clock time — enough for many retention-eligible
	// ticks to have come and gone if the gate were not there.
	time.Sleep(300 * time.Millisecond)

	if n := totalRowCount(t, ch, daystate.Settled, siteID); n != 1 {
		t.Fatalf("ds_total rows after the loop ran with retention disabled = %d, want 1 (the old state must survive — retention must never run on boot by default)", n)
	}
}
