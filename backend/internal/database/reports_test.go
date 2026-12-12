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

// DB-backed tests of report_snapshots and report_schedules (migrations 203/204): the anonymous
// lookup's one answer for every closed link, revocation deleting the numbers, the scheduled
// period's idempotency, the due scan, the advance's compare-and-set and the team-membership
// check.

func seedReport(t *testing.T, db *database.Client, site *database.Site, scheduleID *string, periodFrom string) *database.ReportSnapshot {
	t.Helper()
	r := &database.ReportSnapshot{
		SiteID: site.ID, OrganizationID: *site.OrganizationID, Name: "Investor update",
		TokenHash: uuid.NewString(), TokenEnc: []byte("sealed"),
		PeriodFrom: periodFrom, PeriodTo: "2026-09-30", Compare: "previous",
		Sections: []string{"headline", "growth"}, PDFTheme: "dark",
		Payload: json.RawMessage(`{"version":1,"name":"Investor update"}`), ScheduleID: scheduleID,
	}
	existed, err := db.CreateReportSnapshot(context.Background(), r)
	if err != nil {
		t.Fatalf("create report: %v", err)
	}
	if existed && scheduleID == nil {
		t.Fatal("an unscheduled report reported existed")
	}
	return r
}

func TestReportSnapshotLifecycle(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	other := dbtesting.SeedSite(t, db, org)

	r := seedReport(t, db, site, nil, "2026-09-01")
	if r.ID == "" || r.ViewCount != 0 || r.CreatedAt.IsZero() {
		t.Fatalf("created = %+v", r)
	}

	// The anonymous lookup, with the payload and the site's domain.
	got, err := db.GetReportSnapshotByTokenHash(ctx, r.TokenHash)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got.ID != r.ID || string(got.Payload) == "" || got.SiteDomain == "" || got.PDFTheme != "dark" ||
		got.PeriodFrom != "2026-09-01" || len(got.Sections) != 2 || string(got.TokenEnc) != "sealed" {
		t.Errorf("lookup = %+v", got)
	}
	if _, err := db.GetReportSnapshotByTokenHash(ctx, "no-such-hash"); !errors.Is(err, database.ErrReportNotFound) {
		t.Errorf("unknown token = %v, want ErrReportNotFound", err)
	}

	// Member reads are per site: another site's id is not found.
	if _, err := db.GetReportSnapshot(ctx, other.ID, r.ID); !errors.Is(err, database.ErrReportNotFound) {
		t.Errorf("cross-site get = %v", err)
	}
	list, err := db.ListReportSnapshots(ctx, site.ID)
	if err != nil || len(list) != 1 || list[0].ID != r.ID || list[0].Payload != nil {
		t.Errorf("list = %+v %v (payload must not be loaded)", list, err)
	}

	// The view count is a number, and nothing else changes.
	for i := 0; i < 3; i++ {
		if err := db.IncrementReportViewCount(ctx, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	if g, _ := db.GetReportSnapshot(ctx, site.ID, r.ID); g.ViewCount != 3 {
		t.Errorf("view_count = %d, want 3", g.ViewCount)
	}

	// Revoking another site's report does nothing.
	if _, err := db.RevokeReportSnapshot(ctx, other.ID, r.ID); !errors.Is(err, database.ErrReportNotFound) {
		t.Errorf("cross-site revoke = %v", err)
	}
	revoked, err := db.RevokeReportSnapshot(ctx, site.ID, r.ID)
	if err != nil || revoked.RevokedAt == nil || revoked.TokenEnc != nil || revoked.PasswordHash != nil {
		t.Fatalf("revoke = %+v %v", revoked, err)
	}
	var payload string
	if err := db.DB().QueryRow(`SELECT payload::text FROM report_snapshots WHERE id = $1`, r.ID).Scan(&payload); err != nil || payload != "{}" {
		t.Errorf("payload after revoke = %q %v, want {}", payload, err)
	}
	if _, err := db.GetReportSnapshotByTokenHash(ctx, r.TokenHash); !errors.Is(err, database.ErrReportNotFound) {
		t.Errorf("a revoked link = %v, want the same ErrReportNotFound as an unknown one", err)
	}
	if _, err := db.RevokeReportSnapshot(ctx, site.ID, r.ID); !errors.Is(err, database.ErrReportNotFound) {
		t.Errorf("second revoke = %v", err)
	}
	if err := db.IncrementReportViewCount(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if g, _ := db.GetReportSnapshot(ctx, site.ID, r.ID); g.ViewCount != 3 {
		t.Errorf("a revoked report's view count moved to %d", g.ViewCount)
	}

	// A deleted site's reports close with it.
	r2 := seedReport(t, db, other, nil, "2026-09-01")
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetReportSnapshotByTokenHash(ctx, r2.TokenHash); !errors.Is(err, database.ErrReportNotFound) {
		t.Errorf("a deleted site's report = %v", err)
	}

	// Expiry is the caller's rule, carried on the row.
	past := time.Now().Add(-time.Hour)
	r3 := seedReport(t, db, site, nil, "2026-08-01")
	if _, err := db.DB().Exec(`UPDATE report_snapshots SET expires_at = $2 WHERE id = $1`, r3.ID, past); err != nil {
		t.Fatal(err)
	}
	g3, err := db.GetReportSnapshotByTokenHash(ctx, r3.TokenHash)
	if err != nil || g3.Readable(time.Now()) {
		t.Errorf("expired report = %+v %v: the row comes back and is not readable", g3, err)
	}
}
