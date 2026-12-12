package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// Integration tests for planned work (migration 315, phase 5): windows kept under their site and its own checks, a
// check inside the work that changes nothing else, and the incident queries that never read it as a failure.
// Self-skip without the test database (testDB); CI selects them by the TestUptime prefix in the database baseline.

func maintenanceSpec(from time.Time, monitorIDs ...string) UptimeMaintenanceSpec {
	return UptimeMaintenanceSpec{Name: "Database upgrade", StartsAt: from, EndsAt: from.Add(time.Hour), Repeats: "once",
		MonitorIDs: monitorIDs, NoticeLook: "top"}
}

// MUST FAIL ON: a window covering another site's check; a window read, changed or deleted through another site; a
// deleted check left in its windows; "End the work now" not kept.
func TestUptimeMaintenanceWindowsKeptScoped(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	other := seedSite(t, c, seedOrg(t, c))
	a, b := seedUptimeMonitor(t, c, site.ID), seedUptimeMonitor(t, c, site.ID)
	theirs := seedUptimeMonitor(t, c, other.ID)
	from := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)

	if _, err := c.CreateUptimeMaintenance(ctx, site.ID, maintenanceSpec(from, a.ID, theirs.ID)); !errors.Is(err, ErrUptimeMaintenanceChecks) {
		t.Fatalf("another site's check: %v, want refused", err)
	}
	w, err := c.CreateUptimeMaintenance(ctx, site.ID, maintenanceSpec(from, a.ID, b.ID))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(w.MonitorIDs) != 2 || w.Name != "Database upgrade" || !w.StartsAt.Equal(from) || w.NoticeOn || w.NoticeLook != "top" {
		t.Errorf("kept %+v", w)
	}
	if list, err := c.ListUptimeMaintenance(ctx, other.ID); err != nil || len(list) != 0 {
		t.Errorf("another site lists %d windows (%v)", len(list), err)
	}
	if _, err := c.UpdateUptimeMaintenance(ctx, other.ID, w.ID, maintenanceSpec(from, theirs.ID)); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("an update through another site: %v", err)
	}
	if err := c.DeleteUptimeMaintenance(ctx, other.ID, w.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a delete through another site: %v", err)
	}

	ended, err := c.EndUptimeMaintenanceOccurrence(ctx, site.ID, w.ID, from, from.Add(15*time.Minute))
	if err != nil || ended.EndedOccurrence == nil || !ended.EndedOccurrence.Equal(from) {
		t.Fatalf("end now: %+v %v", ended, err)
	}
	list, _ := c.ListUptimeMaintenance(ctx, site.ID)
	if len(list) != 1 || list[0].EndedEarlyAt == nil || !list[0].EndedEarlyAt.Equal(from.Add(15*time.Minute)) {
		t.Errorf("ended early, read back: %+v", list)
	}

	if _, err := c.getDB().ExecContext(ctx, `DELETE FROM uptime_monitors WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	list, _ = c.ListUptimeMaintenance(ctx, site.ID)
	if len(list) != 1 || len(list[0].MonitorIDs) != 1 || list[0].MonitorIDs[0] != a.ID {
		t.Errorf("after a check was deleted: %+v", list)
	}
	if err := c.DeleteUptimeMaintenance(ctx, site.ID, w.ID); err != nil {
		t.Errorf("delete: %v", err)
	}
}

// MUST FAIL ON: a check inside the work moving the monitor's confirmed status; the work's failures counted toward
// confirming the next one; an incident's failed checks counting the work; the reconcile ending an outage at the first
// check of the work.
func TestUptimeMaintenanceCheckCountsNeitherWay(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	m := seedUptimeMonitor(t, c, site.ID)
	other := seedUptimeMonitor(t, c, site.ID)
	now := time.Now().UTC()
	if _, err := c.CreateUptimeMaintenance(ctx, site.ID, maintenanceSpec(now.Add(-10*time.Minute).Truncate(time.Second), m.ID)); err != nil {
		t.Fatal(err)
	}
	if covered, err := c.UptimeMaintenanceCovers(ctx, m.ID, now); err != nil || !covered {
		t.Errorf("the covered check now: %v %v", covered, err)
	}
	if covered, _ := c.UptimeMaintenanceCovers(ctx, other.ID, now); covered {
		t.Error("a check the work does not cover is covered")
	}
	if covered, _ := c.UptimeMaintenanceCovers(ctx, m.ID, now.Add(2*time.Hour)); covered {
		t.Error("covered after the work ended")
	}

	// An outage open before the work: down, two checks inside the work, down again.
	msg := "unexpected status code: 502 (expected 200)"
	code := 502
	_, startedAt, err := c.InsertUptimeCheck(ctx, m.ID, site.ID, "down", "down", nil, &code, &msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpsertOpenUptimeIncident(ctx, m.ID, startedAt, "down", &code, &msg); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := c.InsertUptimeMaintenanceCheck(ctx, m.ID, "down", nil, &code, &msg); err != nil {
			t.Fatalf("a check inside the work: %v", err)
		}
	}
	var last, effective string
	if err := c.getDB().QueryRowContext(ctx, `SELECT last_status FROM uptime_monitors WHERE id = $1`, m.ID).Scan(&last); err != nil || last != "down" {
		t.Errorf("the monitor's confirmed status after the work's checks: %q %v, want it unchanged", last, err)
	}
	if err := c.getDB().QueryRowContext(ctx, `SELECT effective_status FROM uptime_checks WHERE monitor_id = $1 ORDER BY checked_at DESC LIMIT 1`, m.ID).Scan(&effective); err != nil || effective != EffectiveStatusMaintenance {
		t.Errorf("kept as %q %v", effective, err)
	}
	if n, err := c.GetConsecutiveUptimeResults(ctx, m.ID, "down", 5); err != nil || n != 0 {
		t.Errorf("the run after the work: %d %v, want it broken by the work", n, err)
	}
	if _, _, err := c.InsertUptimeCheck(ctx, m.ID, site.ID, "down", "down", nil, &code, &msg); err != nil {
		t.Fatal(err)
	}

	// The fast path missed the recovery: the reconcile closes the outage at the first up check, not inside the work.
	_, upAt, err := c.InsertUptimeCheck(ctx, m.ID, site.ID, "up", "up", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ReconcileUptimeIncidents(ctx); err != nil {
		t.Fatal(err)
	}
	var ended time.Time
	var failed int
	if err := c.getDB().QueryRowContext(ctx, `SELECT ended_at, failed_checks FROM uptime_incidents WHERE monitor_id = $1`, m.ID).Scan(&ended, &failed); err != nil {
		t.Fatal(err)
	}
	if !ended.Equal(upAt) || failed != 2 {
		t.Errorf("closed at %v with %d failed checks, want at the up check %v with 2 (the work's not counted)", ended, failed, upAt)
	}
}
