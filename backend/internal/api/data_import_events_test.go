package api

// Imported events through the upload routes (PULSE-120 M12; design
// an internal note §3.12m12b, the build contract), against a
// real Postgres. Integration tests: they self-skip without TEST_DATABASE_URL via dbtesting.OpenDB.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

func eventsCreateBody(eventMap map[string]any) map[string]any {
	b := createBody()
	b["event_map"] = eventMap
	b["totals"].(map[string]any)["rows"].(map[string]any)["events"] = 4
	return b
}

func eventsOf(t *testing.T, f *uploadFixture, importID string) []string {
	t.Helper()
	rows, err := f.db.DB().Query(`SELECT to_char(date, 'YYYY-MM-DD'), source_name, name, COALESCE(visitors::text, 'null'), count
		FROM imported_events WHERE import_id = $1 ORDER BY date, source_name`, importID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d, s, n, v string
		var c int
		if err := rows.Scan(&d, &s, &n, &v, &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s → %s %s %d", d, s, n, v, c))
	}
	return out
}

// 🔑 §3.12m12b.2–.4 through the routes: an event_map on create turns the import's events on (the
// status object says so), a batch's events rows are named from the stored map — a null-mapped one
// skipped as event_excluded, (other) stored as itself, two source events mapped to one Pulse name
// kept as two rows — an unmapped source name is 400 row_outside_plan, and a bad map is 400
// invalid_event_map with nothing created.
func TestDataImportUploadEvents(t *testing.T) {
	f := newUploadFixture(t)

	w := send(f.router, http.MethodPost, f.path(""), eventsCreateBody(map[string]any{"Signup": "signup", "Signup (mobile)": "signup", "Page view": "pageview"}))
	if body := uploadBody(t, w); w.Code != http.StatusBadRequest || body["code"] != "invalid_event_map" {
		t.Fatalf("a map naming pageview = %d %v", w.Code, body)
	}
	var n int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM data_imports WHERE site_id = $1`, f.site.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused create stored %d imports (%v)", n, err)
	}

	w = send(f.router, http.MethodPost, f.path(""), eventsCreateBody(map[string]any{
		"Signup": "signup", "Signup (mobile)": "signup", "Outbound Link: Click": "outbound_link", "Page view": nil}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	st := uploadBody(t, w)
	id := st["id"].(string)
	if fmt.Sprint(st["upload"]) != "map[events:true]" || st["totals"].(map[string]any)["rows"].(map[string]any)["events"] != float64(4) {
		t.Fatalf("status object = upload %v, totals %v", st["upload"], st["totals"])
	}

	batches := f.path("/" + id + "/batches")
	ev := func(date, source string, visitors any, count int) map[string]any {
		return map[string]any{"date": date, "source_name": source, "visitors": visitors, "count": count}
	}
	w = send(f.router, http.MethodPost, batches, batchBody(0, 0, map[string]any{"events": []map[string]any{
		ev(ago(60), "Newsletter", 1, 1)}}))
	if body := uploadBody(t, w); w.Code != http.StatusBadRequest || body["code"] != "row_outside_plan" || body["table"] != "events" {
		t.Fatalf("an unmapped source event = %d %v", w.Code, body)
	}
	w = send(f.router, http.MethodPost, batches, batchBody(0, 0, map[string]any{"events": []map[string]any{
		ev(ago(60), "Signup", 3, 4), ev(ago(60), "Signup (mobile)", nil, 2), ev(ago(60), "Outbound Link: Click", 5, 9),
		ev(ago(60), "Page view", 40, 50), ev(ago(60), "(other)", nil, 6)}}))
	body := uploadBody(t, w)
	if w.Code != http.StatusOK || fmt.Sprint(body["applied"]) != "map[acquisition:0 daily:0 dimensions:0 events:4 monthly:0]" ||
		fmt.Sprint(body["skipped"]) != "map[event_excluded:1]" {
		t.Fatalf("events batch = %d %v", w.Code, body)
	}
	want := []string{
		ago(60) + " (other) → (other) null 6",
		ago(60) + " Outbound Link: Click → outbound_link 5 9",
		ago(60) + " Signup → signup 3 4",
		ago(60) + " Signup (mobile) → signup null 2",
	}
	if got := eventsOf(t, f, id); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored events =\n%v\nwant\n%v", got, want)
	}
	st = uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil))
	if fmt.Sprint(st["skipped"].(map[string]any)["server"]) != "map[event_excluded:1]" || fmt.Sprint(st["upload"]) != "map[events:true]" {
		t.Fatalf("status after the batch = %v", st)
	}
}

// 🔑 M12-c, M12-k: "the fingerprint of a no-events plan is unchanged, and a pre-M12 import resumes".
// The server compares the fingerprint it stored with the one each batch carries (judgeBatch, and
// ApplyDataImportBatch's guard) and computes none, so the capability bit is what must not move: an
// import stored exactly as a pre-M12 create stored it — flags.upload with no events key — reads
// upload.events = false, resumes under its stored fingerprint, keeps its flags.upload as it was, and
// refuses an events table rather than accepting rows it was never planned for.
//
// MUTATION CHECK: default a missing flags.upload.events to true in batchScope and this goes red.
func TestDataImportUploadPreM12ImportResumes(t *testing.T) {
	f := newUploadFixture(t)
	ctx := context.Background()
	preM12 := `{"fingerprint":"` + testPrint + `","totals":{"rows":{"daily":30,"monthly":0,"dimensions":12,"acquisition":3},"visitors":120,"pageviews":300},"skipped":{"bot_row":3},"visits_are_visitors":false}`
	imp, err := f.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{
		SiteID: f.site.ID, Source: sourceid.Plausible, SourceTimezone: "UTC", RangeStart: ago(60), RangeEnd: ago(31),
		Steps:  []database.UploadStep{{Start: ago(60), End: ago(46), Parts: 2}, {Start: ago(45), End: ago(31), Parts: 1}},
		Upload: json.RawMessage(preM12),
	})
	if err != nil {
		t.Fatal(err)
	}
	storedUpload := func() string {
		var s string
		if err := f.db.DB().QueryRow(`SELECT flags -> 'upload' FROM data_imports WHERE id = $1`, imp.ID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := storedUpload()

	st := uploadBody(t, send(f.router, http.MethodGet, f.path("/"+imp.ID), nil))
	if fmt.Sprint(st["upload"]) != "map[events:false]" || st["fingerprint"] != testPrint {
		t.Fatalf("a pre-M12 import's status = upload %v fingerprint %v", st["upload"], st["fingerprint"])
	}
	batches := f.path("/" + imp.ID + "/batches")
	w := send(f.router, http.MethodPost, batches, batchBody(0, 0, map[string]any{"events": []map[string]any{
		{"date": ago(60), "source_name": "Signup", "visitors": 1, "count": 1}}}))
	if body := uploadBody(t, w); w.Code != http.StatusBadRequest || body["code"] != "invalid_batch" || body["table"] != "events" {
		t.Fatalf("events on a pre-M12 import = %d %v", w.Code, body)
	}
	for _, b := range []map[string]any{batchBody(0, 0, dailyRows(ago(60))), batchBody(0, 1, dailyRows(ago(50))), batchBody(1, 0, dailyRows(ago(31)))} {
		w = send(f.router, http.MethodPost, batches, b)
		if body := uploadBody(t, w); w.Code != http.StatusOK || fmt.Sprint(body["applied"]) != "map[acquisition:0 daily:1 dimensions:0 monthly:0]" {
			t.Fatalf("a pre-M12 batch = %d %v", w.Code, body)
		}
	}
	if st = uploadBody(t, send(f.router, http.MethodGet, f.path("/"+imp.ID), nil)); st["status"] != "completed" {
		t.Fatalf("the pre-M12 import did not complete: %v", st)
	}
	if after := storedUpload(); after != before {
		t.Fatalf("flags.upload moved while the import ran:\n%s\n%s", before, after)
	}

	// * And a create by a pre-M12 client stores the pre-M12 bytes (the upload package pins the
	// * encoding; here the route): no events key reaches the row.
	if _, err := f.db.CancelDataImport(ctx, imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	w = send(f.router, http.MethodPost, f.path(""), createBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	var hasEvents, hasMap bool
	if err := f.db.DB().QueryRow(`SELECT flags -> 'upload' ? 'events', flags -> 'upload' ? 'event_map' FROM data_imports WHERE id = $1`,
		uploadBody(t, w)["id"]).Scan(&hasEvents, &hasMap); err != nil || hasEvents || hasMap {
		t.Fatalf("an events-less create stored events=%v event_map=%v (%v)", hasEvents, hasMap, err)
	}
}
