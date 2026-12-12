package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// DB-backed tests of report_schedules (migration 204): the due scan, the scheduled period's
// idempotency on report_snapshots, the advance's compare-and-set, stopping, and the
// team-membership check (D7).

func TestReportScheduleLifecycleAndDueRun(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	member := dbtesting.SeedOrgMember(t, db, org, "member")
	stranger := uuid.NewString()
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM report_schedules WHERE site_id = $1`, site.ID) })

	now := time.Now().UTC().Truncate(time.Microsecond)
	due := &database.ReportSchedule{
		SiteID: site.ID, OrganizationID: org, Name: "Monthly", Every: "month", Compare: "previous",
		Sections: []string{"headline"}, PDFTheme: "light", RecipientUserIDs: []string{member},
		NextRunAt: now.Add(-time.Minute),
	}
	if err := db.CreateReportSchedule(ctx, due); err != nil {
		t.Fatal(err)
	}
	thirty := 30
	later := &database.ReportSchedule{
		SiteID: site.ID, OrganizationID: org, Name: "Quarterly", Every: "quarter", Compare: "year",
		Sections: []string{"headline", "growth"}, PDFTheme: "dark", ExpiresInDays: &thirty,
		RecipientUserIDs: []string{member}, NextRunAt: now.Add(24 * time.Hour),
	}
	if err := db.CreateReportSchedule(ctx, later); err != nil {
		t.Fatal(err)
	}

	list, err := db.ListReportSchedules(ctx, site.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %d %v", len(list), err)
	}
	if list[0].ID != later.ID || *list[0].ExpiresInDays != 30 || list[0].RecipientUserIDs[0] != member {
		t.Errorf("newest first with its fields: %+v", list[0])
	}

	dueList, err := db.ListDueReportSchedules(ctx, now, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range dueList {
		if s.ID == later.ID {
			t.Error("a schedule due tomorrow is listed as due")
		}
		found = found || s.ID == due.ID
	}
	if !found {
		t.Fatal("the due schedule is not listed")
	}

	// One report per schedule period, whoever freezes it second.
	sid := due.ID
	first := seedReport(t, db, site, &sid, "2026-09-01")
	second := &database.ReportSnapshot{
		SiteID: site.ID, OrganizationID: org, Name: "Monthly", TokenHash: uuid.NewString(), TokenEnc: []byte("other"),
		PeriodFrom: "2026-09-01", PeriodTo: "2026-09-30", Compare: "previous", Sections: []string{"headline"},
		PDFTheme: "light", Payload: json.RawMessage(`{"version":1}`), ScheduleID: &sid,
	}
	existed, err := db.CreateReportSnapshot(ctx, second)
	if err != nil || !existed || second.ID != first.ID || string(second.TokenEnc) != "sealed" {
		t.Errorf("second freeze of the period = existed %v id %s (first %s) err %v", existed, second.ID, first.ID, err)
	}
	var n int
	_ = db.DB().QueryRow(`SELECT count(*) FROM report_snapshots WHERE schedule_id = $1`, sid).Scan(&n)
	if n != 1 {
		t.Errorf("%d reports for one schedule period, want 1", n)
	}

	// The advance is a compare-and-set: a replica that computed from a stale next_run_at moves
	// nothing.
	next := now.AddDate(0, 1, 0)
	if err := db.AdvanceReportSchedule(ctx, due.ID, due.NextRunAt, next, now); err != nil {
		t.Fatal(err)
	}
	if err := db.AdvanceReportSchedule(ctx, due.ID, due.NextRunAt, next.AddDate(0, 1, 0), now); err != nil {
		t.Fatal(err)
	}
	var gotNext time.Time
	var lastRun *time.Time
	_ = db.DB().QueryRow(`SELECT next_run_at, last_run_at FROM report_schedules WHERE id = $1`, due.ID).Scan(&gotNext, &lastRun)
	if !gotNext.Equal(next) || lastRun == nil {
		t.Errorf("next_run_at = %s last_run_at = %v, want %s once", gotNext, lastRun, next)
	}

	// Stopping: gone from the list and from the due scan; twice is not found.
	if _, err := db.StopReportSchedule(ctx, site.ID, later.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StopReportSchedule(ctx, site.ID, later.ID); !errors.Is(err, database.ErrReportScheduleNotFound) {
		t.Errorf("second stop = %v", err)
	}
	if list, _ := db.ListReportSchedules(ctx, site.ID); len(list) != 1 {
		t.Errorf("list after stop = %d", len(list))
	}
	if dl, _ := db.ListDueReportSchedules(ctx, now.Add(48*time.Hour), 50); containsSchedule(dl, later.ID) {
		t.Error("a stopped schedule is due")
	}

	// D7: only current team members.
	got, err := db.CurrentOrgMembers(ctx, org, []string{stranger, member})
	if err != nil || len(got) != 1 || got[0] != member {
		t.Errorf("current members = %v %v, want only %s", got, err, member)
	}
}

func containsSchedule(list []*database.ReportSchedule, id string) bool {
	for _, s := range list {
		if s.ID == id {
			return true
		}
	}
	return false
}
