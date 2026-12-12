package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// * The analytics-import core's storage (migration 195, PULSE-83 M1). Every property below is
// * held by SQL — a composite foreign key, a partial unique index, one transaction, a guarded
// * UPDATE — so only a real Postgres can hold it. Design:
// * an internal note §3.2–§3.3.

type importFixture struct {
	db    *database.Client
	org   string
	sites []*database.Site
}

func newImportFixture(t *testing.T, sites int) *importFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	f := &importFixture{db: db, org: dbtesting.SeedOrg(t, db)}
	for i := 0; i < sites; i++ {
		f.sites = append(f.sites, dbtesting.SeedSite(t, db, f.org))
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, f.org) })
	return f
}

// connect creates an import in awaiting_property, as a connect callback would.
func (f *importFixture) connect(t *testing.T, siteID string, user *string) *database.DataImport {
	t.Helper()
	label := "owner@example.com"
	imp, err := f.db.CreateDataImport(context.Background(), database.NewDataImport{
		SiteID: siteID, Source: "fake", Kind: sourceid.KindOAuth, ConnectedByUserID: user, SourceAccountLabel: &label,
		EncryptedCredential: []byte("sealed-" + siteID),
	})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	return imp
}

// pending creates an import and confirms a plan of the named steps.
func (f *importFixture) pending(t *testing.T, siteID string, user *string, reports ...string) *database.DataImport {
	t.Helper()
	imp := f.connect(t, siteID, user)
	if err := f.db.StoreDataImportPlan(context.Background(), imp.ID, planOf(reports...)); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	return imp
}

// planOf is a one-month plan: every named report over all of January 2025.
func planOf(reports ...string) database.DataImportPlan {
	steps := make([]json.RawMessage, len(reports))
	for i, r := range reports {
		steps[i] = step(r, "2025-01-01", "2025-01-31")
	}
	return database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: "Europe/Brussels",
		RangeStart: "2025-01-01", RangeEnd: "2025-01-31", Steps: steps,
	}
}

// monthMajor is a plan over January and February 2025 in the documented order: every named
// report of January, then every one of February.
func monthMajor(reports ...string) database.DataImportPlan {
	p := planOf()
	p.RangeEnd = "2025-02-28"
	for _, m := range [][2]string{{"2025-01-01", "2025-01-31"}, {"2025-02-01", "2025-02-28"}} {
		for _, r := range reports {
			p.Steps = append(p.Steps, step(r, m[0], m[1]))
		}
	}
	return p
}

func step(report, start, end string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"report":%q,"start":%q,"end":%q}`, report, start, end))
}

// queued returns the credentials queued for revocation for one import, oldest first. The
// fixtures store plain bytes (they never reach a source here), so they read back as-is.
func queued(t *testing.T, db *database.Client, importID string) []string {
	t.Helper()
	rows, err := db.DB().Query(`SELECT encrypted_credential FROM data_import_revocations
		WHERE import_id = $1 ORDER BY created_at, id`, importID)
	if err != nil {
		t.Fatalf("read the revocation queue: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func sampleRows(date string) database.ImportedRows {
	return database.ImportedRows{
		Daily:   []database.ImportedDaily{{Date: date, Visitors: 10, Visits: 12, Pageviews: 30, SrcBounces: ptr(4)}},
		Monthly: []database.ImportedMonthly{{Month: date[:8] + "01", Visitors: 100, FullMonth: true}},
		Acquisition: []database.ImportedAcquisition{{Date: date, Referrer: "google.com", SrcSource: "google",
			SrcMedium: "organic", SrcCampaign: "(organic)", SrcChannelGroup: "Organic Search", Visitors: 5, Visits: 6, Pageviews: 9}},
		Dimensions: []database.ImportedDimension{
			{Date: date, Dimension: "page", Value: "/", Visitors: 7, Pageviews: ptr(20)},
			{Date: date, Dimension: "city", Parent: "BE", Value: "Ghent", Visitors: 3},
		},
	}
}

func importedCounts(t *testing.T, db *database.Client, importID string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, table := range []string{"imported_daily", "imported_monthly", "imported_acquisition", "imported_dimensions"} {
		var n int
		if err := db.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE import_id = $1`, importID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		out[table] = n
	}
	return out
}

func importThrough(t *testing.T, db *database.Client, siteID string) *string {
	t.Helper()
	var d *time.Time
	if err := db.DB().QueryRow(`SELECT import_through FROM sites WHERE id = $1`, siteID).Scan(&d); err != nil {
		t.Fatalf("read import_through: %v", err)
	}
	if d == nil {
		return nil
	}
	s := d.Format(time.DateOnly)
	return &s
}

func mustGetImport(t *testing.T, db *database.Client, id string) *database.DataImport {
	t.Helper()
	imp, err := db.GetDataImport(context.Background(), id)
	if err != nil || imp == nil {
		t.Fatalf("get import %s: %v (nil=%v)", id, err, imp == nil)
	}
	return imp
}

// 🔑 The composite foreign key is what makes a child's denormalised site_id true. The first draft
// had a bare site_id nothing enforced (review finding); a child naming another site than its
// import's must be refused by the schema itself, not by the Go that usually writes it.
func TestDataImportCompositeForeignKeyRefusesAnotherSitesRow(t *testing.T) {
	f := newImportFixture(t, 2)
	imp := f.connect(t, f.sites[0].ID, nil)

	// * Distinct dates, so the primary key can never be what refuses the second row.
	insert := func(siteID, date string) error {
		_, err := f.db.DB().Exec(`INSERT INTO imported_daily (import_id, site_id, date, visitors, visits, pageviews)
			VALUES ($1, $2, $3, 1, 1, 1)`, imp.ID, siteID, date)
		return err
	}
	// Positive control: the import's own site is accepted.
	if err := insert(f.sites[0].ID, "2025-01-01"); err != nil {
		t.Fatalf("a row naming the import's own site was refused: %v", err)
	}
	err := insert(f.sites[1].ID, "2025-01-02")
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "23503" {
		t.Fatalf("a row naming ANOTHER site than its import's must violate the composite FK (23503), got %v", err)
	}
	for _, table := range []string{"imported_monthly", "imported_acquisition", "imported_dimensions"} {
		var stmt string
		switch table {
		case "imported_monthly":
			stmt = `INSERT INTO imported_monthly (import_id, site_id, month, visitors, full_month) VALUES ($1, $2, '2025-01-01', 1, true)`
		case "imported_acquisition":
			stmt = `INSERT INTO imported_acquisition (import_id, site_id, date, referrer, src_source, src_medium, src_campaign,
				src_channel_group, visitors, visits, pageviews) VALUES ($1, $2, '2025-01-01', 'Direct', '(direct)', '(none)', '(not set)', 'Direct', 1, 1, 1)`
		case "imported_dimensions":
			stmt = `INSERT INTO imported_dimensions (import_id, site_id, date, dimension, value, visitors) VALUES ($1, $2, '2025-01-01', 'exit_page', '/', 1)`
		}
		// * The foreign-key case first: the own-site control would otherwise occupy the key.
		if _, err := f.db.DB().Exec(stmt, imp.ID, f.sites[1].ID); !errors.As(err, &pqErr) || pqErr.Code != "23503" {
			t.Errorf("%s: a row naming another site must violate the composite FK, got %v", table, err)
		}
		if _, err := f.db.DB().Exec(stmt, imp.ID, f.sites[0].ID); err != nil {
			t.Errorf("%s: a row naming the import's own site was refused: %v", table, err)
		}
	}
}

// v1 allows one non-cancelled import per site, and "delete" is status='cancelled' — so the index
// must let a site import again the moment the previous import is cancelled, while its rows are
// still being deleted in batches.
func TestDataImportOnePerSiteUntilCancelled(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	site := f.sites[0].ID

	first := f.connect(t, site, nil)
	if _, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: site, Source: "fake", Kind: sourceid.KindOAuth}); !errors.Is(err, database.ErrDataImportExists) {
		t.Fatalf("a second live import on one site must be refused with ErrDataImportExists, got %v", err)
	}
	if _, err := f.db.CancelDataImport(ctx, first.ID, ""); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	second, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: site, Source: "fake", Kind: sourceid.KindOAuth})
	if err != nil {
		t.Fatalf("a new import after a cancel must be allowed: %v", err)
	}
	if _, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: site, Source: "fake", Kind: sourceid.KindOAuth}); !errors.Is(err, database.ErrDataImportExists) {
		t.Fatalf("the new import is live, so a third must be refused, got %v", err)
	}
	got, err := f.db.GetSiteDataImport(ctx, site)
	if err != nil || got == nil || got.ID != second.ID {
		t.Fatalf("GetSiteDataImport must return the live import %s, got %+v err=%v", second.ID, got, err)
	}
	if got.ExpiresAt == nil || time.Until(*got.ExpiresAt) < 50*time.Minute {
		t.Fatalf("a connect must expire about an hour out, got %v", got.ExpiresAt)
	}
}

// The apply is idempotent on replay in both senses the worker relies on after a crash.
func TestDataImportApplyIsIdempotentOnReplay(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "daily", "pages")

	page := database.DataImportStepResult{ImportID: imp.ID, Step: 0, Offset: 0, Returned: 3,
		Report: "daily", Flags: map[string]bool{"sampled": true}, Rows: sampleRows("2025-01-02")}
	cur, err := f.db.ApplyDataImportStep(ctx, page)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if cur != (database.DataImportCursor{Step: 0, Offset: 3}) {
		t.Fatalf("cursor after the first page = %+v, want {0 3}", cur)
	}
	before := importedCounts(t, f.db, imp.ID)

	// 1. The same page at the same cursor (a replay after a crash that DID commit) is refused
	//    and writes nothing.
	if _, err := f.db.ApplyDataImportStep(ctx, page); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a replayed page must be refused with ErrDataImportStale, got %v", err)
	}
	if got := importedCounts(t, f.db, imp.ID); !reflect.DeepEqual(got, before) {
		t.Fatalf("a refused replay changed the rows: before %v after %v", before, got)
	}

	// 2. The same rows arriving again under the NEW cursor (an overlapping page) are upserts:
	//    no new rows, and the values are replaced, never added to.
	page.Offset, page.Exhausted, page.Flags = 3, true, map[string]bool{"sampled": false, "other_row": true}
	cur, err = f.db.ApplyDataImportStep(ctx, page)
	if err != nil {
		t.Fatalf("apply overlapping page: %v", err)
	}
	if cur != (database.DataImportCursor{Step: 1, Offset: 0}) {
		t.Fatalf("cursor after the exhausting page = %+v, want {1 0}", cur)
	}
	if got := importedCounts(t, f.db, imp.ID); !reflect.DeepEqual(got, before) {
		t.Fatalf("an overlapping page added rows: before %v after %v", before, got)
	}
	var visitors int
	if err := f.db.DB().QueryRow(`SELECT visitors FROM imported_daily WHERE import_id = $1`, imp.ID).Scan(&visitors); err != nil || visitors != 10 {
		t.Fatalf("visitors after a replayed upsert = %d (err %v), want 10, not 20", visitors, err)
	}

	// Flags are sticky: a later page saying sampled=false cannot clear the earlier true.
	got := mustGetImport(t, f.db, imp.ID)
	var flags map[string]map[string]bool
	if err := json.Unmarshal(got.Flags, &flags); err != nil {
		t.Fatalf("decode flags: %v", err)
	}
	if !flags["daily"]["sampled"] || !flags["daily"]["other_row"] {
		t.Fatalf("flags = %v, want daily.sampled and daily.other_row both recorded", flags)
	}
	if got.Status != database.DataImportRunning || got.StartedAt == nil {
		t.Fatalf("an applied page must mark the import running with started_at, got %s %v", got.Status, got.StartedAt)
	}
}

// 🔴 THE EXACT REGRESSION the review found: a step advance that forgets to reset the offset leaves
// the next step starting 100,000 rows in, so it looks finished before it fetched anything.
func TestDataImportCursorOffsetResetsOnStepAdvance(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "daily", "pages")

	cur, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 100000, Report: "daily"})
	if err != nil || cur != (database.DataImportCursor{Step: 0, Offset: 100000}) {
		t.Fatalf("first page: cursor %+v err %v, want {0 100000}", cur, err)
	}
	cur, err = f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Step: 0, Offset: 100000,
		Returned: 7, Exhausted: true, Report: "daily"})
	if err != nil {
		t.Fatalf("exhausting page: %v", err)
	}
	if cur != (database.DataImportCursor{Step: 1, Offset: 0}) {
		t.Fatalf("advancing a step must reset the offset: cursor %+v, want {1 0}", cur)
	}
	got := mustGetImport(t, f.db, imp.ID)
	if got.CursorStep != 1 || got.CursorOffset != 0 {
		t.Fatalf("stored cursor = (%d, %d), want (1, 0)", got.CursorStep, got.CursorOffset)
	}
}

// A sampled chunk is replaced by its weeks: the plan, steps_total and the offset reset move
// together, and a split that lost a race changes nothing.
func TestDataImportSplitReplacesThePlanInOneTransaction(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "A", "B", "C")

	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 5, Exhausted: true, Report: "A"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Step: 1, Returned: 300, Report: "B"}); err != nil {
		t.Fatal(err)
	}
	weeks := []json.RawMessage{step("B1", "2025-01-01", "2025-01-10"), step("B2", "2025-01-11", "2025-01-20"), step("B3", "2025-01-21", "2025-01-31")}
	// A replacement reaching outside the replaced step, or out of order, is refused and changes nothing.
	for _, bad := range [][]json.RawMessage{
		{step("B1", "2024-12-31", "2025-01-10")},
		{step("B2", "2025-01-11", "2025-01-20"), step("B1", "2025-01-01", "2025-01-10")},
		{json.RawMessage(`{"report":"B1"}`)},
	} {
		if _, err := f.db.SplitDataImportStep(ctx, imp.ID, 1, 300, bad); err == nil || errors.Is(err, database.ErrDataImportStale) {
			t.Fatalf("a split with replacements %s must be refused as invalid, got %v", bad, err)
		}
	}
	total, err := f.db.SplitDataImportStep(ctx, imp.ID, 1, 300, weeks)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	got := mustGetImport(t, f.db, imp.ID)
	var reports []string
	for _, raw := range got.Plan {
		var s struct{ Report string }
		_ = json.Unmarshal(raw, &s)
		reports = append(reports, s.Report)
	}
	if want := []string{"A", "B1", "B2", "B3", "C"}; !reflect.DeepEqual(reports, want) || total != 5 ||
		got.StepsTotal == nil || *got.StepsTotal != 5 {
		t.Fatalf("plan = %v (total %d, steps_total %v), want %v and 5", reports, total, got.StepsTotal, want)
	}
	if got.CursorStep != 1 || got.CursorOffset != 0 {
		t.Fatalf("a split must restart the cursor at the first replacement: (%d, %d), want (1, 0)", got.CursorStep, got.CursorOffset)
	}

	// The same split again: the cursor is no longer at (1, 300), so nothing changes.
	if _, err := f.db.SplitDataImportStep(ctx, imp.ID, 1, 300, weeks); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a split at a stale cursor must be refused, got %v", err)
	}
	if again := mustGetImport(t, f.db, imp.ID); len(again.Plan) != 5 || *again.StepsTotal != 5 {
		t.Fatalf("a refused split changed the plan: %d steps, steps_total %d", len(again.Plan), *again.StepsTotal)
	}
}

// The fairness rule is new code (design §3.3): at most N across the estate, ONE per organization
// and it is that organization's head, oldest next_attempt_at first.
func TestDataImportFairnessSelection(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgA := &importFixture{db: db, org: dbtesting.SeedOrg(t, db)}
	for i := 0; i < 3; i++ {
		orgA.sites = append(orgA.sites, dbtesting.SeedSite(t, db, orgA.org))
	}
	others := make([]*importFixture, 4)
	for i := range others {
		others[i] = newImportFixture(t, 1)
	}

	a1 := orgA.pending(t, orgA.sites[0].ID, nil, "daily") // started first: the org's head
	a2 := orgA.pending(t, orgA.sites[1].ID, nil, "daily") // queued behind a1, though OLDER due
	a3 := orgA.pending(t, orgA.sites[2].ID, nil, "daily")
	b := others[0].pending(t, others[0].sites[0].ID, nil, "daily")
	c := others[1].pending(t, others[1].sites[0].ID, nil, "daily")
	d := others[2].pending(t, others[2].sites[0].ID, nil, "daily")
	e := others[3].pending(t, others[3].sites[0].ID, nil, "daily")

	// * Year-2000 due times put these ahead of anything else in a shared test database.
	set := func(id, status, due string) {
		t.Helper()
		if _, err := db.DB().Exec(`UPDATE data_imports SET status = $2, next_attempt_at = $3::timestamptz WHERE id = $1`, id, status, due); err != nil {
			t.Fatal(err)
		}
	}
	set(a1.ID, "running", "2000-01-01 00:00:05Z")
	set(a2.ID, "pending", "2000-01-01 00:00:01Z")
	set(a3.ID, "pending", "2000-01-01 00:00:00Z")
	set(b.ID, "pending", "2000-01-01 00:00:02Z")
	set(c.ID, "waiting", "2000-01-01 00:00:03Z")
	set(d.ID, "pending", "2000-01-01 00:00:04Z")
	set(e.ID, "pending", "2999-01-01 00:00:00Z") // not due

	mine := map[string]string{a1.ID: "a1", a2.ID: "a2", a3.ID: "a3", b.ID: "b", c.ID: "c", d.ID: "d", e.ID: "e"}
	due := func(limit int) []string {
		t.Helper()
		got, err := db.ListDueDataImports(ctx, limit)
		if err != nil {
			t.Fatalf("list due: %v", err)
		}
		var out []string
		for _, imp := range got {
			if name, ok := mine[imp.ID]; ok {
				out = append(out, name)
			}
		}
		return out
	}

	if got, want := due(100), []string{"b", "c", "d", "a1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("due = %v, want %v (one per org, the started head, oldest first)", got, want)
	}
	if got, want := due(3), []string{"b", "c", "d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("due(3) = %v, want %v (the estate-wide cap)", got, want)
	}

	// The head pausing on a quota does not let the org's queue jump it.
	set(a1.ID, "waiting", "2999-01-01 00:00:00Z")
	if got, want := due(100), []string{"b", "c", "d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("with the head waiting, due = %v, want %v — a2/a3 queue behind a1", got, want)
	}

	// A soft-deleted site's import is not stepped.
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, others[0].sites[0].ID); err != nil {
		t.Fatal(err)
	}
	if got, want := due(100), []string{"c", "d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("with b's site soft-deleted, due = %v, want %v", got, want)
	}
}

// Cancel is how an import is deleted: one transaction hides it everywhere and forgets the
// credential (queueing it for revocation); the rows then go in batches, and the row stays.
func TestDataImportCancelHidesAtOnceAndBatchDeleteRemovesRows(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	site := f.sites[0].ID
	imp := f.pending(t, site, nil, "daily")

	rows := database.ImportedRows{}
	for d := 1; d <= 7; d++ {
		r := sampleRows(fmt.Sprintf("2025-01-%02d", d))
		rows.Daily = append(rows.Daily, r.Daily...)
		rows.Acquisition = append(rows.Acquisition, r.Acquisition...)
		rows.Dimensions = append(rows.Dimensions, r.Dimensions...)
	}
	rows.Monthly = sampleRows("2025-01-01").Monthly
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 7, Exhausted: true, Report: "daily", Rows: rows}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := importThrough(t, f.db, site); got == nil || *got != "2025-01-31" {
		t.Fatalf("completion must set import_through = range_end 2025-01-31, got %v", got)
	}
	if c := mustGetImport(t, f.db, imp.ID); c.Status != database.DataImportCompleted || c.EncryptedCredential != nil {
		t.Fatalf("completed import: status %s, credential kept=%v", c.Status, c.EncryptedCredential != nil)
	}
	want := map[string]int{"imported_daily": 7, "imported_monthly": 1, "imported_acquisition": 7, "imported_dimensions": 14}
	if got := importedCounts(t, f.db, imp.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}

	if q := queued(t, f.db, imp.ID); len(q) != 1 || q[0] != "sealed-"+site {
		t.Fatalf("completion must queue the credential it forgot, queued %v", q)
	}
	// Re-arm a credential so the cancel has one to forget (a completed import holds none).
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET encrypted_credential = 'live' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	done, err := f.db.CancelDataImport(ctx, imp.ID, "")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if done.SiteID != site || done.OrganizationID == nil || *done.OrganizationID != f.org {
		t.Fatalf("cancel must name the site and organization it took the import from: %+v", done)
	}
	if q := queued(t, f.db, imp.ID); len(q) != 2 || q[1] != "live" {
		t.Fatalf("the cancel must queue the credential it forgot, queued %v", q)
	}
	c := mustGetImport(t, f.db, imp.ID)
	if c.Status != database.DataImportCancelled || c.EncryptedCredential != nil || c.SourceAccountLabel != nil {
		t.Fatalf("cancelled import: status %s, credential kept=%v, label kept=%v", c.Status, c.EncryptedCredential != nil, c.SourceAccountLabel != nil)
	}
	if got := importThrough(t, f.db, site); got != nil {
		t.Fatalf("cancel must clear import_through in the same transaction, got %v", *got)
	}
	if _, err := f.db.CancelDataImport(ctx, imp.ID, ""); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("cancelling twice must be ErrDataImportStale, got %v", err)
	}
	if q := queued(t, f.db, imp.ID); len(q) != 2 {
		t.Fatalf("a cancel that lost its race must queue nothing, queued %v", q)
	}

	// Batches of 3 force the loop to run several statements per table.
	n, err := f.db.DeleteCancelledDataImportRows(ctx, 3)
	if err != nil {
		t.Fatalf("batched delete: %v", err)
	}
	if n < 29 {
		t.Fatalf("batched delete removed %d rows, want at least this import's 29", n)
	}
	if got := importedCounts(t, f.db, imp.ID); !reflect.DeepEqual(got, map[string]int{"imported_daily": 0, "imported_monthly": 0, "imported_acquisition": 0, "imported_dimensions": 0}) {
		t.Fatalf("rows left after the batched delete: %v", got)
	}
	purged := mustGetImport(t, f.db, imp.ID)
	if purged.Status != database.DataImportCancelled {
		t.Fatal("the data_imports row must survive the batched delete as the record of the cancel")
	}
	// A drained cancel is stamped, so no later tick lists it again.
	var stamped bool
	if err := f.db.DB().QueryRow(`SELECT rows_purged_at IS NOT NULL FROM data_imports WHERE id = $1`, imp.ID).Scan(&stamped); err != nil || !stamped {
		t.Fatalf("a cancel whose rows are all gone must be stamped rows_purged_at (stamped=%v, err=%v)", stamped, err)
	}
}

// 🔴 Erasure removes the PERSON and keeps the organization's history. SeverDataImportConnector is
// the deliberate opposite of DeleteGSCConnectionsByConnector: deleting the import row would
// cascade every imported row away.
func TestDataImportSeverConnectorKeepsEveryImportedRow(t *testing.T) {
	f := newImportFixture(t, 3)
	ctx := context.Background()
	erased, other := uuid.NewString(), uuid.NewString()

	live := f.connect(t, f.sites[0].ID, &erased)
	if err := f.db.StoreDataImportPlan(ctx, live.ID, monthMajor("daily", "pages")); err != nil {
		t.Fatal(err)
	}
	// January's two reports done, February's not started.
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: live.ID, Returned: 1, Exhausted: true,
		Report: "daily", Rows: sampleRows("2025-01-05")}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: live.ID, Step: 1, Returned: 1, Exhausted: true,
		Report: "pages"}); err != nil {
		t.Fatal(err)
	}
	done := f.pending(t, f.sites[1].ID, &erased, "daily")
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: done.ID, Returned: 1, Exhausted: true,
		Report: "daily", Rows: sampleRows("2025-01-09")}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.CompleteDataImport(ctx, done.ID); err != nil {
		t.Fatal(err)
	}
	untouched := f.pending(t, f.sites[2].ID, &other, "daily")

	liveRows, doneRows := importedCounts(t, f.db, live.ID), importedCounts(t, f.db, done.ID)

	n, failed, err := f.db.SeverDataImportConnector(ctx, erased)
	if err != nil || n != 2 {
		t.Fatalf("sever = %d, %v; want 2 imports", n, err)
	}
	// * M13: only the import THIS call failed is named for the connector_erased notification — not
	// * the completed one it merely detached the person from.
	if !reflect.DeepEqual(failed, []string{live.ID}) {
		t.Fatalf("sever named %v as failed by it, want exactly the live import %s", failed, live.ID)
	}
	if got := importedCounts(t, f.db, live.ID); !reflect.DeepEqual(got, liveRows) {
		t.Fatalf("erasure deleted imported rows of the live import: before %v after %v", liveRows, got)
	}
	if got := importedCounts(t, f.db, done.ID); !reflect.DeepEqual(got, doneRows) {
		t.Fatalf("erasure deleted imported rows of the completed import: before %v after %v", doneRows, got)
	}

	l := mustGetImport(t, f.db, live.ID)
	if l.Status != database.DataImportFailed || l.ErrorCode == nil || *l.ErrorCode != "connector_erased" {
		t.Fatalf("a live import must fail connector_erased, got %s %v", l.Status, l.ErrorCode)
	}
	if l.ConnectedByUserID != nil || l.SourceAccountLabel != nil || l.EncryptedCredential != nil {
		t.Fatalf("the person must be gone: user=%v label=%v credential kept=%v", l.ConnectedByUserID, l.SourceAccountLabel, l.EncryptedCredential != nil)
	}
	if got := importThrough(t, f.db, f.sites[0].ID); got == nil || *got != "2025-01-31" {
		t.Fatalf("the failed import's rows must stay visible through the last whole month, import_through = %v", got)
	}
	if q := queued(t, f.db, live.ID); len(q) != 1 || q[0] != "sealed-"+f.sites[0].ID {
		t.Fatalf("severing a live import must queue its credential for revocation, queued %v", q)
	}
	dn := mustGetImport(t, f.db, done.ID)
	if dn.Status != database.DataImportCompleted || dn.ConnectedByUserID != nil || dn.SourceAccountLabel != nil {
		t.Fatalf("a completed import keeps its status and loses the person: %s user=%v label=%v", dn.Status, dn.ConnectedByUserID, dn.SourceAccountLabel)
	}
	if got := importThrough(t, f.db, f.sites[1].ID); got == nil || *got != "2025-01-31" {
		t.Fatalf("a completed import's import_through must not move, got %v", got)
	}
	u := mustGetImport(t, f.db, untouched.ID)
	if u.Status != database.DataImportPending || u.ConnectedByUserID == nil || *u.ConnectedByUserID != other || u.EncryptedCredential == nil {
		t.Fatalf("another user's import must be untouched: %+v", u)
	}

	if n, failed, err := f.db.SeverDataImportConnector(ctx, erased); err != nil || n != 0 || len(failed) != 0 {
		t.Fatalf("a repeat erase must be a no-op and name no import, got %d, %v, %v", n, failed, err)
	}
}

// The plan store asserts the no-overlap invariant on the SOURCE's calendar, and refuses a connect
// whose window has lapsed (the sweep is about to revoke its credential).
func TestDataImportStorePlanGuards(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	imp := f.connect(t, f.sites[0].ID, nil)

	// 01:00Z on 10 March is still 9 March in New York: the range may end on the 8th, not the 9th.
	native := time.Date(2026, 3, 10, 1, 0, 0, 0, time.UTC)
	p := planOf("daily")
	p.SourceTimezone, p.NativeStartAt, p.RangeStart, p.RangeEnd = "America/New_York", &native, "2026-01-01", "2026-03-09"
	p.Steps = []json.RawMessage{step("daily", "2026-01-01", "2026-03-09")}
	if err := f.db.StoreDataImportPlan(ctx, imp.ID, p); !errors.Is(err, database.ErrDataImportNativeOverlap) {
		t.Fatalf("a range reaching the first native day must be refused, got %v", err)
	}
	p.RangeEnd = "2026-03-08"
	p.Steps = []json.RawMessage{step("daily", "2026-01-01", "2026-03-08")}
	if err := f.db.StoreDataImportPlan(ctx, imp.ID, p); err != nil {
		t.Fatalf("a range ending the day before must be accepted: %v", err)
	}
	if got := mustGetImport(t, f.db, imp.ID); got.Status != database.DataImportPending || got.ExpiresAt != nil ||
		got.NativeStartAt == nil || !got.NativeStartAt.Equal(native) {
		t.Fatalf("stored plan: status %s expires %v native %v", got.Status, got.ExpiresAt, got.NativeStartAt)
	}
	if err := f.db.StoreDataImportPlan(ctx, imp.ID, p); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a plan can be stored once, got %v", err)
	}

	lapsed := f.connect(t, f.sites[1].ID, nil)
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() - interval '1 second' WHERE id = $1`, lapsed.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.StoreDataImportPlan(ctx, lapsed.ID, planOf("daily")); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("an expired connect must not be confirmed, got %v", err)
	}
}

// Expiry re-checks under the row lock, so only a lapsed connect is cancelled, and the credential
// it forgot is queued for revocation.
func TestDataImportExpireOnlyCancelsALapsedConnect(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	fresh := f.connect(t, f.sites[0].ID, nil)
	lapsed := f.connect(t, f.sites[1].ID, nil)
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() - interval '1 minute' WHERE id = $1`, lapsed.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.ExpireDataImport(ctx, fresh.ID); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a connect inside its window must not expire, got %v", err)
	}
	listed, err := f.db.ListExpiredAwaitingDataImports(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, imp := range listed {
		found = found || imp.ID == lapsed.ID
		if imp.ID == fresh.ID {
			t.Fatal("a fresh connect was listed as expired")
		}
	}
	if !found {
		t.Fatal("the lapsed connect was not listed as expired")
	}
	if _, err := f.db.ExpireDataImport(ctx, lapsed.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if q := queued(t, f.db, lapsed.ID); len(q) != 1 || q[0] != "sealed-"+f.sites[1].ID {
		t.Fatalf("expiry must queue the credential it forgot, queued %v", q)
	}
	if q := queued(t, f.db, fresh.ID); len(q) != 0 {
		t.Fatalf("a refused expiry queued %v", q)
	}
	got := mustGetImport(t, f.db, lapsed.ID)
	if got.Status != database.DataImportCancelled || got.ErrorCode == nil || *got.ErrorCode != "expired" || got.EncryptedCredential != nil {
		t.Fatalf("expired connect: status %s code %v credential kept=%v", got.Status, got.ErrorCode, got.EncryptedCredential != nil)
	}
}

// A failure keeps the rows and the cursor, forgets the credential (queueing it), and makes the
// rows visible as a partial import through the last day it FULLY imported.
//
// 🔴 THE REVIEW'S DATA-SAFETY FINDING. import_through used to be max(imported_daily.date), which
// claims a day as soon as its DAILY report landed, even while the same chunk's other reports had
// not run: February here has totals for ten days and no pages at all, and the old bound showed it
// as trustworthy history through 10 February. The bound is now the day before the earliest step
// still ahead of the cursor.
func TestDataImportFailKeepsRowsAndCursor(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	apply := func(id string, stepIdx int, offset int64, exhausted bool, report string, days ...string) {
		t.Helper()
		var rows database.ImportedRows
		for _, d := range days {
			rows.Daily = append(rows.Daily, sampleRows(d).Daily...)
		}
		if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: id, Step: stepIdx, Offset: offset,
			Returned: int64(max(len(days), 1)), Exhausted: exhausted, Report: report, Rows: rows}); err != nil {
			t.Fatal(err)
		}
	}
	pendingMonthMajor := func(siteID string) *database.DataImport {
		t.Helper()
		imp := f.connect(t, siteID, nil)
		if err := f.db.StoreDataImportPlan(ctx, imp.ID, monthMajor("daily", "pages")); err != nil {
			t.Fatal(err)
		}
		return imp
	}

	// January complete (daily, pages); February's daily report ten days in, its pages not begun.
	imp := pendingMonthMajor(f.sites[0].ID)
	apply(imp.ID, 0, 0, true, "daily", "2025-01-03", "2025-01-04")
	apply(imp.ID, 1, 0, true, "pages")
	var feb []string
	for d := 1; d <= 10; d++ {
		feb = append(feb, fmt.Sprintf("2025-02-%02d", d))
	}
	apply(imp.ID, 2, 0, false, "daily", feb...)
	n, err := f.db.RecordDataImportRetry(ctx, imp.ID, 10*time.Second)
	if err != nil || n != 1 {
		t.Fatalf("retry count = %d, %v; want 1", n, err)
	}
	if err := f.db.FailDataImport(ctx, imp.ID, "source_unavailable"); err != nil {
		t.Fatal(err)
	}
	got := mustGetImport(t, f.db, imp.ID)
	if got.Status != database.DataImportFailed || got.CursorStep != 2 || got.CursorOffset != 10 || got.EncryptedCredential != nil {
		t.Fatalf("failed import: status %s cursor (%d, %d) credential kept=%v", got.Status, got.CursorStep, got.CursorOffset, got.EncryptedCredential != nil)
	}
	if q := queued(t, f.db, imp.ID); len(q) != 1 {
		t.Fatalf("a failure must queue its credential for revocation, queued %v", q)
	}
	if c := importedCounts(t, f.db, imp.ID); c["imported_daily"] != 12 {
		t.Fatalf("a failure must keep its rows, got %v", c)
	}
	if through := importThrough(t, f.db, f.sites[0].ID); through == nil || *through != "2025-01-31" {
		t.Fatalf("import_through after a failure = %v, want 2025-01-31: January is whole, February is not, "+
			"whatever its daily rows say", through)
	}
	if _, err := f.db.RecordDataImportRetry(ctx, imp.ID, time.Second); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a failed import cannot be retried by the worker, got %v", err)
	}

	// Failing inside the FIRST chunk leaves no whole day at all, so nothing is shown.
	early := pendingMonthMajor(f.sites[1].ID)
	apply(early.ID, 0, 0, true, "daily", "2025-01-03", "2025-01-04")
	if err := f.db.FailDataImport(ctx, early.ID, "source_unavailable"); err != nil {
		t.Fatal(err)
	}
	if through := importThrough(t, f.db, f.sites[1].ID); through != nil {
		t.Fatalf("January's pages never ran, so no day is whole; import_through = %s, want NULL", *through)
	}
}

// The plan contract (dataimport.Plan): every step's window inside the range and the steps in
// calendar order. The bound above is only useful for a plan that honours it, so it is asserted
// where the plan is stored rather than trusted to each adapter.
func TestDataImportStorePlanRefusesStepsOutOfRangeOrOrder(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.connect(t, f.sites[0].ID, nil)

	reportMajor := monthMajor()
	reportMajor.Steps = []json.RawMessage{
		step("daily", "2025-01-01", "2025-01-31"), step("daily", "2025-02-01", "2025-02-28"),
		step("pages", "2025-01-01", "2025-01-31"), step("pages", "2025-02-01", "2025-02-28"),
	}
	outside := planOf("daily")
	outside.Steps = []json.RawMessage{step("daily", "2024-12-01", "2025-01-31")}
	noWindow := planOf("daily")
	noWindow.Steps = []json.RawMessage{json.RawMessage(`{"report":"daily"}`)}
	backwards := planOf("daily")
	backwards.Steps = []json.RawMessage{step("daily", "2025-01-31", "2025-01-01")}
	gap := monthMajor()
	gap.Steps = []json.RawMessage{step("daily", "2025-01-01", "2025-01-30"), step("daily", "2025-02-01", "2025-02-28")}
	short := monthMajor()
	short.Steps = []json.RawMessage{step("daily", "2025-01-01", "2025-01-31"), step("daily", "2025-02-01", "2025-02-27")}

	for name, p := range map[string]database.DataImportPlan{
		"report-major": reportMajor, "outside the range": outside, "no window": noWindow, "an empty window": backwards,
		"a gap": gap, "short of the range end": short,
	} {
		if err := f.db.StoreDataImportPlan(ctx, imp.ID, p); err == nil || errors.Is(err, database.ErrDataImportStale) {
			t.Errorf("%s: the plan must be refused as invalid, got %v", name, err)
		}
	}
	if got := mustGetImport(t, f.db, imp.ID); got.Status != database.DataImportAwaitingProperty {
		t.Fatalf("a refused plan changed the import: %s", got.Status)
	}
	if err := f.db.StoreDataImportPlan(ctx, imp.ID, monthMajor("daily", "pages")); err != nil {
		t.Fatalf("a month-major plan must be accepted: %v", err)
	}
}

// Rows sharing a key inside one page are folded (Postgres refuses to touch one key twice in a
// statement); a nullable count stays NULL if any contributor lacks it.
func TestDataImportApplyFoldsDuplicateKeysInAPage(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "browsers")
	rows := database.ImportedRows{Dimensions: []database.ImportedDimension{
		{Date: "2025-01-01", Dimension: "browser", Value: "Chrome", Visitors: 3, Visits: ptr(4), Pageviews: ptr(5)},
		{Date: "2025-01-01", Dimension: "browser", Value: "Chrome", Visitors: 2, Visits: ptr(1), Pageviews: nil},
	}}
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 2, Exhausted: true, Report: "browsers", Rows: rows}); err != nil {
		t.Fatalf("a page with a repeated key must apply: %v", err)
	}
	var visitors, visits int
	var pageviews *int
	if err := f.db.DB().QueryRow(`SELECT visitors, visits, pageviews FROM imported_dimensions WHERE import_id = $1`, imp.ID).
		Scan(&visitors, &visits, &pageviews); err != nil {
		t.Fatal(err)
	}
	if visitors != 5 || visits != 5 || pageviews != nil {
		t.Fatalf("folded row = (%d, %d, %v), want (5, 5, NULL)", visitors, visits, pageviews)
	}

	bad := database.ImportedRows{Dimensions: []database.ImportedDimension{{Date: "2025-01-01", Dimension: "timezone", Value: "x", Visitors: 1}}}
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Step: 1, Returned: 1, Exhausted: true, Rows: bad}); err == nil {
		t.Fatal("a dimension outside the importable set must be refused")
	}
}

// 🔑 A credential cannot be forgotten without being queued for revocation (migration 195's
// triggers). This pins the trigger semantics every path relies on: forgetting (a value → NULL)
// and deleting a row that holds one both queue exactly the value the row held; a rotation (a
// value → another) and a row with no credential queue nothing.
func TestDataImportEveryForgottenCredentialIsQueued(t *testing.T) {
	ctx := context.Background()

	t.Run("a rotation is not queued; the credential forgotten later is the rotated one", func(t *testing.T) {
		f := newImportFixture(t, 1)
		imp := f.pending(t, f.sites[0].ID, nil, "daily")
		if err := f.db.UpdateDataImportCredential(ctx, imp.ID, []byte("rotated")); err != nil {
			t.Fatal(err)
		}
		if q := queued(t, f.db, imp.ID); len(q) != 0 {
			t.Fatalf("a rotation must not queue the old value (for Google it would revoke the live grant), queued %v", q)
		}
		if err := f.db.FailDataImport(ctx, imp.ID, "source_unavailable"); err != nil {
			t.Fatal(err)
		}
		if q := queued(t, f.db, imp.ID); len(q) != 1 || q[0] != "rotated" {
			t.Fatalf("queued %v, want exactly the rotated credential the row held", q)
		}
	})

	t.Run("a hard delete of the site queues what its import held", func(t *testing.T) {
		f := newImportFixture(t, 2)
		held := f.pending(t, f.sites[0].ID, nil, "daily")
		empty, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.sites[1].ID, Source: "fake", Kind: sourceid.KindOAuth})
		if err != nil {
			t.Fatal(err)
		}
		if empty.EncryptedCredential != nil {
			t.Fatalf("a connect with no credential must store NULL, got %d bytes (an empty value would be queued)", len(empty.EncryptedCredential))
		}
		if _, err := f.db.DB().Exec(`UPDATE data_imports SET encrypted_credential = ''::bytea WHERE id = $1`, empty.ID); err == nil {
			t.Fatal("the schema must refuse an empty credential")
		}
		if _, err := f.db.DB().Exec(`DELETE FROM sites WHERE id = ANY($1::uuid[])`, pq.Array([]string{f.sites[0].ID, f.sites[1].ID})); err != nil {
			t.Fatal(err)
		}
		if q := queued(t, f.db, held.ID); len(q) != 1 || q[0] != "sealed-"+f.sites[0].ID {
			t.Fatalf("the cascade must queue the credential it deleted, queued %v", q)
		}
		if q := queued(t, f.db, empty.ID); len(q) != 0 {
			t.Fatalf("a row with no credential queued %v", q)
		}
	})

	t.Run("an organization's delete queues every site's import", func(t *testing.T) {
		f := newImportFixture(t, 2)
		a := f.pending(t, f.sites[0].ID, nil, "daily")
		b := f.connect(t, f.sites[1].ID, nil)
		if _, err := f.db.DeleteSitesByOrganizationID(ctx, f.org); err != nil {
			t.Fatal(err)
		}
		if qa, qb := queued(t, f.db, a.ID), queued(t, f.db, b.ID); len(qa) != 1 || len(qb) != 1 {
			t.Fatalf("queued %v and %v, want one each", qa, qb)
		}
	})
}

// A soft delete keeps the rows, so it forgets the credential in its own transaction: queued for
// revocation, the live import failed reconnect_required, and a restore shows exactly that.
func TestDataImportSoftDeleteReleasesTheCredential(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "daily")
	bystander := f.pending(t, f.sites[1].ID, nil, "daily")

	if err := f.db.SoftDeleteSite(ctx, f.sites[0].ID); err != nil {
		t.Fatal(err)
	}
	got := mustGetImport(t, f.db, imp.ID)
	if got.Status != database.DataImportFailed || got.ErrorCode == nil || *got.ErrorCode != database.DataImportErrReconnectRequired ||
		got.EncryptedCredential != nil {
		t.Fatalf("after a soft delete: status %s code %v credential kept=%v", got.Status, got.ErrorCode, got.EncryptedCredential != nil)
	}
	if q := queued(t, f.db, imp.ID); len(q) != 1 || q[0] != "sealed-"+f.sites[0].ID {
		t.Fatalf("the soft delete must queue the credential it forgot, queued %v", q)
	}
	if b := mustGetImport(t, f.db, bystander.ID); b.Status != database.DataImportPending || b.EncryptedCredential == nil {
		t.Fatalf("another site's import was touched: %s", b.Status)
	}
	if err := f.db.RestoreSite(ctx, f.sites[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := mustGetImport(t, f.db, imp.ID); got.Status != database.DataImportFailed {
		t.Fatalf("a restored site's import must still say what happened to it, status %s", got.Status)
	}
	if err := f.db.SoftDeleteSite(ctx, f.sites[0].ID); err != nil {
		t.Fatal(err)
	}
	if q := queued(t, f.db, imp.ID); len(q) != 1 {
		t.Fatalf("a second soft delete had nothing left to queue, queued %v", q)
	}
}

// 🔴 THE REVIEW'S TOCTOU FINDING. The delete paths used to LIST the credential, revoke it, then
// NULL whatever the row held by then — so a credential rotated in between was forgotten and never
// revoked. Now the statement that forgets it is the statement that queues it: a rotation still in
// flight holds the row, the release waits for it, and what gets queued is the rotated value.
func TestDataImportARotationInFlightIsQueuedNotLost(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.pending(t, f.sites[0].ID, nil, "daily")

	rotation, err := f.db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rotation.Rollback() }()
	if _, err := rotation.Exec(`UPDATE data_imports SET encrypted_credential = 'rotated-in-flight' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- f.db.SoftDeleteSite(ctx, f.sites[0].ID) }()

	// * The release must be WAITING on the rotation's row lock before the rotation commits, or
	// * this proves nothing about the race.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := f.db.DB().QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '%site_id = ANY($1::uuid[]) AND encrypted_credential IS NOT NULL%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the soft delete never waited on the rotation's row lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := rotation.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	if q := queued(t, f.db, imp.ID); len(q) != 1 || q[0] != "rotated-in-flight" {
		t.Fatalf("queued %v, want exactly the credential rotated while the delete waited", q)
	}
}

// The queue's claim is a lease: a claimed row is invisible to the next claim until it is settled
// or its lease runs out, only the named sources are claimed, and a retry counts and reschedules.
func TestDataImportRevocationQueueClaimsUnderALease(t *testing.T) {
	f := newImportFixture(t, 0)
	ctx := context.Background()
	src, other := "q-"+uuid.NewString()[:8], "q-"+uuid.NewString()[:8]
	insert := func(source string) string {
		t.Helper()
		var id string
		if err := f.db.DB().QueryRow(`INSERT INTO data_import_revocations (import_id, source, encrypted_credential)
			VALUES (gen_random_uuid(), $1, 'x') RETURNING id`, source).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE id = $1`, id) })
		return id
	}
	a, b, c := insert(src), insert(src), insert(other)

	first, err := f.db.ClaimDataImportRevocations(ctx, []string{src}, 1, time.Minute)
	if err != nil || len(first) != 1 {
		t.Fatalf("claim = %v, %v; want one", first, err)
	}
	second, err := f.db.ClaimDataImportRevocations(ctx, []string{src}, 10, time.Minute)
	if err != nil || len(second) != 1 || second[0].ID == first[0].ID {
		t.Fatalf("the second claim = %v, %v; want only the row the first did not lease", second, err)
	}
	if third, _ := f.db.ClaimDataImportRevocations(ctx, []string{src}, 10, time.Minute); len(third) != 0 {
		t.Fatalf("leased rows were claimed again: %v", third)
	}
	for _, id := range []string{a, b} {
		if id != first[0].ID && id != second[0].ID {
			t.Fatalf("row %s was never claimed", id)
		}
	}

	if err := f.db.RetryDataImportRevocation(ctx, first[0].ID, 0); err != nil {
		t.Fatal(err)
	}
	again, err := f.db.ClaimDataImportRevocations(ctx, []string{src}, 10, time.Minute)
	if err != nil || len(again) != 1 || again[0].ID != first[0].ID || again[0].Attempts != 1 {
		t.Fatalf("after a retry: %v, %v; want the retried row with attempts 1", again, err)
	}
	if err := f.db.DeleteDataImportRevocation(ctx, first[0].ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM data_import_revocations WHERE id = ANY($1::uuid[])`,
		pq.Array([]string{a, b, c})).Scan(&left); err != nil || left != 2 {
		t.Fatalf("rows left = %d (%v), want 2", left, err)
	}
	if got, _ := f.db.ClaimDataImportRevocations(ctx, nil, 10, time.Minute); len(got) != 0 {
		t.Fatalf("a claim naming no source claimed %v", got)
	}
}

// 🔑 THE REVIEW'S ALERTING FINDING. The stuck rule counted progress estate-wide, so one import
// that kept applying pages hid a sibling that had stopped. The health read now counts stalled
// imports ONE BY ONE from progressed_at, and queued revocations nobody drains.
func TestDataImportHealthCountsEachStalledImport(t *testing.T) {
	f := newImportFixture(t, 4)
	ctx := context.Background()
	before, err := f.db.GetDataImportHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	age := func(id string) {
		t.Helper()
		if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - interval '7 hours' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}

	healthy := f.pending(t, f.sites[0].ID, nil, "daily", "pages")
	stuck := f.pending(t, f.sites[1].ID, nil, "daily")
	waiting := f.pending(t, f.sites[2].ID, nil, "daily")
	done := f.pending(t, f.sites[3].ID, nil, "daily")
	age(healthy.ID)
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: healthy.ID, Returned: 1, Exhausted: true, Report: "daily"}); err != nil {
		t.Fatal(err)
	}
	age(stuck.ID)
	if err := f.db.MarkDataImportWaiting(ctx, waiting.ID, time.Now().Add(20*time.Hour), "quota_waiting"); err != nil {
		t.Fatal(err)
	}
	age(waiting.ID)
	if err := f.db.FailDataImport(ctx, done.ID, "source_unavailable"); err != nil {
		t.Fatal(err)
	}
	age(done.ID)

	var overdue, recent string
	for due, id := range map[string]*string{"20 minutes": &overdue, "5 minutes": &recent} {
		if err := f.db.DB().QueryRow(`INSERT INTO data_import_revocations (import_id, source, encrypted_credential, next_attempt_at)
			VALUES (gen_random_uuid(), 'fake', 'x', now() - $1::interval) RETURNING id`, due).Scan(id); err != nil {
			t.Fatal(err)
		}
		rid := *id
		t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE id = $1`, rid) })
	}

	after, err := f.db.GetDataImportHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Stalled - before.Stalled; got != 2 {
		t.Fatalf("stalled moved by %d, want 2 (the stuck one and the one waiting 7 h; not the one that just "+
			"progressed, not the finished one)", got)
	}
	if got := after.Active - before.Active; got != 3 {
		t.Fatalf("active moved by %d, want 3", got)
	}
	if got := after.RevocationsOverdue - before.RevocationsOverdue; got != 1 {
		t.Fatalf("overdue revocations moved by %d, want 1 (due 20 minutes, not 5)", got)
	}

	// The stuck one progressing clears it.
	if _, err := f.db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: stuck.ID, Returned: 1, Report: "daily"}); err != nil {
		t.Fatal(err)
	}
	if again, _ := f.db.GetDataImportHealth(ctx); again.Stalled-before.Stalled != 1 {
		t.Fatalf("after the stuck import applied a page, stalled moved by %d, want 1", again.Stalled-before.Stalled)
	}
}

// data_imports keeps every finished row for ever (no retention purge), and the worker reads it on
// every replica every 10 s. These pin that, with years of finished history in the table, the
// planner serves each of those reads from its partial index — a tick costs what is live, not all
// of history. The history is seeded in a transaction that is rolled back.
func TestDataImportWorkerReadsAreServedByPartialIndexes(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	tag := uuid.NewString()[:8]
	for _, stmt := range []string{
		`CREATE TEMP TABLE history_sites ON COMMIT DROP AS SELECT gen_random_uuid() AS id, g FROM generate_series(1, 5000) g`,
		`INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		 SELECT id, gen_random_uuid(), NULL, 'h-` + tag + `-' || g || '.example.com', 'History', 'h-` + tag + `-' || g FROM history_sites`,
		// * One finished import per site (the one-per-site index allows one non-cancelled), and a
		// * purged cancel beside each, as years of use would leave them.
		`INSERT INTO data_imports (site_id, source, kind, status, finished_at)
		 SELECT id, 'history', CASE WHEN g % 3 = 0 THEN 'upload_aggregate' ELSE 'oauth' END,
		        CASE WHEN g % 2 = 0 THEN 'completed' ELSE 'failed' END, now() FROM history_sites`,
		`INSERT INTO data_imports (site_id, source, kind, status, finished_at, rows_purged_at)
		 SELECT id, 'history', 'oauth', 'cancelled', now(), now() FROM history_sites`,
		`INSERT INTO data_import_revocations (import_id, source, encrypted_credential, next_attempt_at)
		 SELECT gen_random_uuid(), 'history', 'x', now() + interval '1 hour' FROM history_sites`,
		`ANALYZE data_imports`,
		`ANALYZE data_import_revocations`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed history: %v\n%s", err, stmt)
		}
	}

	for query, index := range map[string]string{
		// GetDataImportHealth's active count
		`SELECT count(*) FROM data_imports WHERE status IN ('pending', 'running', 'waiting')`: "data_imports_live",
		// ListDueDataImports' head and GetDataImportHealth's stalled count, which exclude uploads
		// (migration 197): the kind filter rides on the live index, which needs no second one
		`SELECT id FROM data_imports WHERE status IN ('pending', 'running', 'waiting')
		   AND kind NOT IN ('upload_aggregate', 'upload_raw')`: "data_imports_live",
		// ListAbandonedUploadDataImports, the abandoned-upload branch of DataImportWorkDue, and
		// GetDataImportHealth's abandon-overdue count (the same predicate, 15 minutes later)
		`SELECT id FROM data_imports WHERE kind IN ('upload_aggregate', 'upload_raw') AND status IN ('pending', 'running')
		   AND COALESCE(progressed_at, created_at) < now() - interval '24 hours'`: "data_imports_live",
		// ListExpiredAwaitingDataImports, GetDataImportHealth's expiry count
		`SELECT id FROM data_imports WHERE status = 'awaiting_property' AND expires_at <= now()`: "data_imports_live",
		// DeleteCancelledDataImportRows' listing
		`SELECT id FROM data_imports WHERE status = 'cancelled' AND rows_purged_at IS NULL ORDER BY finished_at NULLS FIRST, id LIMIT 20`: "data_imports_cancelled_unpurged",
		// the revocation claim and the overdue count
		`SELECT id FROM data_import_revocations WHERE next_attempt_at <= now() ORDER BY next_attempt_at, id LIMIT 10`: "data_import_revocations_due",
	} {
		rows, err := tx.QueryContext(ctx, `EXPLAIN `+query)
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		_ = rows.Close()
		if !strings.Contains(plan.String(), index) {
			t.Errorf("%s\n  is not served by %s over 15,000 finished rows:\n%s", query, index, plan.String())
		}
	}
}

// The worker's idle gate (DataImportWorkDue) must say "work" for each of the five kinds of work a
// tick can do, and "no work" otherwise — or an idle worker takes its lock every ten seconds (the
// INFO-log flood measured on staging, 26-09-2026), or a busy one skips work.
//
// The gate is estate-wide by design, so the "no work" half is asserted only when an independent
// count shows no other test left due rows behind; the "work" half always holds. Revocations use a
// source name no other test uses, because a cascade queues every deleted import's credential.
func TestDataImportWorkDueMirrorsTheWorkQueries(t *testing.T) {
	f := newImportFixture(t, 3)
	ctx := context.Background()
	src := "workdue-" + uuid.NewString()[:8]

	due := func(sources []string, imports bool) bool {
		t.Helper()
		got, err := f.db.DataImportWorkDue(ctx, sources, imports)
		if err != nil {
			t.Fatalf("work due: %v", err)
		}
		return got
	}
	// others counts due rows this test did not create — the precondition for asserting "no work".
	var mine []string
	others := func() int {
		t.Helper()
		var n int
		if err := f.db.DB().QueryRow(`
			SELECT (SELECT count(*) FROM data_imports
			         WHERE status = 'awaiting_property' AND expires_at <= now() AND NOT (id = ANY($1)))
			     + (SELECT count(*) FROM data_imports di JOIN sites s ON s.id = di.site_id
			         WHERE di.status IN ('pending','running','waiting') AND s.deleted_at IS NULL
			           AND di.kind NOT IN ('upload_aggregate','upload_raw')
			           AND di.next_attempt_at <= now() AND NOT (di.id = ANY($1)))
			     + (SELECT count(*) FROM data_imports
			         WHERE status = 'cancelled' AND rows_purged_at IS NULL AND NOT (id = ANY($1)))
			     + (SELECT count(*) FROM data_imports
			         WHERE kind IN ('upload_aggregate','upload_raw') AND status IN ('pending','running')
			           AND COALESCE(progressed_at, created_at) < now() - interval '24 hours' AND NOT (id = ANY($1)))`,
			pq.Array(mine)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	assertIdle := func(sources []string, imports bool, why string) {
		t.Helper()
		if n := others(); n > 0 {
			t.Logf("skipping the idle assertion (%s): %d due rows from other tests share this database", why, n)
			return
		}
		if due(sources, imports) {
			t.Fatalf("work due = true, want false: %s", why)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}

	assertIdle([]string{src}, true, "nothing of ours exists yet")

	// 1. A due revocation of a REGISTERED source is work; of an unregistered one it is not.
	revID := uuid.NewString()
	exec(`INSERT INTO data_import_revocations (id, import_id, source, encrypted_credential) VALUES ($1, $2, $3, 'x')`,
		revID, uuid.NewString(), src)
	t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE id = $1`, revID) })
	if !due([]string{src}, false) {
		t.Fatal("a due revocation of a registered source must be work, flag or no flag")
	}
	assertIdle([]string{"some-other-source"}, false, "nothing can revoke an unregistered source's credential")
	exec(`UPDATE data_import_revocations SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, revID)
	assertIdle([]string{src}, false, "a revocation leased or backing off is not due")

	// 2. An expired connect is work for the sweep, flag or no flag.
	conn := f.connect(t, f.sites[0].ID, nil)
	mine = append(mine, conn.ID)
	assertIdle([]string{src}, false, "a connect not yet expired is not due")
	exec(`UPDATE data_imports SET expires_at = now() - interval '1 minute' WHERE id = $1`, conn.ID)
	if !due(nil, false) {
		t.Fatal("an expired connect must be work for the sweep")
	}
	exec(`UPDATE data_imports SET expires_at = now() + interval '1 hour' WHERE id = $1`, conn.ID)

	// 3. A due import on a live site is work only while imports run.
	imp := f.pending(t, f.sites[1].ID, nil, "daily")
	mine = append(mine, imp.ID)
	exec(`UPDATE data_imports SET next_attempt_at = now() - interval '1 minute' WHERE id = $1`, imp.ID)
	if !due(nil, true) {
		t.Fatal("a due import must be work while imports run")
	}
	assertIdle(nil, false, "imports do not run with the flag off")
	exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, f.sites[1].ID)
	assertIdle(nil, true, "an import on a soft-deleted site is not stepped")
	exec(`UPDATE sites SET deleted_at = NULL WHERE id = $1`, f.sites[1].ID)
	exec(`UPDATE data_imports SET next_attempt_at = now() + interval '1 hour' WHERE id = $1`, imp.ID)
	assertIdle(nil, true, "a waiting import is not due")

	// 4. A cancelled import whose rows are not yet purged is work only while imports run.
	gone := f.pending(t, f.sites[2].ID, nil, "daily")
	mine = append(mine, gone.ID)
	if _, err := f.db.CancelDataImport(ctx, gone.ID, ""); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !due(nil, true) {
		t.Fatal("a cancelled import with unpurged rows must be work while imports run")
	}
	assertIdle(nil, false, "the purge does not run with the flag off")
	exec(`UPDATE data_imports SET rows_purged_at = now() WHERE id = $1`, gone.ID)
	assertIdle(nil, true, "a fully purged cancel is not work")

	// 5. An abandoned upload is work for the always-on sweep, flag or no flag; an upload is never
	// work for the stepping, however due its next_attempt_at looks.
	exec(`DELETE FROM data_imports WHERE id = $1`, gone.ID)
	up := f.upload(t, f.sites[2].ID)
	mine = append(mine, up.ID)
	exec(`UPDATE data_imports SET status = 'running', next_attempt_at = now() - interval '1 minute' WHERE id = $1`, up.ID)
	assertIdle(nil, true, "an upload is never stepped by the worker")
	exec(`UPDATE data_imports SET progressed_at = now() - interval '25 hours' WHERE id = $1`, up.ID)
	if !due(nil, false) {
		t.Fatal("an abandoned upload must be work for the sweep, flag or no flag")
	}
	exec(`UPDATE data_imports SET progressed_at = now() - interval '23 hours' WHERE id = $1`, up.ID)
	assertIdle(nil, true, "an upload idle for less than a day is not abandoned")
}
