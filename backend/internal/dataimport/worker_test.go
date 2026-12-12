package dataimport_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * The import worker against a real Postgres and a fake source (PULSE-83 M1). Each test uses a
// * source name of its own, so a worker here can never step another test's import.

// importsOn is Flags with the data-import-disabled kill switch clear: the worker steps imports.
func importsOn() features.Flags { return featurestest.New() }

// importsOff is Flags with the kill switch engaged: the worker only sweeps, revokes and reports.
func importsOff() features.Flags {
	f := featurestest.New()
	f.Set(features.DataImportDisabled, true)
	return f
}

type workerFixture struct {
	db    *database.Client
	org   string
	site  string
	fake  *dataimporttest.Fake
	w     *dataimport.Worker
	cred  string
	label string
}

func newWorkerFixture(t *testing.T) *workerFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	fake := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]}
	return &workerFixture{
		db: db, org: org, site: site.ID, fake: fake,
		w:     dataimport.NewWorker(db, nil, dataimport.NewRegistry(fake), dataimporttest.Key, importsOn()),
		cred:  "1//refresh-" + uuid.NewString(),
		label: "connector@example.com",
	}
}

func (f *workerFixture) seed(t *testing.T, reports ...string) *database.DataImport {
	t.Helper()
	return dataimporttest.SeedLiveImport(t, f.db, f.fake.Name, f.site, nil, f.cred, reports...)
}

func (f *workerFixture) reload(t *testing.T, id string) *database.DataImport {
	t.Helper()
	imp, err := f.db.GetDataImport(context.Background(), id)
	if err != nil || imp == nil {
		t.Fatalf("reload %s: %v", id, err)
	}
	return imp
}

func (f *workerFixture) run(t *testing.T, ctx context.Context, id string) {
	t.Helper()
	f.w.RunImportForTest(ctx, time.Now().Add(time.Minute), f.reload(t, id))
}

// auditPayloads returns every payload of `action` for the fixture's organization.
func (f *workerFixture) auditPayloads(t *testing.T, action string) []string {
	t.Helper()
	rows, err := f.db.DB().Query(`SELECT payload::text FROM org_audit_log WHERE org_id = $1 AND action = $2 AND resource_type = 'integration'`, f.org, action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(p, f.label) {
			t.Fatalf("an audit payload carries the source account's label (Limited Use): %s", p)
		}
		out = append(out, p)
	}
	return out
}

// paged serves `total` source rows per report in pages of `page`: "pages" rows become page
// dimension rows, "daily" rows become daily rows. Any report not listed has no rows.
func paged(total map[string]int, page int64) func(context.Context, dataimport.Job, dataimport.Step, int64) (*dataimport.StepResult, error) {
	return func(_ context.Context, _ dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error) {
		n := int64(total[step.Report])
		end := min(offset+page, n)
		res := &dataimport.StepResult{Returned: end - offset, Exhausted: end >= n}
		for i := offset; i < end; i++ {
			switch step.Report {
			case "pages":
				pv := 1
				res.Rows.Dimensions = append(res.Rows.Dimensions, database.ImportedDimension{
					Date: "2025-01-01", Dimension: "page", Value: fmt.Sprintf("/p/%d", i), Visitors: 1, Pageviews: &pv})
			case "daily":
				res.Rows.Daily = append(res.Rows.Daily, database.ImportedDaily{
					Date: fmt.Sprintf("2025-01-%02d", i+1), Visitors: 1, Visits: 1, Pageviews: 1})
			}
		}
		return res, nil
	}
}

func count(t *testing.T, db *database.Client, table, importID string) int {
	t.Helper()
	var n int
	if err := db.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE import_id = $1`, importID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 🔑 THE M1 GATE: kill mid-import → resume. A process dies in the middle of a step; a NEW worker
// (nothing in memory) picks the import up from the persisted cursor — not from zero, and with no
// page stored twice — and the next step starts at offset 0 however far the last one ran.
func TestDataImportWorkerResumesAfterACrashMidImport(t *testing.T) {
	f := newWorkerFixture(t)
	imp := f.seed(t, "pages", "daily")
	serve := paged(map[string]int{"pages": 250, "daily": 30}, 100)

	// Worker 1 dies while fetching the third page (a SIGTERM mid-request).
	crashCtx, crash := context.WithCancel(context.Background())
	var calls atomic.Int32
	f.fake.Fetch = func(ctx context.Context, job dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error) {
		if string(job.Credential) != f.cred {
			return nil, errors.New("the worker did not hand the adapter the decrypted credential")
		}
		if calls.Add(1) == 3 {
			crash()
			return nil, ctx.Err()
		}
		return serve(ctx, job, step, offset)
	}
	f.w.RunImportForTest(crashCtx, time.Now().Add(time.Minute), f.reload(t, imp.ID))

	mid := f.reload(t, imp.ID)
	if mid.CursorStep != 0 || mid.CursorOffset != 200 || mid.Attempts != 0 || mid.Status != database.DataImportRunning {
		t.Fatalf("after the crash: cursor (%d, %d) attempts %d status %s — want (0, 200), 0, running (a crash is not a failure)",
			mid.CursorStep, mid.CursorOffset, mid.Attempts, mid.Status)
	}
	if got := count(t, f.db, "imported_dimensions", imp.ID); got != 200 {
		t.Fatalf("rows after the crash = %d, want exactly the two committed pages (200)", got)
	}

	// Worker 2: a fresh process, reading only what the database says.
	fake2 := &dataimporttest.Fake{Name: f.fake.Name, Fetch: serve}
	w2 := dataimport.NewWorker(f.db, nil, dataimport.NewRegistry(fake2), dataimporttest.Key, importsOn())
	w2.RunImportForTest(context.Background(), time.Now().Add(time.Minute), f.reload(t, imp.ID))

	want := []dataimporttest.Call{{Report: "pages", Offset: 200}, {Report: "daily", Offset: 0}}
	if got := fake2.Fetches(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the resumed worker fetched %v, want %v (resume at the cursor; the next step from 0)", got, want)
	}
	if got := count(t, f.db, "imported_dimensions", imp.ID); got != 250 {
		t.Fatalf("page rows = %d, want 250, each exactly once", got)
	}
	if got := count(t, f.db, "imported_daily", imp.ID); got != 30 {
		t.Fatalf("daily rows = %d, want 30 — a leftover offset made the second step look finished", got)
	}

	done := f.reload(t, imp.ID)
	if done.Status != database.DataImportCompleted || done.EncryptedCredential != nil || done.FinishedAt == nil {
		t.Fatalf("finished import: status %s, credential kept=%v, finished_at %v", done.Status, done.EncryptedCredential != nil, done.FinishedAt)
	}
	var through *time.Time
	if err := f.db.DB().QueryRow(`SELECT import_through FROM sites WHERE id = $1`, f.site).Scan(&through); err != nil ||
		through == nil || through.Format(time.DateOnly) != "2025-01-31" {
		t.Fatalf("import_through = %v (%v), want range_end 2025-01-31", through, err)
	}
	if q := dataimporttest.Queued(t, f.db, imp.ID); len(q) != 1 || q[0] != f.cred {
		t.Fatalf("finishing must queue the credential for revocation once, queued %d", len(q))
	}
	fake2.Drain(f.db)
	if got := fake2.Revoked(); len(got) != 1 || string(got[0]) != f.cred {
		t.Fatalf("the drain must revoke the credential once at the source, revoked %d", len(got))
	}
	if q := dataimporttest.Queued(t, f.db, imp.ID); len(q) != 0 {
		t.Fatalf("a revoked credential must leave the queue, %d left", len(q))
	}
	if n := len(f.auditPayloads(t, dataimport.AuditCompleted)); n != 1 {
		t.Fatalf("data_import_completed audit rows = %d, want 1", n)
	}
}

// A sampled chunk is replaced by its weeks and the import carries on through them.
func TestDataImportWorkerSplitsASampledStep(t *testing.T) {
	f := newWorkerFixture(t)
	imp := f.seed(t, "month", "after")
	f.fake.Fetch = func(_ context.Context, _ dataimport.Job, step dataimport.Step, offset int64) (*dataimport.StepResult, error) {
		if step.Report == "month" {
			return &dataimport.StepResult{Split: []dataimport.Step{
				{Report: "w1", Start: "2025-01-01", End: "2025-01-15"},
				{Report: "w2", Start: "2025-01-16", End: "2025-01-31"}}}, nil
		}
		return &dataimport.StepResult{Returned: 1, Exhausted: true, Flags: map[string]bool{"other_row": step.Report == "w2"}}, nil
	}
	f.run(t, context.Background(), imp.ID)

	want := []dataimporttest.Call{{Report: "month"}, {Report: "w1"}, {Report: "w2"}, {Report: "after"}}
	if got := f.fake.Fetches(); !reflect.DeepEqual(got, want) {
		t.Fatalf("fetches = %v, want %v", got, want)
	}
	done := f.reload(t, imp.ID)
	if done.Status != database.DataImportCompleted || done.StepsTotal == nil || *done.StepsTotal != 3 || len(done.Plan) != 3 {
		t.Fatalf("after the split: status %s steps_total %v plan %d, want completed, 3, 3", done.Status, done.StepsTotal, len(done.Plan))
	}
	if !strings.Contains(string(done.Flags), `"w2": {"other_row": true}`) {
		t.Fatalf("flags = %s, want w2.other_row recorded", done.Flags)
	}
}

func counterValue(t *testing.T, c interface{ Write(*dto.Metric) error }) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := c.Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// A quota answer pauses the import until the source's time without counting a failure.
func TestDataImportWorkerPausesOnAQuota(t *testing.T) {
	f := newWorkerFixture(t)
	imp := f.seed(t, "daily")
	until := time.Now().Add(37 * time.Minute).Truncate(time.Second)
	f.fake.Fetch = func(context.Context, dataimport.Job, dataimport.Step, int64) (*dataimport.StepResult, error) {
		return nil, dataimport.Wait(until, "property hourly quota under 25%")
	}
	before := counterValue(t, metrics.DataImportQuotaWaits)
	f.run(t, context.Background(), imp.ID)

	got := f.reload(t, imp.ID)
	if got.Status != database.DataImportWaiting || got.ErrorCode == nil || *got.ErrorCode != dataimport.CodeQuotaWaiting ||
		got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(until) || got.Attempts != 0 {
		t.Fatalf("paused import: status %s code %v next %v attempts %d", got.Status, got.ErrorCode, got.NextAttemptAt, got.Attempts)
	}
	if after := counterValue(t, metrics.DataImportQuotaWaits); after != before+1 {
		t.Fatalf("pulse_data_import_quota_waits_total moved %v → %v, want +1", before, after)
	}
	if len(f.fake.Revoked()) != 0 {
		t.Fatal("a quota pause must not revoke the credential")
	}
}

// Transient failures back off, and the tenth in a row ends the import as source_unavailable,
// keeping its cursor, forgetting and revoking its credential.
func TestDataImportWorkerFailsAfterTenTransientErrors(t *testing.T) {
	f := newWorkerFixture(t)
	imp := f.seed(t, "daily")
	f.fake.Fetch = func(context.Context, dataimport.Job, dataimport.Step, int64) (*dataimport.StepResult, error) {
		return nil, errors.New("source answered 503")
	}

	f.run(t, context.Background(), imp.ID)
	first := f.reload(t, imp.ID)
	if first.Attempts != 1 || first.NextAttemptAt == nil ||
		first.NextAttemptAt.Before(time.Now().Add(8*time.Second)) || first.NextAttemptAt.After(time.Now().Add(12*time.Second)) {
		t.Fatalf("after one failure: attempts %d next %v, want 1 and ~10 s out", first.Attempts, first.NextAttemptAt)
	}
	for i := 2; i <= 10; i++ {
		f.run(t, context.Background(), imp.ID)
	}
	got := f.reload(t, imp.ID)
	if got.Status != database.DataImportFailed || got.ErrorCode == nil || *got.ErrorCode != dataimport.CodeSourceUnavailable ||
		got.EncryptedCredential != nil {
		t.Fatalf("after ten failures: status %s code %v credential kept=%v", got.Status, got.ErrorCode, got.EncryptedCredential != nil)
	}
	if n := len(f.fake.Revoked()); n != 0 {
		t.Fatalf("the worker revoked %d credentials inline; revoking is the queue's", n)
	}
	f.fake.Drain(f.db)
	if revoked := f.fake.Revoked(); len(revoked) != 1 || string(revoked[0]) != f.cred {
		t.Fatalf("a failed import's credential must be revoked once through the queue, revoked %d", len(revoked))
	}
	payloads := f.auditPayloads(t, dataimport.AuditFailed)
	if len(payloads) != 1 || !strings.Contains(payloads[0], `"error_code": "source_unavailable"`) {
		t.Fatalf("data_import_failed audit = %v", payloads)
	}
}

// A terminal error stops the import at once with its code, and its credential goes to the
// queue whatever the code: a grant the source already rejected (reconnect_required) costs one
// revoke the adapter answers nil for, which is cheaper than a special case that could be wrong.
func TestDataImportWorkerTerminalErrors(t *testing.T) {
	for _, tc := range []struct {
		code string
	}{
		{dataimport.CodeReconnectRequired},
		{dataimport.CodeUserMetricsDisabled},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f := newWorkerFixture(t)
			imp := f.seed(t, "daily")
			f.fake.Fetch = func(context.Context, dataimport.Job, dataimport.Step, int64) (*dataimport.StepResult, error) {
				return nil, dataimport.Terminal(tc.code, errors.New("from the source"))
			}
			f.run(t, context.Background(), imp.ID)
			got := f.reload(t, imp.ID)
			if got.Status != database.DataImportFailed || got.ErrorCode == nil || *got.ErrorCode != tc.code || got.Attempts != 0 {
				t.Fatalf("status %s code %v attempts %d, want failed %s 0", got.Status, got.ErrorCode, got.Attempts, tc.code)
			}
			if q := dataimporttest.Queued(t, f.db, imp.ID); len(q) != 1 || q[0] != f.cred {
				t.Fatalf("queued = %v, want the credential once", q)
			}
		})
	}
}

// 🔴 An abandoned connect must not hold a live credential for ever: past its hour the sweep
// revokes it at the source and cancels the import with code expired.
func TestDataImportWorkerExpirySweepRevokesAndCancels(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	sealed, err := dataimport.SealCredential(dataimporttest.Key, []byte(f.cred))
	if err != nil {
		t.Fatal(err)
	}
	imp, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.site, Source: f.fake.Name, Kind: sourceid.KindOAuth,
		SourceAccountLabel: &f.label, EncryptedCredential: sealed})
	if err != nil {
		t.Fatal(err)
	}
	f.w.SweepExpiredForTest(ctx)
	if len(f.fake.Revoked()) != 0 || f.reload(t, imp.ID).Status != database.DataImportAwaitingProperty {
		t.Fatal("a connect inside its hour was swept")
	}

	if _, err := f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() - interval '1 minute' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	f.w.SweepExpiredForTest(ctx)

	got := f.reload(t, imp.ID)
	if got.Status != database.DataImportCancelled || got.ErrorCode == nil || *got.ErrorCode != dataimport.CodeExpired ||
		got.EncryptedCredential != nil || got.SourceAccountLabel != nil {
		t.Fatalf("expired connect: status %s code %v credential kept=%v label kept=%v",
			got.Status, got.ErrorCode, got.EncryptedCredential != nil, got.SourceAccountLabel != nil)
	}
	if q := dataimporttest.Queued(t, f.db, imp.ID); len(q) != 1 || q[0] != f.cred {
		t.Fatalf("the sweep must queue the credential once, queued %v", q)
	}
	f.fake.Drain(f.db)
	if revoked := f.fake.Revoked(); len(revoked) != 1 || string(revoked[0]) != f.cred {
		t.Fatalf("the drain must revoke the decrypted credential once, revoked %d", len(revoked))
	}
	if n := len(f.auditPayloads(t, dataimport.AuditExpired)); n != 1 {
		t.Fatalf("data_import_expired audit rows = %d, want 1", n)
	}
	// The site can import again.
	if _, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.site, Source: f.fake.Name, Kind: sourceid.KindOAuth}); err != nil {
		t.Fatalf("a site whose connect expired must be able to connect again: %v", err)
	}
}

func newLock(t *testing.T) (*distributed.Lock, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	l, err := distributed.NewLock(distributed.DefaultLockConfig(client))
	if err != nil {
		t.Fatal(err)
	}
	return l, mr
}

func (f *workerFixture) makeOldestDue(t *testing.T, id string) {
	t.Helper()
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET next_attempt_at = '2000-01-01 00:00:00Z' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

// The tick holds the named lock: a held lock means no work, and a finished tick releases it.
func TestDataImportWorkerTickHonoursTheLock(t *testing.T) {
	f := newWorkerFixture(t)
	lock, _ := newLock(t)
	ctx := context.Background()
	f.w = dataimport.NewWorker(f.db, lock, dataimport.NewRegistry(f.fake), dataimporttest.Key, importsOn())
	imp := f.seed(t, "daily")
	f.makeOldestDue(t, imp.ID)
	f.fake.Fetch = paged(map[string]int{"daily": 3}, 100)

	owner, err := lock.Acquire(ctx, dataimport.LockNameForTest, time.Minute)
	if err != nil || owner == "" {
		t.Fatalf("acquire: %q %v", owner, err)
	}
	f.w.TickForTest(ctx)
	if len(f.fake.Fetches()) != 0 {
		t.Fatal("a tick ran while another instance held the lock")
	}
	if err := lock.Release(ctx, dataimport.LockNameForTest, owner); err != nil {
		t.Fatal(err)
	}

	f.w.TickForTest(ctx)
	if got := f.reload(t, imp.ID); got.Status != database.DataImportCompleted {
		t.Fatalf("with the lock free the tick must run the import to completion, status %s", got.Status)
	}
	if held, err := lock.IsLocked(ctx, dataimport.LockNameForTest); err != nil || held {
		t.Fatalf("the tick must release its lock (held=%v, err=%v)", held, err)
	}
}

// 🔴 A worker whose lock renewal fails stops at once: another replica may hold the lock, so the
// step in flight is abandoned (not counted as the source's failure) and no further step starts.
func TestDataImportWorkerStopsWhenItLosesTheLock(t *testing.T) {
	f := newWorkerFixture(t)
	lock, mr := newLock(t)
	ctx := context.Background()
	f.w = dataimport.NewWorker(f.db, lock, dataimport.NewRegistry(f.fake), dataimporttest.Key, importsOn())
	f.w.SetLockTTLForTest(300 * time.Millisecond) // renewal every 100 ms
	imp := f.seed(t, "daily", "pages")
	f.makeOldestDue(t, imp.ID)

	f.fake.Fetch = func(ctx context.Context, _ dataimport.Job, _ dataimport.Step, _ int64) (*dataimport.StepResult, error) {
		// Another replica takes the lock over while this step is in flight.
		mr.Set("pulse:distributed:lock:"+dataimport.LockNameForTest, "someone-else")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return &dataimport.StepResult{Returned: 1, Exhausted: true}, nil
		}
	}
	start := time.Now()
	f.w.TickForTest(ctx)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the tick ran on for %v after losing its lock", elapsed)
	}
	if n := len(f.fake.Fetches()); n != 1 {
		t.Fatalf("fetches = %d, want exactly the one in flight when the lock was lost", n)
	}
	got := f.reload(t, imp.ID)
	if got.CursorStep != 0 || got.CursorOffset != 0 || got.Attempts != 0 || got.Status != database.DataImportPending {
		t.Fatalf("a lost lock must leave the import untouched: cursor (%d, %d) attempts %d status %s",
			got.CursorStep, got.CursorOffset, got.Attempts, got.Status)
	}
	if v, _ := mr.Get("pulse:distributed:lock:" + dataimport.LockNameForTest); v != "someone-else" {
		t.Fatalf("the worker released a lock it no longer owned: %q", v)
	}
}

// An import whose source has no adapter is an operator problem: parked, not failed.
func TestDataImportWorkerDefersAnImportWithNoAdapter(t *testing.T) {
	f := newWorkerFixture(t)
	imp := dataimporttest.SeedLiveImport(t, f.db, "unregistered-"+uuid.NewString()[:8], f.site, nil, f.cred)
	f.run(t, context.Background(), imp.ID)
	got := f.reload(t, imp.ID)
	if got.Status != database.DataImportWaiting || got.Attempts != 0 || got.ErrorCode != nil ||
		got.NextAttemptAt == nil || time.Until(*got.NextAttemptAt) < 50*time.Minute {
		t.Fatalf("no-adapter import: status %s attempts %d code %v next %v, want waiting ~1h out, not a failure",
			got.Status, got.Attempts, got.ErrorCode, got.NextAttemptAt)
	}
}

// 🔴 The data-import-disabled kill switch stops the stepping, never the hygiene: an abandoned connect
// is still expired, a queued credential is still revoked, and the gauges still report — so engaging
// the switch can neither strand a live grant nor hide the imports it stopped.
func TestDataImportWorkerWithImportsOffStillExpiresAndRevokes(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.w = dataimport.NewWorker(f.db, nil, dataimport.NewRegistry(f.fake), dataimporttest.Key, importsOff())

	pending := f.seed(t, "daily")
	f.makeOldestDue(t, pending.ID)

	other := dbtesting.SeedSite(t, f.db, f.org)
	sealedGrant, err := dataimport.SealCredential(dataimporttest.Key, []byte("grant-abandoned-connect"))
	if err != nil {
		t.Fatal(err)
	}
	connect, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: other.ID, Source: f.fake.Name, Kind: sourceid.KindOAuth, EncryptedCredential: sealedGrant})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() - interval '1 minute' WHERE id = $1`, connect.ID); err != nil {
		t.Fatal(err)
	}

	f.w.TickForTest(ctx)

	if n := len(f.fake.Fetches()); n != 0 {
		t.Fatalf("with imports off the worker fetched %d pages", n)
	}
	if got := f.reload(t, pending.ID); got.Status != database.DataImportPending || got.EncryptedCredential == nil {
		t.Fatalf("with imports off a pending import must be left alone: %s", got.Status)
	}
	if got := f.reload(t, connect.ID); got.Status != database.DataImportCancelled {
		t.Fatalf("with imports off an abandoned connect must still expire, status %s", got.Status)
	}
	if revoked := f.fake.Revoked(); len(revoked) != 1 || string(revoked[0]) != "grant-abandoned-connect" {
		t.Fatalf("with imports off the queued credential must still be revoked in the same tick, revoked %d", len(revoked))
	}
}

// 🔴 The kill switch is read on every tick, and it fails OPEN: a pod whose Unleash has not answered
// yet steps imports, and engaging the switch stops the very next tick, without a restart.
func TestDataImportWorkerFollowsTheKillSwitchEveryTick(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	flags := featurestest.New()
	flags.SetReady(false)
	f.w = dataimport.NewWorker(f.db, nil, dataimport.NewRegistry(f.fake), dataimporttest.Key, flags)

	first := f.seed(t, "daily")
	f.makeOldestDue(t, first.ID)
	f.w.TickForTest(ctx)
	stepped := len(f.fake.Fetches())
	if stepped == 0 {
		t.Fatal("before the rules loaded (fail open) the worker stepped nothing")
	}

	flags.SetReady(true)
	flags.Set(features.DataImportDisabled, true)
	// * A site holds one import (ErrDataImportExists), and the first completed in its tick, so the
	// * second goes on a sibling site of the same organization.
	second := dataimporttest.SeedLiveImport(t, f.db, f.fake.Name, dbtesting.SeedSite(t, f.db, f.org).ID, nil, f.cred, "daily")
	f.makeOldestDue(t, second.ID)
	f.w.TickForTest(ctx)
	if n := len(f.fake.Fetches()); n != stepped {
		t.Fatalf("with the switch engaged the next tick fetched %d more pages", n-stepped)
	}
	if got := f.reload(t, second.ID); got.Status != database.DataImportPending {
		t.Fatalf("with the switch engaged a due import must be left alone: %s", got.Status)
	}

	flags.Set(features.DataImportDisabled, false)
	f.w.TickForTest(ctx)
	if n := len(f.fake.Fetches()); n == stepped {
		t.Fatal("with the switch released the next tick stepped nothing")
	}
}

// An idle tick takes no lock: the lock logs every acquire and release at INFO, and ten-second
// ticks on two replicas turned that into ~26,000 lines a day of nothing (staging, 26-09-2026).
// A tick with work still takes it — the gate must not starve the sweep or the queue.
func TestDataImportWorkerIdleTickTakesNoLock(t *testing.T) {
	f := newWorkerFixture(t)
	lock, mr := newLock(t)
	ctx := context.Background()
	// A registry whose only source no other row uses, and imports off: the only work this worker
	// could see is an expired connect or a due revocation of that source.
	idle := &dataimporttest.Fake{Name: "idle-" + uuid.NewString()[:8]}
	f.w = dataimport.NewWorker(f.db, lock, dataimport.NewRegistry(idle), dataimporttest.Key, importsOff())

	// * The gate is estate-wide; assert the idle half only when no other test left an expired
	// * connect, or an abandoned upload, in this shared database.
	var others int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM data_imports
		WHERE (status = 'awaiting_property' AND expires_at <= now())
		   OR (kind IN ('upload_aggregate', 'upload_raw') AND status IN ('pending', 'running')
		       AND COALESCE(progressed_at, created_at) < now() - interval '24 hours')`).Scan(&others); err != nil {
		t.Fatal(err)
	}
	if others == 0 {
		before := mr.CommandCount()
		f.w.TickForTest(ctx)
		if got := mr.CommandCount() - before; got != 0 {
			t.Fatalf("idle tick sent %d Redis commands, want 0", got)
		}
	} else {
		t.Logf("skipping the idle half: %d expired connects from other tests share this database", others)
	}

	// Work appears: an expired connect. The next tick takes the lock and sweeps it.
	sealed, err := dataimport.SealCredential(dataimporttest.Key, []byte(f.cred))
	if err != nil {
		t.Fatal(err)
	}
	imp, err := f.db.CreateDataImport(ctx, database.NewDataImport{SiteID: f.site, Source: idle.Name, Kind: sourceid.KindOAuth,
		SourceAccountLabel: &f.label, EncryptedCredential: sealed})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() - interval '1 minute' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	before := mr.CommandCount()
	f.w.TickForTest(ctx)
	if mr.CommandCount() == before {
		t.Fatal("a tick with an expired connect must take the lock")
	}
	if got := f.reload(t, imp.ID).Status; got != database.DataImportCancelled {
		t.Fatalf("expired connect status = %q, want %q", got, database.DataImportCancelled)
	}
}

// seedUpload creates a Plausible upload on siteID over January 2025 in two parts, as the browser's
// create request would, and returns it pending.
func seedUpload(t *testing.T, db *database.Client, siteID string) *database.DataImport {
	t.Helper()
	imp, err := db.CreateUploadDataImport(context.Background(), database.NewUploadDataImport{
		SiteID: siteID, Source: sourceid.Plausible, SourceTimezone: "UTC", RangeStart: "2025-01-01", RangeEnd: "2025-01-31",
		Steps:  []database.UploadStep{{Start: "2025-01-01", End: "2025-01-31", Parts: 2}},
		Upload: []byte(`{"fingerprint":"` + strings.Repeat("0f", 32) + `","totals":{},"skipped":{},"visits_are_visitors":false}`),
	})
	if err != nil {
		t.Fatalf("create upload: %v", err)
	}
	return imp
}

// 🔑 GATE 1 (design §3.12b M2-b), through the worker itself: an organization holds a RUNNING upload
// and a due pull import on its other site. The tick steps the pull import — it is not starved — and
// never touches the upload: no fetch, no status change, next_attempt_at still NULL.
//
// MUTATION CHECK: drop the kind filter from ListDueDataImports' head and this goes red — the upload
// becomes the organization's head, the pull import is never fetched, and (reaching runImport) the
// upload would be parked as "waiting".
func TestDataImportWorkerNeverStepsAnUploadNorStarvesItsSibling(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.fake.Fetch = paged(map[string]int{"daily": 3}, 10)
	pull := f.seed(t, "daily")
	f.makeOldestDue(t, pull.ID)

	uploadSite := dbtesting.SeedSite(t, f.db, f.org)
	up := seedUpload(t, f.db, uploadSite.ID)
	if _, err := f.db.ApplyDataImportBatch(ctx, database.DataImportBatch{ImportID: up.ID, SiteID: up.SiteID,
		Fingerprint: strings.Repeat("0f", 32)}); err != nil {
		t.Fatalf("first batch: %v", err)
	}
	// * Started long before the pull import: the order that made an upload its organization's head.
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET created_at = '2000-01-01', started_at = '2000-01-01' WHERE id = $1`, up.ID); err != nil {
		t.Fatal(err)
	}
	before := f.reload(t, up.ID)

	f.w.StepDueForTest(ctx)

	if got := f.fake.Fetches(); len(got) == 0 {
		t.Fatal("the pull import was starved: the worker fetched nothing for it")
	}
	if got := f.reload(t, pull.ID); got.Status != database.DataImportCompleted {
		t.Fatalf("the pull import must run to completion, status %s", got.Status)
	}
	after := f.reload(t, up.ID)
	if after.Status != database.DataImportRunning || after.NextAttemptAt != nil || after.CursorStep != before.CursorStep ||
		after.CursorOffset != before.CursorOffset || !after.ProgressedAt.Equal(*before.ProgressedAt) || after.Attempts != 0 {
		t.Fatalf("the worker touched the upload: before %+v after %+v", before, after)
	}

	// * Handed an upload directly (a broken query), the worker still touches nothing.
	f.w.RunImportForTest(ctx, time.Now().Add(time.Minute), after)
	if again := f.reload(t, up.ID); again.Status != database.DataImportRunning || again.NextAttemptAt != nil {
		t.Fatalf("runImport must refuse an upload: %s %v", again.Status, again.NextAttemptAt)
	}
}

// An upload no batch reached for a day is failed as upload_abandoned by the ALWAYS-ON part of the
// tick — with the kill switch engaged too — with its rows kept, and audited; one that progressed
// recently is left alone.
func TestDataImportWorkerAbandonsAnIdleUploadWithImportsOff(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	f.w = dataimport.NewWorker(f.db, nil, dataimport.NewRegistry(f.fake), dataimporttest.Key, importsOff())

	idle := seedUpload(t, f.db, f.site)
	if _, err := f.db.ApplyDataImportBatch(ctx, database.DataImportBatch{ImportID: idle.ID, SiteID: idle.SiteID,
		Fingerprint: strings.Repeat("0f", 32), Rows: database.ImportedRows{Daily: []database.ImportedDaily{
			{Date: "2025-01-02", Visitors: 1, Visits: 1, Pageviews: 1}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - interval '25 hours' WHERE id = $1`, idle.ID); err != nil {
		t.Fatal(err)
	}
	fresh := seedUpload(t, f.db, dbtesting.SeedSite(t, f.db, f.org).ID)

	f.w.TickForTest(ctx)

	got := f.reload(t, idle.ID)
	if got.Status != database.DataImportFailed || got.ErrorCode == nil || *got.ErrorCode != dataimport.CodeUploadAbandoned {
		t.Fatalf("idle upload: %s %v, want failed/upload_abandoned", got.Status, got.ErrorCode)
	}
	if n := count(t, f.db, "imported_daily", idle.ID); n != 1 {
		t.Fatalf("an abandoned upload keeps its rows, has %d", n)
	}
	if got := f.reload(t, fresh.ID); got.Status != database.DataImportPending {
		t.Fatalf("an upload created just now must be left alone, status %s", got.Status)
	}
	payloads := f.auditPayloads(t, dataimport.AuditFailed)
	if len(payloads) != 1 || !strings.Contains(payloads[0], `"upload_abandoned"`) {
		t.Fatalf("data_import_failed audit rows = %v, want one naming upload_abandoned", payloads)
	}
}
