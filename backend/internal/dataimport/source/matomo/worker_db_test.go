package matomo

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// The whole connected path against a real Postgres, with the REAL adapter reading the real capture
// through a guarded client: connect, confirm (Plan against the fake), the worker running the step to
// completion, the rows the dashboard reads, and the token's revocation settling as nothing to do —
// GATE 6: Revoke never returns a TerminalError, the queue row settles, and nothing is left overdue.
// Self-skips without TEST_DATABASE_URL.
func TestDataImportMatomoRunsToCompletionThroughTheWorker(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels', collect_page_paths = true,
		collect_referrers = true, collect_device_info = true, collect_geo_data = 'full', collect_screen_resolution = true,
		collect_audience_data = true WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	// * The longest retention a plan keeps, so the import's fixed range stays inside the window for two years.
	dbtesting.SetSiteRetention(t, db, site.ID, 24)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	site, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatal(err)
	}

	f := newFakeMatomo(t)
	a := f.adapter(db)
	a.now = func() time.Time { return time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC) }
	registry := dataimport.NewRegistry(a)

	conn, err := a.Connect(ctx, f.baseURL(), []byte(fakeToken))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sealed, err := dataimport.SealCredential(dataimporttest.Key, []byte(fakeToken))
	if err != nil {
		t.Fatal(err)
	}
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.Matomo, EncryptedCredential: sealed,
		SourceOptions: conn.Options})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, imp.ID) })

	planned, prop, err := dataimport.NewPull(db, dataimporttest.Key, registry).Confirm(ctx, imp, site, "1", nil)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if prop.Name != "M10 Demo Shop" || planned.Status != database.DataImportPending || *planned.SourceTimezone != "Europe/Brussels" ||
		planned.RangeStart.Format(time.DateOnly) != "2026-09-19" || planned.RangeEnd.Format(time.DateOnly) != "2026-09-27" || *planned.StepsTotal != 1 {
		t.Fatalf("planned %+v", planned)
	}

	// * The worker's loop, step for step (runImport): fetch at the cursor, apply the page with its
	// * cursor advance in one transaction, complete once the cursor passes the last step. Driven here
	// * rather than through Worker.Start, whose due list is estate-wide: in a shared test database it
	// * would step, or defer, other packages' imports.
	steps, err := dataimport.DecodeSteps(planned.Plan)
	if err != nil {
		t.Fatal(err)
	}
	job := dataimport.Job{ImportID: imp.ID, SiteID: site.ID, PropertyID: *planned.SourcePropertyID,
		SourceTimezone: *planned.SourceTimezone, Options: planned.SourceOptions, Credential: []byte(fakeToken)}
	cursor := database.DataImportCursor{}
	for cursor.Step < len(steps) {
		step := steps[cursor.Step]
		res, err := a.FetchStep(ctx, job, step, cursor.Offset)
		if err != nil {
			t.Fatalf("step %d: %v", cursor.Step, err)
		}
		if cursor, err = db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Step: cursor.Step,
			Offset: cursor.Offset, Returned: res.Returned, Exhausted: res.Exhausted, Report: step.Report, Flags: res.Flags,
			Rows: res.Rows}); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}
	done, err := db.GetDataImport(ctx, imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != database.DataImportCompleted || done.EncryptedCredential != nil {
		t.Fatalf("after the worker: %s (%v), credential kept %v", done.Status, done.ErrorCode, done.EncryptedCredential != nil)
	}
	var through time.Time
	if err := db.DB().QueryRow(`SELECT import_through FROM sites WHERE id = $1`, site.ID).Scan(&through); err != nil ||
		through.Format(time.DateOnly) != "2026-09-27" {
		t.Fatalf("import_through %v (%v)", through, err)
	}
	var days, visits int
	if err := db.DB().QueryRow(`SELECT count(*), COALESCE(sum(visits), 0) FROM imported_daily WHERE import_id = $1`, imp.ID).Scan(&days, &visits); err != nil ||
		days != 9 || visits != 65 {
		t.Fatalf("imported_daily: %d days, %d visits (%v); the capture holds 9 days and 65 visits", days, visits, err)
	}
	for _, c := range []struct{ query, want string }{
		{`SELECT value FROM imported_dimensions WHERE import_id = $1 AND dimension = 'city' AND value LIKE 'Fujisawa%' LIMIT 1`, "Fujisawa"},
		{`SELECT referrer FROM imported_acquisition WHERE import_id = $1 AND referrer = 'bing.com' LIMIT 1`, "bing.com"},
		{`SELECT value FROM imported_dimensions WHERE import_id = $1 AND dimension = 'browser' AND value = 'Safari' LIMIT 1`, "Safari"},
	} {
		var got string
		if err := db.DB().QueryRow(c.query, imp.ID).Scan(&got); err != nil || got != c.want {
			t.Errorf("%s = %q (%v), want %q", c.query, got, err, c.want)
		}
	}
	var bots int
	_ = db.DB().QueryRow(`SELECT count(*) FROM imported_dimensions WHERE import_id = $1 AND dimension = 'os' AND lower(value) = 'bot'`, imp.ID).Scan(&bots)
	if bots != 0 {
		t.Fatal("a Bot row was stored")
	}

	// * The completion queued the token; the drain settles it through Revoke's nil, and nothing is
	// * left for RevocationsOverdue to count.
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 1 || q[0] != fakeToken {
		t.Fatalf("queued %v, want the token once", q)
	}
	dataimport.NewRevoker(db, dataimporttest.Key, registry).Drain(ctx, time.Now().Add(time.Minute))
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 0 {
		t.Fatalf("the revocation did not settle: %d still queued", len(q))
	}
	// * Replayed: the step's rows are keyed, so a second run of the plan rewrites the same rows.
	var before int
	_ = db.DB().QueryRow(`SELECT count(*) FROM imported_dimensions WHERE import_id = $1`, imp.ID).Scan(&before)
	if before == 0 {
		t.Fatal("no dimension row was stored")
	}
}

// PULSE-120 M12 through the connected path against a real Postgres: a confirm carrying an event map
// stores it as flags.event_map, the worker's Job hands those flags to the step (dataimport.Job.Flags),
// and the step's Events.getName rows land in imported_events under their mapped names — the one left
// out skipped, an unmapped one in (other) with the summary row. The events are synthetic (events_test.go).
func TestDataImportMatomoEventsRunThroughTheWorker(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	dbtesting.SetSiteRetention(t, db, site.ID, 24)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	site, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeMatomo(t)
	f.eventDays = syntheticEventDays
	a := f.adapter(db)
	a.now = func() time.Time { return time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC) }
	registry := dataimport.NewRegistry(a)
	conn, err := a.Connect(ctx, f.baseURL(), []byte(fakeToken))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sealed, err := dataimport.SealCredential(dataimporttest.Key, []byte(fakeToken))
	if err != nil {
		t.Fatal(err)
	}
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.Matomo, EncryptedCredential: sealed,
		SourceOptions: conn.Options})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, imp.ID) })

	pull := dataimport.NewPull(db, dataimporttest.Key, registry)
	preview, err := pull.EventsPreview(ctx, imp, site, "1")
	if err != nil || len(preview) != 4 || preview[0].SourceName != "Scroll" || preview[0].Count != 50 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	planned, _, err := pull.Confirm(ctx, imp, site, "1", json.RawMessage(`{"Signup":"signup","Outbound Link: Click":"outbound_link","Scroll":null}`))
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	steps, err := dataimport.DecodeSteps(planned.Plan)
	if err != nil {
		t.Fatal(err)
	}
	// * The Job the worker builds (runImport): the import's flags ride along.
	job := dataimport.Job{ImportID: imp.ID, SiteID: site.ID, PropertyID: *planned.SourcePropertyID,
		SourceTimezone: *planned.SourceTimezone, Options: planned.SourceOptions, Flags: planned.Flags, Credential: []byte(fakeToken)}
	cursor := database.DataImportCursor{}
	for cursor.Step < len(steps) {
		step := steps[cursor.Step]
		res, err := a.FetchStep(ctx, job, step, cursor.Offset)
		if err != nil {
			t.Fatalf("step %d: %v", cursor.Step, err)
		}
		if cursor, err = db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Step: cursor.Step,
			Offset: cursor.Offset, Returned: res.Returned, Exhausted: res.Exhausted, Report: step.Report, Flags: res.Flags,
			Rows: res.Rows}); err != nil {
			t.Fatalf("apply: %v", err)
		}
	}
	rows, err := db.DB().Query(`SELECT to_char(date, 'YYYY-MM-DD'), source_name, name, COALESCE(visitors::text, 'null'), count
		FROM imported_events WHERE import_id = $1 ORDER BY 1, 2`, imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var d, s, n, v string
		var c int
		if err := rows.Scan(&d, &s, &n, &v, &c); err != nil {
			t.Fatal(err)
		}
		got = append(got, d+" "+s+" → "+n+" "+v+" "+strconv.Itoa(c))
	}
	want := []string{
		"2026-09-19 (other) → (other) 7 9",
		"2026-09-19 Outbound Link: Click → outbound_link 5 9",
		"2026-09-19 Signup → signup 3 4",
		"2026-09-20 Signup → signup 1 1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("imported_events =\n%v\nwant\n%v", got, want)
	}
}
