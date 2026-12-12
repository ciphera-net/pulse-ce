package ga4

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

// The whole connected path against a real Postgres with the REAL adapter reading the fake Google: the
// server resolves the property, the hostnames and events previews, the confirm (Plan against the fake,
// the selection stored as source options, the event map as flags), every step applied with its cursor,
// completion, the rows the dashboard reads, and the grant REVOKED at Google by the revocation queue.
// Self-skips without TEST_DATABASE_URL.
func TestDataImportGA4RunsToCompletionThroughTheWorker(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET domain = 'site.example', timezone = 'Europe/Brussels',
		collect_page_paths = true, collect_referrers = true, collect_device_info = true, collect_geo_data = 'full',
		collect_screen_resolution = true, collect_audience_data = true WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	// * The longest retention a plan keeps: the import's fixed 2026 range is past the free tier's 6 months.
	dbtesting.SetSiteRetention(t, db, site.ID, 24)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	site, err := db.GetSiteByID(ctx, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeGoogle(t)
	a := f.adapter(db)
	registry := dataimport.NewRegistry(a)

	sealed, err := dataimport.SealCredential(dataimporttest.Key, freshCredential())
	if err != nil {
		t.Fatal(err)
	}
	label := "owner@example.test"
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: site.ID, Source: sourceid.GA4, EncryptedCredential: sealed,
		SourceAccountLabel: &label, SourceOptions: json.RawMessage(`{"google_sub":"109876543210987654321","google_email":"owner@example.test"}`)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, imp.ID) })

	pull := dataimport.NewPull(db, dataimporttest.Key, registry)
	prop, err := pull.ResolveProperty(ctx, imp, site)
	if err != nil || prop.ID != "properties/556606761" {
		t.Fatalf("resolve = %+v, %v", prop, err)
	}
	hosts, err := pull.Hostnames(ctx, imp, site, prop.ID)
	if err != nil || len(hosts.Hosts) != 4 {
		t.Fatalf("hostnames = %+v, %v", hosts, err)
	}
	preview, err := pull.EventsPreview(ctx, imp, site, prop.ID)
	if err != nil || len(preview) != 4 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	selection := json.RawMessage(`{"stream_ids":["11223344"],"hostnames":["site.example","www.site.example"]}`)
	planned, _, err := pull.ConfirmSelected(ctx, imp, site, prop.ID,
		json.RawMessage(`{"click":"outbound_link","sign_up":"sign_up","Sign_Up":"sign_up","file_download":null}`), selection)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if planned.Status != database.DataImportPending || *planned.SourceTimezone != "Europe/Brussels" || *planned.SourcePropertyName != "Ciphera Test" ||
		planned.RangeStart.Format(time.DateOnly) != "2026-01-05" || planned.RangeEnd.Format(time.DateOnly) != "2026-03-09" ||
		*planned.StepsTotal != 3*len(reports) {
		t.Fatalf("planned %+v", planned)
	}
	opts := DecodeOptions(planned.SourceOptions)
	if !reflect.DeepEqual(opts.StreamIDs, []string{"11223344"}) || !reflect.DeepEqual(opts.Hostnames, []string{"site.example", "www.site.example"}) ||
		opts.GoogleSub != "109876543210987654321" {
		t.Fatalf("stored options %s", planned.SourceOptions)
	}

	// * The worker's loop (runImport), driven here: fetch at the cursor, apply with the cursor advance.
	steps, err := dataimport.DecodeSteps(planned.Plan)
	if err != nil {
		t.Fatal(err)
	}
	job := dataimport.Job{ImportID: imp.ID, SiteID: site.ID, PropertyID: *planned.SourcePropertyID, SourceTimezone: *planned.SourceTimezone,
		Options: planned.SourceOptions, Flags: planned.Flags, Credential: freshCredential()}
	cursor := database.DataImportCursor{}
	for cursor.Step < len(steps) {
		step := steps[cursor.Step]
		res, err := a.FetchStep(ctx, job, step, cursor.Offset)
		if err != nil {
			t.Fatalf("step %d (%s %s): %v", cursor.Step, step.Report, step.Start, err)
		}
		if cursor, err = db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Step: cursor.Step,
			Offset: cursor.Offset, Returned: res.Returned, Exhausted: res.Exhausted, Report: step.Report, Flags: res.Flags,
			Rows: res.Rows}); err != nil {
			t.Fatalf("apply %s: %v", step.Report, err)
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
		t.Fatalf("after the worker: %s, credential kept %v", done.Status, done.EncryptedCredential != nil)
	}
	var through time.Time
	if err := db.DB().QueryRow(`SELECT import_through FROM sites WHERE id = $1`, site.ID).Scan(&through); err != nil ||
		through.Format(time.DateOnly) != "2026-03-09" {
		t.Fatalf("import_through %v (%v)", through, err)
	}
	var days, visits, visitors int
	if err := db.DB().QueryRow(`SELECT count(*), sum(visits), sum(visitors) FROM imported_daily WHERE import_id = $1`, imp.ID).Scan(&days, &visits, &visitors); err != nil ||
		days != 3 || visits != 16 || visitors != 14 {
		t.Fatalf("imported_daily: %d days, %d visits, %d visitors (%v)", days, visits, visitors, err)
	}
	for _, c := range []struct{ query, want string }{
		{`SELECT value FROM imported_dimensions WHERE import_id = $1 AND dimension = 'page' AND value = '/' AND date = '2026-01-05'`, "/"},
		{`SELECT value FROM imported_dimensions WHERE import_id = $1 AND dimension = 'browser' AND value = 'Safari'`, "Safari"},
		{`SELECT value FROM imported_dimensions WHERE import_id = $1 AND dimension = 'city' AND value = 'Malé'`, "Malé"},
		{`SELECT referrer FROM imported_acquisition WHERE import_id = $1 AND referrer = 'Shared Link' LIMIT 1`, "Shared Link"},
		{`SELECT referrer FROM imported_acquisition WHERE import_id = $1 AND referrer = 'google.com' AND utm_medium = 'cpc'`, "google.com"},
		{`SELECT to_char(month, 'YYYY-MM-DD') FROM imported_monthly WHERE import_id = $1`, "2026-01-01"},
	} {
		var got string
		if err := db.DB().QueryRow(c.query, imp.ID).Scan(&got); err != nil || got != c.want {
			t.Errorf("%s = %q (%v), want %q", c.query, got, err, c.want)
		}
	}
	var pageviews int
	_ = db.DB().QueryRow(`SELECT pageviews FROM imported_dimensions WHERE import_id = $1 AND dimension = 'page' AND value = '/' AND date = '2026-01-05'`, imp.ID).Scan(&pageviews)
	if pageviews != 5 {
		t.Fatalf("/ on two hostnames = %d pageviews, want 5", pageviews)
	}
	rows, err := db.DB().Query(`SELECT to_char(date, 'YYYY-MM-DD'), source_name, name, count FROM imported_events WHERE import_id = $1 ORDER BY 1, source_name COLLATE "C"`, imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for rows.Next() {
		var d, s, n string
		var c int
		if err := rows.Scan(&d, &s, &n, &c); err != nil {
			t.Fatal(err)
		}
		events = append(events, d+" "+s+" → "+n+" "+strconv.Itoa(c))
	}
	rows.Close()
	// Byte order (COLLATE "C") on purpose: production's pulse database is en_US.utf8, which sorts
	// "click" before "Sign_Up", while CI's old Alpine Postgres sorted bytewise; the expected order
	// must not depend on which collation the test database was initialised with.
	want := []string{"2026-01-05 Sign_Up → sign_up 1", "2026-01-05 click → outbound_link 4", "2026-01-05 sign_up → sign_up 2", "2026-01-06 (other) → (other) 12"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("imported_events =\n%v\nwant\n%v", events, want)
	}

	// * The completion queued the grant; the drain REVOKES it at Google (a real Revoke, not Matomo's no-op).
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 1 {
		t.Fatalf("queued %d, want the credential once", len(q))
	}
	dataimport.NewRevoker(db, dataimporttest.Key, registry).Drain(ctx, time.Now().Add(time.Minute))
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 0 {
		t.Fatalf("the revocation did not settle: %d still queued", len(q))
	}
	// * The drain is estate-wide, so in a shared test database it also settles other tests' queued
	// * grants: count this import's token only.
	ours := 0
	for _, rv := range f.calls("/oauth/revoke") {
		if rv.Form["token"][0] == "1//refresh" {
			ours++
		}
	}
	if ours != 1 {
		t.Fatalf("this import's grant was revoked %d times, want once", ours)
	}
}
