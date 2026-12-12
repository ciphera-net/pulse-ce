package dataimport_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// * M13's producer (design an internal note §3.10c,
// * PULSE-121), against a real Postgres: one test per M13-d row, the dedup keys, the audience with
// * its erased-starter fallback, and an engaged kill switch sending nothing. The produce is captured, never sent.

const notifyFrontend = "https://pulse.example.test"

type produced struct {
	org       string
	typ       notifications.NotificationType
	payload   map[string]any
	link      string
	label     string
	opts      messaging.ProduceOpts
	recipient []string
}

// capture is a ProduceFunc that records every produce and answers `fail` when set.
type capture struct {
	mu   sync.Mutex
	got  []produced
	fail error
}

func (c *capture) produce(_ context.Context, orgID string, typ notifications.NotificationType,
	payload json.RawMessage, linkURL, linkLabelKey *string, opts messaging.ProduceOpts) error {
	// * The chokepoint validates first; so does this, so a payload Iris would refuse fails here.
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return err
	}
	var p map[string]any
	_ = json.Unmarshal(payload, &p)
	var rs []string
	for _, s := range opts.Recipients {
		rs = append(rs, s.SubjectRef)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, produced{org: orgID, typ: typ, payload: p, link: *linkURL, label: *linkLabelKey, opts: opts, recipient: rs})
	return c.fail
}

// forImport is what was produced about one import (the sweeps are estate-wide on a shared DB).
func (c *capture) forImport(key string) []produced {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []produced
	for _, p := range c.got {
		if len(p.opts.DedupKey) >= len(key) && p.opts.DedupKey[:len(key)] == key {
			out = append(out, p)
		}
	}
	return out
}

type notifyFixture struct {
	db      *database.Client
	org     string
	site    *database.Site
	domain  string
	owner   string
	starter string // an admin
	admin   string // another admin
	fake    *dataimporttest.Fake
	cap     *capture
	n       *dataimport.Notifier
	w       *dataimport.Worker
}

// newNotifyFixture builds the producer with its kill switches clear (sending) or the import one
// engaged (not sending).
func newNotifyFixture(t *testing.T, sending bool) *notifyFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	dbtesting.SeedBuiltinRoles(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE organization_id = $1`, org) })
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	f := &notifyFixture{
		db: db, org: org, site: site, domain: "test-" + site.ID + ".example.com",
		owner:   dbtesting.SeedOrgMember(t, db, org, "owner"),
		starter: dbtesting.SeedOrgMember(t, db, org, "admin"),
		admin:   dbtesting.SeedOrgMember(t, db, org, "admin"),
		fake:    &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]},
		cap:     &capture{},
	}
	_ = dbtesting.SeedOrgMember(t, db, org, "member") // never addressed: no integrations.manage
	flags := featurestest.New()
	flags.Set(features.DataImportNotifyDisabled, !sending)
	f.n = dataimport.NewNotifierForTest(db, flags, notifyFrontend, f.cap.produce, nil)
	f.w = dataimport.NewWorker(db, nil, dataimport.NewRegistry(f.fake), dataimporttest.Key, importsOn()).WithNotifier(f.n)
	return f
}

// managers is the fallback audience, sorted as the query returns it.
func (f *notifyFixture) managers() []string {
	m := []string{f.owner, f.starter, f.admin}
	sort.Strings(m)
	return m
}

// pull seeds a pending pull import that f.starter connected, and so started.
func (f *notifyFixture) pull(t *testing.T) *database.DataImport {
	t.Helper()
	return dataimporttest.SeedLiveImport(t, f.db, f.fake.Name, f.site.ID, &f.starter, "1//refresh-"+uuid.NewString(), "daily")
}

func (f *notifyFixture) reload(t *testing.T, id string) *database.DataImport {
	t.Helper()
	imp, err := f.db.GetDataImport(context.Background(), id)
	if err != nil || imp == nil {
		t.Fatalf("reload %s: %v", id, err)
	}
	return imp
}

// runToTerminal steps the import once with the fake answering err (nil: every row in one page).
func (f *notifyFixture) run(t *testing.T, imp *database.DataImport, err error) *database.DataImport {
	t.Helper()
	f.fake.Fetch = func(context.Context, dataimport.Job, dataimport.Step, int64) (*dataimport.StepResult, error) {
		if err != nil {
			return nil, err
		}
		return &dataimport.StepResult{Returned: 1, Exhausted: true,
			Rows: database.ImportedRows{Daily: []database.ImportedDaily{{Date: "2025-01-05", Visitors: 1, Visits: 1, Pageviews: 1}}}}, nil
	}
	f.w.RunImportForTest(context.Background(), time.Now().Add(time.Minute), f.reload(t, imp.ID))
	return f.reload(t, imp.ID)
}

func counter(typ notifications.NotificationType, outcome string) float64 {
	return testutil.ToFloat64(metrics.DataImportNotifications.WithLabelValues(string(typ), outcome))
}

// ── M13-d, one test per row ──────────────────────────────────────────────────

// Row: pull completed → site_import_completed, to the starter, linking the site's Import tab.
func TestDataImportNotifyPullCompletedFires(t *testing.T) {
	f := newNotifyFixture(t, true)
	imp := f.pull(t)
	before := counter(notifications.SiteImportCompleted, "produced")

	if got := f.run(t, imp, nil); got.Status != database.DataImportCompleted {
		t.Fatalf("status %s, want completed", got.Status)
	}

	got := f.cap.forImport(dataimport.CompletedDedupKey(imp.ID))
	if len(got) != 1 {
		t.Fatalf("produced %d site_import_completed, want 1", len(got))
	}
	p := got[0]
	want := map[string]any{"domain": f.domain, "source": f.fake.Name, "source_name": f.fake.Name,
		"range_start": "2025-01-01", "range_end": "2025-01-31"}
	if p.typ != notifications.SiteImportCompleted || p.org != f.org || !reflect.DeepEqual(p.payload, want) {
		t.Fatalf("produced %s for %s with %v; want site_import_completed for %s with %v", p.typ, p.org, p.payload, f.org, want)
	}
	if !reflect.DeepEqual(p.recipient, []string{f.starter}) {
		t.Fatalf("recipients %v, want only the starter %s", p.recipient, f.starter)
	}
	if p.link != notifyFrontend+"/sites/"+f.site.ID+"/settings?tab=import" || p.label != "view_import" {
		t.Fatalf("link %q label %q; want the site's Import tab", p.link, p.label)
	}
	if p.opts.SiteID == nil || *p.opts.SiteID != f.site.ID {
		t.Fatalf("the produce must be scoped to the site, got %v", p.opts.SiteID)
	}
	if d := counter(notifications.SiteImportCompleted, "produced") - before; d != 1 {
		t.Fatalf("produced counter moved by %v, want 1", d)
	}
}

// Row: upload completed → none (Q-M13-2). The only caller that could reach Completed with an upload
// is guarded here too, so a future call site cannot mail an upload's completion.
func TestDataImportNotifyUploadCompletedDoesNotFire(t *testing.T) {
	f := newNotifyFixture(t, true)
	for _, kind := range []string{sourceid.KindUploadAggregate, sourceid.KindUploadRaw} {
		start, end := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 1, 31, 0, 0, 0, 0, time.UTC)
		imp := &database.DataImport{ID: uuid.NewString(), SiteID: f.site.ID, OrganizationID: &f.org, Source: sourceid.Plausible,
			Kind: kind, Status: database.DataImportCompleted, StartedByUserID: &f.starter, RangeStart: &start, RangeEnd: &end}
		f.n.Completed(context.Background(), imp)
		if got := f.cap.forImport("site_import_completed:" + imp.ID); len(got) != 0 {
			t.Fatalf("an upload's (%s) completion produced %d notifications, want none", kind, len(got))
		}
	}
}

// Rows: a pull import failed with reconnect_required (site not deleted), source_unavailable or
// user_metrics_disabled → site_import_stopped, carrying no part or parts.
func TestDataImportNotifyPullStopsFire(t *testing.T) {
	for _, code := range []string{dataimport.CodeReconnectRequired, dataimport.CodeSourceUnavailable, dataimport.CodeUserMetricsDisabled} {
		t.Run(code, func(t *testing.T) {
			f := newNotifyFixture(t, true)
			imp := f.pull(t)
			day := time.Date(2026, 9, 27, 22, 30, 0, 0, time.UTC) // already the 28th in Brussels
			f.n = dataimport.NewNotifierForTest(f.db, featurestest.New(), notifyFrontend, f.cap.produce, func() time.Time { return day })
			f.w.WithNotifier(f.n)

			got := f.run(t, imp, &dataimport.TerminalError{Code: code, Err: errors.New("source said no")})
			if got.Status != database.DataImportFailed || got.ErrorCode == nil || *got.ErrorCode != code {
				t.Fatalf("status %s code %v, want failed %s", got.Status, got.ErrorCode, code)
			}
			ps := f.cap.forImport(dataimport.StoppedDedupKey(imp.ID, code))
			if len(ps) != 1 {
				t.Fatalf("produced %d site_import_stopped, want 1", len(ps))
			}
			want := map[string]any{"domain": f.domain, "source": f.fake.Name, "source_name": f.fake.Name,
				"code": code, "stopped_on": "2026-09-28"}
			if ps[0].typ != notifications.SiteImportStopped || !reflect.DeepEqual(ps[0].payload, want) {
				t.Fatalf("produced %s %v, want site_import_stopped %v (the site's day, no part/parts)", ps[0].typ, ps[0].payload, want)
			}
			if !reflect.DeepEqual(ps[0].recipient, []string{f.starter}) {
				t.Fatalf("recipients %v, want the starter", ps[0].recipient)
			}
		})
	}
}

// Row: reconnect_required on a soft-deleted site → none (the deleter knows; "connect again" is false).
func TestDataImportNotifyReconnectOnADeletedSiteDoesNotFire(t *testing.T) {
	f := newNotifyFixture(t, true)
	imp := f.pull(t)
	if _, err := f.db.DB().Exec(`UPDATE sites SET deleted_at = now() WHERE id = $1`, f.site.ID); err != nil {
		t.Fatal(err)
	}
	before := counter(notifications.SiteImportStopped, "site_deleted")
	f.n.Stopped(context.Background(), f.reload(t, imp.ID), dataimport.CodeReconnectRequired)
	if got := f.cap.forImport("site_import_stopped:" + imp.ID); len(got) != 0 {
		t.Fatalf("a deleted site's reconnect_required produced %d, want none", len(got))
	}
	if d := counter(notifications.SiteImportStopped, "site_deleted") - before; d != 1 {
		t.Fatalf("site_deleted counter moved by %v, want 1", d)
	}
}

// Rows that send nothing: expired (Q-M13-3), quota_waiting, a customer's cancel/delete/reset (no
// code), and every other §3.8 code an adapter may end an import with.
func TestDataImportNotifyUntoldCausesDoNotFire(t *testing.T) {
	f := newNotifyFixture(t, true)

	// quota_waiting through the worker: a pause, not a stop.
	waiting := f.pull(t)
	if got := f.run(t, waiting, &dataimport.WaitError{Until: time.Now().Add(time.Hour), Reason: "quota"}); got.Status != database.DataImportWaiting {
		t.Fatalf("status %s, want waiting", got.Status)
	}
	if got := f.cap.forImport("site_import_"); len(got) != 0 {
		t.Fatalf("a quota wait produced %d, want none", len(got))
	}

	// expired through the sweep: a connect nobody confirmed.
	label := "x@example.com"
	site2 := dbtesting.SeedSite(t, f.db, f.org)
	conn, err := f.db.CreateDataImport(context.Background(), database.NewDataImport{SiteID: site2.ID, Source: f.fake.Name,
		Kind: sourceid.KindOAuth, ConnectedByUserID: &f.starter, SourceAccountLabel: &label, EncryptedCredential: []byte("sealed")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET expires_at = now() - interval '1 minute' WHERE id = $1`, conn.ID); err != nil {
		t.Fatal(err)
	}
	f.w.SweepExpiredForTest(context.Background())
	if got := f.reload(t, conn.ID); got.Status != database.DataImportCancelled {
		t.Fatalf("status %s, want cancelled (expired)", got.Status)
	}
	if got := f.cap.forImport("site_import_stopped:" + conn.ID); len(got) != 0 {
		t.Fatalf("an expiry produced %d, want none", len(got))
	}

	// Every other code, straight at the producer: none of them is one of M13-d's five.
	imp := f.reload(t, waiting.ID)
	for _, code := range []string{"", dataimport.CodeExpired, dataimport.CodeQuotaWaiting, dataimport.CodeDenied,
		dataimport.CodeNoRefreshToken, dataimport.CodeNoProperties, dataimport.CodeNoWebStream,
		dataimport.CodeNoDataInRange, dataimport.CodeNativeOverlap} {
		f.n.Stopped(context.Background(), imp, code)
	}
	if got := f.cap.forImport("site_import_"); len(got) != 0 {
		t.Fatalf("an untold cause produced %d, want none: %+v", len(got), got)
	}
}

// Row: upload_abandoned → site_import_stopped with part and parts, through the real sweep. Part and
// parts count STEPS, as the Import tab does (its status carries no per-step batch counts), so the
// email and the tab name the same number: here batch 6 of 7 is step 2 of 2. The day is when the
// upload last moved, on the site's calendar.
func TestDataImportNotifyAbandonedUploadFires(t *testing.T) {
	f := newNotifyFixture(t, true)
	ctx := context.Background()
	imp, err := f.db.CreateUploadDataImport(ctx, database.NewUploadDataImport{
		SiteID: f.site.ID, Source: sourceid.Plausible, SourceTimezone: "Europe/Brussels",
		RangeStart: "2025-01-01", RangeEnd: "2025-02-28",
		Steps:  []database.UploadStep{{Start: "2025-01-01", End: "2025-01-31", Parts: 4}, {Start: "2025-02-01", End: "2025-02-28", Parts: 3}},
		Upload: json.RawMessage(`{"fingerprint":"` + fingerprint() + `"}`), StartedByUserID: &f.starter,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Five batches in (all four of January, one of February), then 23:30 UTC three days ago, which is
	// already the next day in Brussels.
	var progressed time.Time
	if err := f.db.DB().QueryRow(`UPDATE data_imports SET status = 'running', cursor_step = 1, cursor_offset = 1,
		progressed_at = date_trunc('day', now() - interval '3 days') + interval '23 hours 30 minutes'
		WHERE id = $1 RETURNING progressed_at`, imp.ID).Scan(&progressed); err != nil {
		t.Fatal(err)
	}
	brussels, _ := time.LoadLocation("Europe/Brussels")
	wantDay := progressed.In(brussels).Format(time.DateOnly)
	if wantDay == progressed.UTC().Format(time.DateOnly) {
		t.Fatalf("the fixture must straddle midnight in Brussels, got %s", wantDay)
	}

	// The sweep is estate-wide and takes a batch per tick; run it until this upload is failed.
	for i := 0; i < 20 && f.reload(t, imp.ID).Status != database.DataImportFailed; i++ {
		f.w.SweepAbandonedUploadsForTest(ctx)
	}
	if got := f.reload(t, imp.ID); got.Status != database.DataImportFailed || *got.ErrorCode != dataimport.CodeUploadAbandoned {
		t.Fatalf("status %s, want failed upload_abandoned", got.Status)
	}
	ps := f.cap.forImport(dataimport.StoppedDedupKey(imp.ID, dataimport.CodeUploadAbandoned))
	if len(ps) != 1 {
		t.Fatalf("produced %d, want 1", len(ps))
	}
	want := map[string]any{"domain": f.domain, "source": sourceid.Plausible, "source_name": "Plausible",
		"code": dataimport.CodeUploadAbandoned, "stopped_on": wantDay, "part": float64(2), "parts": float64(2)}
	if !reflect.DeepEqual(ps[0].payload, want) {
		t.Fatalf("payload %v, want %v", ps[0].payload, want)
	}
	if !reflect.DeepEqual(ps[0].recipient, []string{f.starter}) {
		t.Fatalf("recipients %v, want the starter", ps[0].recipient)
	}
}

// Row: connector_erased → site_import_stopped, to the site's integrations.manage members, because
// the erased person was the starter too.
func TestDataImportNotifyConnectorErasedFiresToTheManagers(t *testing.T) {
	f := newNotifyFixture(t, true)
	ctx := context.Background()
	imp := f.pull(t)
	// The erasure saga removes the membership and tombstones the person before it severs.
	if _, err := f.db.DB().Exec(`DELETE FROM organization_members WHERE user_id = $1`, f.starter); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.DB().Exec(`INSERT INTO deleted_users (user_id) VALUES ($1)`, f.starter); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM deleted_users WHERE user_id = $1`, f.starter) })

	_, failed, err := f.db.SeverDataImportConnector(ctx, f.starter)
	if err != nil || !reflect.DeepEqual(failed, []string{imp.ID}) {
		t.Fatalf("sever failed %v, %v; want [%s]", failed, err, imp.ID)
	}
	f.n.StoppedByErasure(ctx, failed)

	ps := f.cap.forImport(dataimport.StoppedDedupKey(imp.ID, dataimport.CodeConnectorErased))
	if len(ps) != 1 {
		t.Fatalf("produced %d, want 1", len(ps))
	}
	want := []string{f.owner, f.admin}
	sort.Strings(want)
	if !reflect.DeepEqual(ps[0].recipient, want) {
		t.Fatalf("recipients %v, want the remaining managers %v (never the erased starter)", ps[0].recipient, want)
	}
	if ps[0].payload["code"] != dataimport.CodeConnectorErased {
		t.Fatalf("payload code %v", ps[0].payload["code"])
	}
}

// ── M13-e: dedup keys ────────────────────────────────────────────────────────

// The keys are permanent and carry nothing time-varying: the same import and cause always give the
// same key, so a retried produce, or a revived upload abandoned a second time, is one message.
func TestDataImportNotifyDedupKeysAreStable(t *testing.T) {
	id := "0b7c9f3e-2a41-4d7e-9a57-7c1a2b3c4d5e"
	if got := dataimport.CompletedDedupKey(id); got != "site_import_completed:"+id {
		t.Fatalf("completed key %q", got)
	}
	if got := dataimport.StoppedDedupKey(id, "upload_abandoned"); got != "site_import_stopped:"+id+":upload_abandoned" {
		t.Fatalf("stopped key %q", got)
	}
	if dataimport.StoppedDedupKey(id, "source_unavailable") == dataimport.StoppedDedupKey(id, "reconnect_required") {
		t.Fatal("two causes of one import must not share a key")
	}

	// A revived upload abandoned again, at a later instant, produces under the SAME key.
	f := newNotifyFixture(t, true)
	parts := 2
	step := json.RawMessage(`{"start":"2025-01-01","end":"2025-01-31","parts":2}`)
	imp := &database.DataImport{ID: uuid.NewString(), SiteID: f.site.ID, OrganizationID: &f.org, Source: sourceid.Plausible,
		Kind: sourceid.KindUploadAggregate, StartedByUserID: &f.starter, Plan: []json.RawMessage{step}, StepsTotal: &parts}
	first := time.Now().Add(-72 * time.Hour)
	imp.ProgressedAt = &first
	f.n.Stopped(context.Background(), imp, dataimport.CodeUploadAbandoned)
	later := time.Now().Add(-25 * time.Hour)
	imp.ProgressedAt, imp.CursorOffset = &later, 1
	f.n.Stopped(context.Background(), imp, dataimport.CodeUploadAbandoned)
	ps := f.cap.forImport("site_import_stopped:" + imp.ID)
	if len(ps) != 2 || ps[0].opts.DedupKey != ps[1].opts.DedupKey {
		t.Fatalf("two abandonments of one upload must share one key, got %d produces", len(ps))
	}
}

// ── M13-f: audience ──────────────────────────────────────────────────────────

// The starter, while they can act on the site's import; otherwise every member who can. The
// fallback covers an erased starter (NULL), one who left the workspace, and a pre-198 row.
func TestDataImportNotifyAudienceFallsBackWhenTheStarterIsGone(t *testing.T) {
	f := newNotifyFixture(t, true)
	ctx := context.Background()
	start, end := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 1, 31, 0, 0, 0, 0, time.UTC)
	mk := func(starter *string) *database.DataImport {
		return &database.DataImport{ID: uuid.NewString(), SiteID: f.site.ID, OrganizationID: &f.org, Source: sourceid.Matomo,
			Kind: sourceid.KindAPIKey, StartedByUserID: starter, RangeStart: &start, RangeEnd: &end}
	}
	recipients := func(imp *database.DataImport) []string {
		f.n.Completed(ctx, imp)
		ps := f.cap.forImport(dataimport.CompletedDedupKey(imp.ID))
		if len(ps) != 1 {
			t.Fatalf("produced %d, want 1", len(ps))
		}
		return ps[0].recipient
	}

	if got := recipients(mk(&f.starter)); !reflect.DeepEqual(got, []string{f.starter}) {
		t.Fatalf("a present starter: %v, want only them", got)
	}
	if got := recipients(mk(nil)); !reflect.DeepEqual(got, f.managers()) {
		t.Fatalf("an erased (NULL) starter: %v, want the managers %v", got, f.managers())
	}
	stranger := uuid.NewString() // left the workspace, or never in it
	if got := recipients(mk(&stranger)); !reflect.DeepEqual(got, f.managers()) {
		t.Fatalf("a starter no longer in the workspace: %v, want the managers %v", got, f.managers())
	}

	// Nobody left who can act: nothing is produced (an empty list would fan out to everyone).
	lone := newNotifyFixture(t, true)
	if _, err := lone.db.DB().Exec(`DELETE FROM organization_members WHERE organization_id = $1`, lone.org); err != nil {
		t.Fatal(err)
	}
	before := counter(notifications.SiteImportCompleted, "no_audience")
	orphan := &database.DataImport{ID: uuid.NewString(), SiteID: lone.site.ID, OrganizationID: &lone.org, Source: sourceid.Matomo,
		Kind: sourceid.KindAPIKey, RangeStart: &start, RangeEnd: &end}
	lone.n.Completed(ctx, orphan)
	if got := lone.cap.forImport(dataimport.CompletedDedupKey(orphan.ID)); len(got) != 0 {
		t.Fatalf("no audience must produce nothing, produced %d", len(got))
	}
	if d := counter(notifications.SiteImportCompleted, "no_audience") - before; d != 1 {
		t.Fatalf("no_audience moved by %v, want 1", d)
	}
}

// ── Shadow, and failure isolation ────────────────────────────────────────────

// 🔴 While data-import-notify-disabled or the customer-email-disabled umbrella is engaged, or before
// the rules have loaded, a candidate is counted skipped_disabled and nothing is handed to Iris; the
// import's own transition is untouched.
func TestDataImportNotifyKillSwitchSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*featurestest.Fake)
	}{
		{"own switch", func(f *featurestest.Fake) { f.Set(features.DataImportNotifyDisabled, true) }},
		{"umbrella", func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }},
		{"rules not loaded", func(f *featurestest.Fake) { f.SetReady(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNotifyFixture(t, true)
			flags := featurestest.New()
			tc.set(flags)
			f.n = dataimport.NewNotifierForTest(f.db, flags, notifyFrontend, f.cap.produce, nil)
			f.w = dataimport.NewWorker(f.db, nil, dataimport.NewRegistry(f.fake), dataimporttest.Key, importsOn()).WithNotifier(f.n)
			imp := f.pull(t)
			before := counter(notifications.SiteImportCompleted, "skipped_disabled")
			if got := f.run(t, imp, nil); got.Status != database.DataImportCompleted {
				t.Fatalf("status %s, want completed", got.Status)
			}
			if got := f.cap.forImport("site_import_"); len(got) != 0 {
				t.Fatalf("with the switch engaged %d were produced, want none", len(got))
			}
			if d := counter(notifications.SiteImportCompleted, "skipped_disabled") - before; d != 1 {
				t.Fatalf("skipped_disabled moved by %v, want 1 (the candidate is still counted)", d)
			}
		})
	}
}

// 🔴 A refused produce never fails or rolls back the transition: the import stays completed, its
// audit row is written, and the refusal is counted.
func TestDataImportNotifyFailureLeavesTheImportAlone(t *testing.T) {
	f := newNotifyFixture(t, true)
	f.cap.fail = errors.New("iris said 422")
	imp := f.pull(t)
	before := counter(notifications.SiteImportCompleted, "error")
	got := f.run(t, imp, nil)
	if got.Status != database.DataImportCompleted || got.FinishedAt == nil {
		t.Fatalf("status %s finished %v, want completed", got.Status, got.FinishedAt)
	}
	if d := counter(notifications.SiteImportCompleted, "error") - before; d != 1 {
		t.Fatalf("error counter moved by %v, want 1", d)
	}
	var audits int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = $2`,
		f.org, dataimport.AuditCompleted).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("completed audit rows = %d (%v), want 1", audits, err)
	}
}

func fingerprint() string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}
