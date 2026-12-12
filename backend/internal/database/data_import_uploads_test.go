package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// * Uploaded imports' storage (PULSE-107, design an internal note
// * §3.12b). Like the M1 core, every property here is held by SQL — the kind column, the cursor
// * guard, the additive upsert, one transaction — so only a real Postgres can hold it.

var uploadFingerprint = strings.Repeat("ab", 32)

// twoMonthPlan is January in two parts, then February in one.
func twoMonthPlan() []database.UploadStep {
	return []database.UploadStep{{Start: "2025-01-01", End: "2025-01-31", Parts: 2}, {Start: "2025-02-01", End: "2025-02-28", Parts: 1}}
}

func uploadFlags() json.RawMessage {
	return json.RawMessage(`{"fingerprint":"` + uploadFingerprint + `","totals":{"rows":{"daily":59,"monthly":0,"dimensions":0,"acquisition":0},"visitors":10,"pageviews":20},"skipped":{"bot_row":2},"visits_are_visitors":false}`)
}

// upload creates a Plausible upload on siteID over the steps (twoMonthPlan by default).
func (f *importFixture) upload(t *testing.T, siteID string, steps ...database.UploadStep) *database.DataImport {
	t.Helper()
	if len(steps) == 0 {
		steps = twoMonthPlan()
	}
	imp, err := f.db.CreateUploadDataImport(context.Background(), database.NewUploadDataImport{
		SiteID: siteID, Source: sourceid.Plausible, SourceTimezone: "Europe/Brussels",
		RangeStart: steps[0].Start, RangeEnd: steps[len(steps)-1].End, Steps: steps, Upload: uploadFlags(),
	})
	if err != nil {
		t.Fatalf("create upload: %v", err)
	}
	return imp
}

func batchOf(imp *database.DataImport, step, part int, rows database.ImportedRows) database.DataImportBatch {
	return database.DataImportBatch{ImportID: imp.ID, SiteID: imp.SiteID, Step: step, Part: part,
		Fingerprint: uploadFingerprint, Rows: rows}
}

func dailyRow(date string, visitors int) database.ImportedRows {
	return database.ImportedRows{Daily: []database.ImportedDaily{{Date: date, Visitors: visitors, Visits: visitors, Pageviews: 2 * visitors}}}
}

// 🔑 GATE 1 (design §3.12b): a running upload is never an organization's head. Before the kind
// column, the upload — running, and never due because nothing sets its next_attempt_at — was the
// head of its organization, and the pull import of the org's other site was never selected at all.
//
// MUTATION CHECK: drop `AND di.kind NOT IN …` from ListDueDataImports' head and this goes red: the
// sibling is starved (and a worker would step the upload).
func TestDataImportUploadIsNeverTheWorkersHead(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	up := f.upload(t, f.sites[0].ID)
	pull := f.pending(t, f.sites[1].ID, nil, "daily")
	if up.Kind != sourceid.KindUploadAggregate || pull.Kind != sourceid.KindOAuth {
		t.Fatalf("kinds: upload %q, pull %q", up.Kind, pull.Kind)
	}

	// * The upload started first and is running, the case that used to win the head. Year-2000 due
	// * times put these ahead of anything else in a shared test database.
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(up, 0, 0, dailyRow("2025-01-01", 3))); err != nil {
		t.Fatalf("first batch: %v", err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET created_at = '2000-01-01', started_at = '2000-01-01' WHERE id = $1`, up.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET next_attempt_at = '2000-01-01 00:00:01Z' WHERE id = $1`, pull.ID); err != nil {
		t.Fatal(err)
	}

	got, err := f.db.ListDueDataImports(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var mine []string
	for _, imp := range got {
		switch imp.ID {
		case up.ID:
			mine = append(mine, "upload")
		case pull.ID:
			mine = append(mine, "pull")
		}
	}
	if !reflect.DeepEqual(mine, []string{"pull"}) {
		t.Fatalf("due = %v, want [pull]: the running upload must never be selected, and never starve its sibling", mine)
	}

	// * Even an upload whose next_attempt_at someone set is not the worker's.
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET next_attempt_at = '2000-01-01' WHERE id = $1`, up.ID); err != nil {
		t.Fatal(err)
	}
	if got, err = f.db.ListDueDataImports(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	for _, imp := range got {
		if imp.ID == up.ID {
			t.Fatal("an upload with a due next_attempt_at was selected")
		}
	}
}

// Create is one statement, straight to pending: the plan must tile the range, with parts, under the
// caps; the range must end before the native day; one import per site.
func TestDataImportUploadCreateTilesThePlan(t *testing.T) {
	f := newImportFixture(t, 3)
	ctx := context.Background()
	create := func(site string, steps []database.UploadStep, start, end string, native *time.Time) error {
		_, err := f.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{SiteID: site, Source: sourceid.Plausible,
			SourceTimezone: "America/New_York", RangeStart: start, RangeEnd: end, NativeStartAt: native, Steps: steps,
			Upload: uploadFlags()})
		return err
	}
	jan := func(parts int) database.UploadStep {
		return database.UploadStep{Start: "2025-01-01", End: "2025-01-31", Parts: parts}
	}
	feb := database.UploadStep{Start: "2025-02-01", End: "2025-02-28", Parts: 1}
	site := f.sites[0].ID

	for name, steps := range map[string][]database.UploadStep{
		"no step":           nil,
		"a gap":             {{Start: "2025-01-01", End: "2025-01-30", Parts: 1}, feb},
		"an overlap":        {jan(1), {Start: "2025-01-31", End: "2025-02-28", Parts: 1}},
		"a repeated window": {jan(1), jan(1), feb},
		"out of order":      {feb, jan(1)},
		"short of the end":  {jan(1), {Start: "2025-02-01", End: "2025-02-27", Parts: 1}},
		"out of range":      {{Start: "2024-12-31", End: "2025-01-31", Parts: 1}, feb},
		"a step of 0 parts": {jan(0), feb},
	} {
		if err := create(site, steps, "2025-01-01", "2025-02-28", nil); !errors.Is(err, database.ErrDataImportInvalidPlan) {
			t.Errorf("%s: want ErrDataImportInvalidPlan, got %v", name, err)
		}
	}
	tooMany := make([]database.UploadStep, database.DataImportMaxPlanSteps+1)
	day := time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range tooMany {
		d := day.AddDate(0, 0, i).Format(time.DateOnly)
		tooMany[i] = database.UploadStep{Start: d, End: d, Parts: 1}
	}
	partsTotal := make([]database.UploadStep, 0, 201)
	for i := 0; i < 201; i++ {
		d := day.AddDate(0, 0, i).Format(time.DateOnly)
		partsTotal = append(partsTotal, database.UploadStep{Start: d, End: d, Parts: 50})
	}
	for name, c := range map[string]struct {
		steps      []database.UploadStep
		start, end string
	}{
		"5,001 steps":         {tooMany, tooMany[0].Start, tooMany[len(tooMany)-1].End},
		"51 parts in a step":  {[]database.UploadStep{jan(51), feb}, "2025-01-01", "2025-02-28"},
		"10,050 parts in all": {partsTotal, partsTotal[0].Start, partsTotal[len(partsTotal)-1].End},
	} {
		if err := create(site, c.steps, c.start, c.end, nil); !errors.Is(err, database.ErrDataImportPlanTooLarge) {
			t.Errorf("%s: want ErrDataImportPlanTooLarge, got %v", name, err)
		}
	}

	// * The native boundary on the SOURCE's calendar: 03:00Z on 1 March is still 28 February in New
	// * York, so a range through the 28th reaches a native day.
	native := time.Date(2025, 3, 1, 3, 0, 0, 0, time.UTC)
	if err := create(site, []database.UploadStep{jan(1), feb}, "2025-01-01", "2025-02-28", &native); !errors.Is(err, database.ErrDataImportNativeOverlap) {
		t.Fatalf("a range reaching the first native day must be refused, got %v", err)
	}
	if err := create(site, []database.UploadStep{jan(1), feb}, "2025-01-01", "2025-02-28", nil); err != nil {
		t.Fatalf("a tiling plan must be accepted: %v", err)
	}
	if err := create(site, []database.UploadStep{jan(1), feb}, "2025-01-01", "2025-02-28", nil); !errors.Is(err, database.ErrDataImportExists) {
		t.Fatalf("a second import on the site must be refused, got %v", err)
	}

	imp, err := f.db.GetSiteDataImport(ctx, site)
	if err != nil || imp == nil {
		t.Fatalf("reload: %v", err)
	}
	var flags struct {
		Upload json.RawMessage `json:"upload"`
	}
	if err := json.Unmarshal(imp.Flags, &flags); err != nil {
		t.Fatal(err)
	}
	var plan []map[string]any
	for _, raw := range imp.Plan {
		var step map[string]any
		if err := json.Unmarshal(raw, &step); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, step)
	}
	if imp.Status != database.DataImportPending || imp.Kind != sourceid.KindUploadAggregate || imp.NextAttemptAt != nil ||
		imp.ExpiresAt != nil || imp.EncryptedCredential != nil || imp.ConnectedByUserID != nil || imp.ProgressedAt == nil ||
		imp.StepsTotal == nil || *imp.StepsTotal != 2 || imp.CursorStep != 0 || imp.CursorOffset != 0 {
		t.Fatalf("created upload: %+v", imp)
	}
	if len(plan) != 2 || plan[0]["start"] != "2025-01-01" || plan[0]["end"] != "2025-01-31" || plan[0]["parts"] != float64(1) ||
		len(plan[0]) != 3 {
		t.Fatalf("plan_json must stay a bare array of {start, end, parts}, got %v", plan)
	}
	if !strings.Contains(string(flags.Upload), uploadFingerprint) {
		t.Fatalf("flags.upload = %s", flags.Upload)
	}

	// * A pull source cannot be created as an upload, nor an upload through the connect path.
	if _, err := f.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{SiteID: f.sites[1].ID, Source: sourceid.GA4,
		SourceTimezone: "UTC", RangeStart: "2025-01-01", RangeEnd: "2025-01-31", Steps: []database.UploadStep{jan(1)},
		Upload: uploadFlags()}); err == nil {
		t.Fatal("GA4 is not an upload source")
	}
	if _, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.sites[2].ID, Source: sourceid.Plausible}); err == nil {
		t.Fatal("an upload must never be created in awaiting_property")
	}
	if _, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.sites[2].ID, Source: sourceid.GA4, Kind: sourceid.KindAPIKey}); err == nil {
		t.Fatal("a kind contradicting the source's must be refused")
	}
	if _, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.sites[2].ID, Source: "fake"}); err == nil {
		t.Fatal("an unknown source with no kind must be refused, never guessed")
	}
}

// 🔑 A :importId lookup is SITE-SCOPED: another site's import is simply absent.
func TestDataImportGetSiteDataImportByIDIsSiteScoped(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	if got, err := f.db.GetSiteDataImportByID(ctx, imp.ID, f.sites[0].ID); err != nil || got == nil || got.ID != imp.ID {
		t.Fatalf("own site: %v, %v", got, err)
	}
	if got, err := f.db.GetSiteDataImportByID(ctx, imp.ID, f.sites[1].ID); err != nil || got != nil {
		t.Fatalf("another site's import must be absent, got %v, %v", got, err)
	}
}

// The cursor guard makes every batch apply exactly once: at the cursor it applies; a replay, a
// batch ahead of the cursor, another site, another fingerprint, a pull import are all refused with
// nothing written.
func TestDataImportBatchCursorGuard(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	pull := f.pending(t, f.sites[1].ID, nil, "daily")

	res, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 0, dailyRow("2025-01-01", 5)))
	if err != nil {
		t.Fatalf("batch (0,0): %v", err)
	}
	if res.Next != (database.DataImportCursor{Step: 0, Offset: 1}) || res.Status != database.DataImportRunning || res.StepsTotal != 2 {
		t.Fatalf("after (0,0): %+v", res)
	}
	got := mustGetImport(t, f.db, imp.ID)
	if got.Status != database.DataImportRunning || got.StartedAt == nil || got.NextAttemptAt != nil || got.ProgressedAt == nil {
		t.Fatalf("the first batch must start the import and leave next_attempt_at NULL: %+v", got)
	}

	for name, b := range map[string]database.DataImportBatch{
		"a replay":            batchOf(imp, 0, 0, dailyRow("2025-01-02", 5)),
		"ahead of the cursor": batchOf(imp, 1, 0, dailyRow("2025-02-01", 5)),
		"another site": func() database.DataImportBatch {
			b := batchOf(imp, 0, 1, dailyRow("2025-01-02", 5))
			b.SiteID = f.sites[1].ID
			return b
		}(),
		"another fingerprint": func() database.DataImportBatch {
			b := batchOf(imp, 0, 1, dailyRow("2025-01-02", 5))
			b.Fingerprint = strings.Repeat("cd", 32)
			return b
		}(),
		"a pull import": {ImportID: pull.ID, SiteID: pull.SiteID, Fingerprint: uploadFingerprint, Rows: dailyRow("2025-01-02", 5)},
	} {
		if _, err := f.db.ApplyDataImportBatch(ctx, b); !errors.Is(err, database.ErrDataImportStale) {
			t.Errorf("%s: want ErrDataImportStale, got %v", name, err)
		}
	}
	if n := importedCounts(t, f.db, imp.ID)["imported_daily"]; n != 1 {
		t.Fatalf("a refused batch wrote rows: %d daily rows, want 1", n)
	}
	if n := importedCounts(t, f.db, pull.ID)["imported_daily"]; n != 0 {
		t.Fatalf("a batch wrote to a pull import: %d rows", n)
	}

	// * Step 0's second part moves the cursor to the next step at part 0.
	if res, err = f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 1, dailyRow("2025-01-02", 5))); err != nil ||
		res.Next != (database.DataImportCursor{Step: 1, Offset: 0}) {
		t.Fatalf("batch (0,1): %+v, %v", res, err)
	}
}

// 🔑 Exactly once under concurrency: the same batch from eight tabs at once applies once.
func TestDataImportBatchAppliesExactlyOnceUnderConcurrency(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	var wg sync.WaitGroup
	var mu sync.Mutex
	applied, stale := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 0, dailyRow("2025-01-01", 7)))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				applied++
			case errors.Is(err, database.ErrDataImportStale):
				stale++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if applied != 1 || stale != 7 {
		t.Fatalf("applied %d, refused %d; want exactly 1 and 7", applied, stale)
	}
	var visitors int
	if err := f.db.DB().QueryRow(`SELECT visitors FROM imported_daily WHERE import_id = $1`, imp.ID).Scan(&visitors); err != nil || visitors != 7 {
		t.Fatalf("visitors = %d (%v), want 7: counted once", visitors, err)
	}
	if got := mustGetImport(t, f.db, imp.ID); got.CursorStep != 0 || got.CursorOffset != 1 {
		t.Fatalf("cursor = (%d, %d), want (0, 1)", got.CursorStep, got.CursorOffset)
	}
}

// 🔑 Upload upserts ADD on conflict (a key normalisation merged can arrive in two parts), except
// monthly rows, which REPLACE: a unique count cannot be summed.
//
// MUTATION CHECK: pass upsertReplace for the dimensions in ApplyDataImportBatch and the page count
// below reads 4, not 7; make monthly additive and it reads 300, not 200.
func TestDataImportBatchAddsAcrossBatchesAndReplacesMonthly(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	pv := func(n int) *int { return &n }
	rows := func(v int, monthly int) database.ImportedRows {
		return database.ImportedRows{
			Daily:   []database.ImportedDaily{{Date: "2025-01-15", Visitors: v, Visits: v, Pageviews: v, SrcBounces: pv(1)}},
			Monthly: []database.ImportedMonthly{{Month: "2025-01-01", Visitors: monthly, FullMonth: true}},
			Dimensions: []database.ImportedDimension{
				{Date: "2025-01-15", Dimension: "page", Value: "/pricing", Visitors: v, Pageviews: pv(v)},
				{Date: "2025-01-15", Dimension: "page", Value: "/nulls", Visitors: v, Pageviews: nil},
			},
			Acquisition: []database.ImportedAcquisition{{Date: "2025-01-15", Referrer: "google.com", SrcSource: "Google",
				Visitors: v, Visits: v, Pageviews: v}},
		}
	}
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 0, rows(3, 100))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 1, rows(4, 200))); err != nil {
		t.Fatal(err)
	}
	var daily, bounces, page, monthly, acq int
	var nulls *int
	if err := f.db.DB().QueryRow(`
		SELECT (SELECT visitors FROM imported_daily WHERE import_id = $1),
		       (SELECT src_bounces FROM imported_daily WHERE import_id = $1),
		       (SELECT pageviews FROM imported_dimensions WHERE import_id = $1 AND value = '/pricing'),
		       (SELECT pageviews FROM imported_dimensions WHERE import_id = $1 AND value = '/nulls'),
		       (SELECT visitors FROM imported_monthly WHERE import_id = $1),
		       (SELECT visits FROM imported_acquisition WHERE import_id = $1)`, imp.ID).
		Scan(&daily, &bounces, &page, &nulls, &monthly, &acq); err != nil {
		t.Fatal(err)
	}
	if daily != 7 || bounces != 2 || page != 7 || acq != 7 {
		t.Fatalf("additive: daily %d bounces %d page %d acquisition %d, want 7 2 7 7", daily, bounces, page, acq)
	}
	if nulls != nil {
		t.Fatalf("a NULL count must stay NULL when added to, got %d", *nulls)
	}
	if monthly != 200 {
		t.Fatalf("monthly visitors = %d, want 200: a month's unique count is replaced, never summed", monthly)
	}
}

// The last part completes the import in the same transaction and sets import_through.
func TestDataImportBatchCompletesOnTheLastPart(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	for _, c := range []struct{ step, part int }{{0, 0}, {0, 1}} {
		if res, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, c.step, c.part, database.ImportedRows{})); err != nil ||
			res.Status != database.DataImportRunning {
			t.Fatalf("batch %v: %+v, %v", c, res, err)
		}
		if through := importThrough(t, f.db, imp.SiteID); through != nil {
			t.Fatalf("import_through = %s before completion", *through)
		}
	}
	res, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 1, 0, dailyRow("2025-02-28", 1)))
	if err != nil || res.Status != database.DataImportCompleted || res.Next.Step != 2 {
		t.Fatalf("last batch: %+v, %v", res, err)
	}
	got := mustGetImport(t, f.db, imp.ID)
	if got.Status != database.DataImportCompleted || got.FinishedAt == nil {
		t.Fatalf("completed import: %+v", got)
	}
	if through := importThrough(t, f.db, imp.SiteID); through == nil || *through != "2025-02-28" {
		t.Fatalf("import_through = %v, want range_end 2025-02-28", through)
	}
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 1, 0, dailyRow("2025-02-28", 1))); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a batch after completion must be refused, got %v", err)
	}
}

// 🔑 An upload no batch reached for a day is failed as upload_abandoned with its rows kept and
// exposed as partial; the next accepted batch revives it, and completion then shows everything.
// Other failures stay final.
func TestDataImportUploadAbandonmentKeepsRowsAndABatchRevivesIt(t *testing.T) {
	f := newImportFixture(t, 2)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	for _, p := range []int{0, 1} {
		if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, p, dailyRow(fmt.Sprintf("2025-01-0%d", p+1), 2))); err != nil {
			t.Fatal(err)
		}
	}
	listed := func() bool {
		t.Helper()
		got, err := f.db.ListAbandonedUploadDataImports(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range got {
			if d.ID == imp.ID {
				return true
			}
		}
		return false
	}
	if listed() {
		t.Fatal("an upload that just progressed is not abandoned")
	}
	if err := f.db.AbandonUploadDataImport(ctx, imp.ID); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("the fail must re-check idleness: a fresh upload must not be failed, got %v", err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - interval '25 hours' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	if !listed() {
		t.Fatal("an upload idle for 25 hours must be listed as abandoned")
	}
	if err := f.db.AbandonUploadDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	got := mustGetImport(t, f.db, imp.ID)
	if got.Status != database.DataImportFailed || got.ErrorCode == nil || *got.ErrorCode != database.DataImportErrUploadAbandoned {
		t.Fatalf("abandoned: %s %v", got.Status, got.ErrorCode)
	}
	if n := importedCounts(t, f.db, imp.ID)["imported_daily"]; n != 2 {
		t.Fatalf("an abandoned upload keeps its rows, has %d", n)
	}
	// * January (step 0) is whole; February (step 1) never started.
	if through := importThrough(t, f.db, imp.SiteID); through == nil || *through != "2025-01-31" {
		t.Fatalf("import_through = %v, want the partial 2025-01-31", through)
	}

	// * Resume: the next batch revives it, and the partial import_through holds until completion.
	res, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 1, 0, dailyRow("2025-02-01", 2)))
	if err != nil || res.Status != database.DataImportCompleted {
		t.Fatalf("revive: %+v, %v", res, err)
	}
	got = mustGetImport(t, f.db, imp.ID)
	if got.Status != database.DataImportCompleted || got.ErrorCode != nil {
		t.Fatalf("revived import: %s %v", got.Status, got.ErrorCode)
	}
	if through := importThrough(t, f.db, imp.SiteID); through == nil || *through != "2025-02-28" {
		t.Fatalf("import_through = %v after completion", through)
	}

	// * A failure that is not an abandonment is final.
	other := f.upload(t, f.sites[1].ID)
	if err := f.db.FailDataImport(ctx, other.ID, "source_unavailable"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(other, 0, 0, dailyRow("2025-01-01", 1))); !errors.Is(err, database.ErrDataImportStale) {
		t.Fatalf("a batch must not revive an import failed for another reason, got %v", err)
	}
}

// 🔑 The cardinality cap holds ACROSS batches: at most 1,000 values per day and dimension (besides
// (other)), and 1,000 acquisition tuples per day; values already stored stay themselves; the rest
// are folded into a real (other) row and counted.
//
// MUTATION CHECK: skip capUploadRows in ApplyDataImportBatch and the stored count reads 1,200.
func TestDataImportCardinalityCapHoldsAcrossBatches(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	const date = "2025-01-10"
	pages := func(from, to, visitors int) []database.ImportedDimension {
		var out []database.ImportedDimension
		for i := from; i < to; i++ {
			pv := visitors
			out = append(out, database.ImportedDimension{Date: date, Dimension: "page", Value: fmt.Sprintf("/p/%04d", i), Visitors: visitors, Pageviews: &pv})
		}
		return out
	}
	tuples := func(from, to int) []database.ImportedAcquisition {
		var out []database.ImportedAcquisition
		for i := from; i < to; i++ {
			out = append(out, database.ImportedAcquisition{Date: date, Referrer: fmt.Sprintf("r%04d.example", i), Visitors: 1, Visits: 1, Pageviews: 1})
		}
		return out
	}
	first, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 0, database.ImportedRows{Dimensions: pages(0, 600, 5), Acquisition: tuples(0, 600)}))
	if err != nil || first.FoldedDimensions != 0 || first.FoldedAcquisition != 0 {
		t.Fatalf("first batch: %+v, %v", first, err)
	}
	// * 600 new values (the 400 with the most visitors fit) plus 10 already stored, which stay.
	second := database.ImportedRows{Dimensions: append(pages(600, 1200, 1), pages(0, 10, 2)...), Acquisition: tuples(600, 1200)}
	for i := 600; i < 1000; i++ {
		second.Dimensions[i-600].Visitors = 3
	}
	res, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 1, second))
	if err != nil {
		t.Fatal(err)
	}
	if res.FoldedDimensions != 200 || res.FoldedAcquisition != 200 {
		t.Fatalf("folded %d dimensions and %d tuples, want 200 each", res.FoldedDimensions, res.FoldedAcquisition)
	}
	var named, otherVisitors, otherPageviews, kept, acqNamed, acqOther int
	if err := f.db.DB().QueryRow(`
		SELECT (SELECT count(*) FROM imported_dimensions WHERE import_id = $1 AND value <> '(other)'),
		       (SELECT visitors FROM imported_dimensions WHERE import_id = $1 AND value = '(other)'),
		       (SELECT pageviews FROM imported_dimensions WHERE import_id = $1 AND value = '(other)'),
		       (SELECT visitors FROM imported_dimensions WHERE import_id = $1 AND value = '/p/0003'),
		       (SELECT count(*) FROM imported_acquisition WHERE import_id = $1 AND referrer <> '(other)'),
		       (SELECT visitors FROM imported_acquisition WHERE import_id = $1 AND referrer = '(other)')`, imp.ID).
		Scan(&named, &otherVisitors, &otherPageviews, &kept, &acqNamed, &acqOther); err != nil {
		t.Fatal(err)
	}
	if named != 1000 || acqNamed != 1000 {
		t.Fatalf("stored %d values and %d tuples, want exactly 1,000 each", named, acqNamed)
	}
	if otherVisitors != 200 || otherPageviews != 200 || acqOther != 200 {
		t.Fatalf("(other) holds %d visitors / %d pageviews / %d acquisition visitors, want 200 each: folded, never dropped",
			otherVisitors, otherPageviews, acqOther)
	}
	if kept != 7 {
		t.Fatalf("an already stored value must stay itself and be added to: /p/0003 = %d, want 7", kept)
	}
	var skipped map[string]int
	var raw []byte
	if err := f.db.DB().QueryRow(`SELECT flags -> 'skipped' FROM data_imports WHERE id = $1`, imp.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &skipped); err != nil || skipped[database.SkipFoldedIntoOther] != 400 {
		t.Fatalf("flags.skipped = %s, want %s: 400", raw, database.SkipFoldedIntoOther)
	}
	// * A later batch adds to (other) rather than growing the full day past the cap.
	res, err = f.db.ApplyDataImportBatch(ctx, batchOf(imp, 1, 0, database.ImportedRows{Dimensions: pages(5000, 5003, 1)}))
	if err != nil || res.FoldedDimensions != 3 {
		t.Fatalf("a full day's new values must fold: %+v, %v", res, err)
	}
	if err := f.db.DB().QueryRow(`SELECT visitors FROM imported_dimensions WHERE import_id = $1 AND value = '(other)'`, imp.ID).
		Scan(&otherVisitors); err != nil || otherVisitors != 203 {
		t.Fatalf("(other) = %d (%v), want 203", otherVisitors, err)
	}
}

// 🔴 A count past its INT column (§3.2) is the input's fault: ErrDataImportCountOutOfRange, nothing
// written, the cursor where it was, and the same answer on a retry — for each additively upserted
// table, and for rows folded together inside one batch. Every row is within M2-k's 0…1,000,000,000,
// but M2-d adds them. The red team (PULSE-107) had the third 1e9 batch fail as a bare
// "pq: integer out of range", a 500 on every retry of it.
//
// MUTATION CHECK: drop the 22003 mapping in upsertRows and this goes red.
func TestDataImportBatchCountPastItsColumnIsRefused(t *testing.T) {
	f := newImportFixture(t, 4)
	ctx := context.Background()
	const big = 1_000_000_000
	one := func(n int) *int { return &n }
	const day = "2025-01-15"
	tables := []struct {
		table string
		rows  func(v int) database.ImportedRows
	}{
		{"imported_daily", func(v int) database.ImportedRows {
			return database.ImportedRows{Daily: []database.ImportedDaily{{Date: day, Visitors: v, Visits: 1, Pageviews: 1}}}
		}},
		{"imported_dimensions", func(v int) database.ImportedRows {
			return database.ImportedRows{Dimensions: []database.ImportedDimension{
				{Date: day, Dimension: "page", Value: "/x", Visitors: v, Visits: one(1), Pageviews: one(1)}}}
		}},
		{"imported_acquisition", func(v int) database.ImportedRows {
			return database.ImportedRows{Acquisition: []database.ImportedAcquisition{
				{Date: day, Referrer: "google.com", SrcSource: "Google", Visitors: v, Visits: 1, Pageviews: 1}}}
		}},
	}
	jan := database.UploadStep{Start: "2025-01-01", End: "2025-01-31", Parts: 4}
	for i, tc := range tables {
		imp := f.upload(t, f.sites[i].ID, jan)
		for part := 0; part < 2; part++ {
			if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, part, tc.rows(big))); err != nil {
				t.Fatalf("%s: part %d: %v", tc.table, part, err)
			}
		}
		for try := 0; try < 2; try++ {
			if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 2, tc.rows(big))); !errors.Is(err, database.ErrDataImportCountOutOfRange) {
				t.Fatalf("%s: a third 1e9 (3e9 > 2^31-1), try %d: %v, want ErrDataImportCountOutOfRange", tc.table, try, err)
			}
		}
		var stored int64
		if err := f.db.DB().QueryRow(`SELECT visitors FROM `+tc.table+` WHERE import_id = $1`, imp.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		got := mustGetImport(t, f.db, imp.ID)
		if stored != 2*big || got.CursorStep != 0 || got.CursorOffset != 2 {
			t.Fatalf("%s: refused batch left visitors %d, cursor (%d, %d); want 2e9 at (0, 2)", tc.table, stored, got.CursorStep, got.CursorOffset)
		}
		// * Only that batch is refused: the import takes the next one that fits.
		if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 2, tc.rows(1))); err != nil {
			t.Fatalf("%s: a batch that fits after the refusal: %v", tc.table, err)
		}
	}

	// * Within one batch: rows sharing a key are folded before the insert, and their sum is past it.
	imp := f.upload(t, f.sites[3].ID, jan)
	merged := database.ImportedRows{Daily: []database.ImportedDaily{
		{Date: day, Visitors: big, Visits: 1, Pageviews: 1}, {Date: day, Visitors: big, Visits: 1, Pageviews: 1},
		{Date: day, Visitors: big, Visits: 1, Pageviews: 1}}}
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(imp, 0, 0, merged)); !errors.Is(err, database.ErrDataImportCountOutOfRange) {
		t.Fatalf("three 1e9 rows folded into one: %v, want ErrDataImportCountOutOfRange", err)
	}
	if got := mustGetImport(t, f.db, imp.ID); got.CursorOffset != 0 || got.Status != database.DataImportPending {
		t.Fatalf("a refused first batch moved the import: %s at (%d, %d)", got.Status, got.CursorStep, got.CursorOffset)
	}
}

// Server skip counts are summed into flags.skipped across batches; flags.upload is untouched.
func TestDataImportBatchSumsSkipCounts(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	imp := f.upload(t, f.sites[0].ID)
	b := batchOf(imp, 0, 0, database.ImportedRows{})
	b.Skipped = map[string]int{"collection_off": 3, "invalid_path": 1}
	if _, err := f.db.ApplyDataImportBatch(ctx, b); err != nil {
		t.Fatal(err)
	}
	b = batchOf(imp, 0, 1, database.ImportedRows{})
	b.Skipped = map[string]int{"collection_off": 2, "pulse_measured": 4}
	if _, err := f.db.ApplyDataImportBatch(ctx, b); err != nil {
		t.Fatal(err)
	}
	var skipped, upload []byte
	if err := f.db.DB().QueryRow(`SELECT flags -> 'skipped', flags -> 'upload' FROM data_imports WHERE id = $1`, imp.ID).Scan(&skipped, &upload); err != nil {
		t.Fatal(err)
	}
	var got map[string]int
	if err := json.Unmarshal(skipped, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]int{"collection_off": 5, "invalid_path": 1, "pulse_measured": 4}) {
		t.Fatalf("flags.skipped = %v", got)
	}
	if !strings.Contains(string(upload), `"bot_row": 2`) {
		t.Fatalf("flags.upload was changed: %s", upload)
	}
}

// An idle upload is a customer who walked away, not an operator's page: it is never counted
// stalled, and it is work for the worker's always-on sweep, flag or no flag.
//
// MUTATION CHECK: drop the kind filter from GetDataImportHealth's stalled count and this goes red.
func TestDataImportIdleUploadIsNeverStalledButIsSweepWork(t *testing.T) {
	f := newImportFixture(t, 1)
	ctx := context.Background()
	before, err := f.db.GetDataImportHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	imp := f.upload(t, f.sites[0].ID)
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - interval '7 hours' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	after, err := f.db.GetDataImportHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.Stalled != before.Stalled {
		t.Fatalf("an idle upload moved the stalled count by %d", after.Stalled-before.Stalled)
	}
	if after.Active-before.Active != 1 {
		t.Fatalf("an upload is still an active import: active moved by %d", after.Active-before.Active)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - interval '25 hours' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	if due, err := f.db.DataImportWorkDue(ctx, nil, false); err != nil || !due {
		t.Fatalf("an abandoned upload must be work for the always-on sweep with imports off: %v, %v", due, err)
	}
}

// 🔑 PulseDataImportStuck{reason="abandon_sweep"} reads AbandonOverdue: uploads still pending or
// running 15 minutes past their 24 h abandonment point, which only a sweep that stopped leaves
// behind (design §3.12b build amendments, 27-09-2026). Counted: an overdue pending upload and an
// overdue running one. Not counted: a fresh upload, one abandoned for less than the sweep's 15
// minutes of grace, one the sweep failed, and a PULL import idle as long (it is no_progress's).
//
// Measured as this test's own rows (the count less every other overdue upload in the shared
// database, read the same moment), so concurrent packages cannot move it.
//
// MUTATION CHECK: drop the 15 minutes from AbandonOverdue's window (the in-grace upload is
// counted), or read it with abandonedUploadWhere's status or kind dropped (the swept upload or the
// pull import is counted), and this goes red.
func TestDataImportAbandonOverdueCountsOnlyWhatTheSweepMissed(t *testing.T) {
	f := newImportFixture(t, 6)
	ctx := context.Background()
	var mine []string
	age := func(id, interval string) {
		t.Helper()
		if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - $2::interval WHERE id = $1`, id, interval); err != nil {
			t.Fatal(err)
		}
	}
	overdue := func() int {
		t.Helper()
		h, err := f.db.GetDataImportHealth(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var others int
		if err := f.db.DB().QueryRow(`
			SELECT count(*) FROM data_imports
			 WHERE kind IN ('upload_aggregate', 'upload_raw') AND status IN ('pending', 'running')
			   AND COALESCE(progressed_at, created_at) < now() - interval '24 hours 15 minutes'
			   AND NOT (id = ANY($1))`, pq.Array(mine)).Scan(&others); err != nil {
			t.Fatal(err)
		}
		return h.AbandonOverdue - others
	}

	pending := f.upload(t, f.sites[0].ID)
	running := f.upload(t, f.sites[1].ID)
	if _, err := f.db.ApplyDataImportBatch(ctx, batchOf(running, 0, 0, dailyRow("2025-01-01", 3))); err != nil {
		t.Fatal(err)
	}
	grace := f.upload(t, f.sites[2].ID)
	fresh := f.upload(t, f.sites[3].ID)
	swept := f.upload(t, f.sites[4].ID)
	pull := f.pending(t, f.sites[5].ID, nil, "daily")
	mine = []string{pending.ID, running.ID, grace.ID, fresh.ID, swept.ID, pull.ID}

	if got := overdue(); got != 0 {
		t.Fatalf("abandon-overdue counts %d of this test's imports before any is idle", got)
	}
	age(pending.ID, "24 hours 20 minutes")
	age(running.ID, "3 days")
	age(grace.ID, "24 hours 5 minutes")
	age(swept.ID, "25 hours")
	age(pull.ID, "25 hours")
	if err := f.db.AbandonUploadDataImport(ctx, swept.ID); err != nil {
		t.Fatalf("sweep the swept one: %v", err)
	}
	if got := overdue(); got != 2 {
		t.Fatalf("abandon-overdue counts %d of this test's imports, want 2 (the pending and the running upload "+
			"idle past 24 h 15 min; not the one in the sweep's grace, the fresh one, the swept one, or the pull import)", got)
	}

	// * The sweep catching up clears it.
	for _, id := range []string{pending.ID, running.ID} {
		if err := f.db.AbandonUploadDataImport(ctx, id); err != nil {
			t.Fatalf("sweep %s: %v", id, err)
		}
	}
	if got := overdue(); got != 0 {
		t.Fatalf("abandon-overdue counts %d after the sweep failed both, want 0", got)
	}
}
