package api

// Uploaded imports through their routes (PULSE-107; design
// an internal note §3.12b): the M2-r wire contract, the batch
// semantics (gate 2), the pipeline's route-level stages (gate 3) and the flag (gate 7), against a real
// Postgres. Integration tests: they self-skip without TEST_DATABASE_URL via dbtesting.OpenDB.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/geoip"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// TestMain, for the WHOLE package: it builds the geo package's place-name index from its fixture
// MMDB before any test runs, as main does at boot (PULSE-113, M6-j). An uploaded Plausible region or
// city resolves through it, and waiting on an index no one started would panic. The fixture holds
// documentation ranges only: "BE-VOV" is "Test Region VOV", GeoNames id 2797656 is "Testville". It
// does not load the fixture into geoip's Lookup reader, which native-ingest tests expect empty.
func TestMain(m *testing.M) {
	const fixture = "../geoip/testdata/fixture.mmdb"
	geoip.StartPlaceIndexBuild(fixture, "")
	if geoip.WaitForPlaceIndex() == nil {
		fmt.Fprintln(os.Stderr, "api: the place-name index did not build from "+fixture)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

var testPrint = strings.Repeat("5e", 32)

type uploadFixture struct {
	db     *database.Client
	org    string
	site   *database.Site
	admin  string // holds integrations.manage
	viewer string // a member without it
	router *gin.Engine
}

// seedRoleMember adds userID to org under a role granting perms.
func seedRoleMember(t *testing.T, db *database.Client, org, slug string, perms ...string) string {
	t.Helper()
	user, role := uuid.NewString(), uuid.NewString()
	if perms == nil {
		perms = []string{} // * NOT NULL: a role with no permission is an empty array
	}
	if _, err := db.DB().Exec(`INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions)
		VALUES ($1, $2, $3, $3, FALSE, $4)`, role, org, slug, pq.Array(perms)); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	if _, err := db.DB().Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at) VALUES ($1, $2, $3, now())`,
		user, org, role); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM organization_members WHERE user_id = $1`, user)
		_, _ = db.DB().Exec(`DELETE FROM organization_roles WHERE id = $1`, role)
	})
	return user
}

func newUploadFixture(t *testing.T) *uploadFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC', collect_page_paths = true,
		collect_referrers = true, collect_device_info = true, collect_geo_data = 'full', collect_screen_resolution = true,
		collect_audience_data = true WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	dbtesting.SetSiteRetention(t, db, site.ID, 24)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	f := &uploadFixture{db: db, org: org, site: site,
		admin:  seedRoleMember(t, db, org, "importer-"+uuid.NewString()[:6], string(permissions.IntegrationsManage)),
		viewer: seedRoleMember(t, db, org, "viewer-"+uuid.NewString()[:6])}
	f.router = f.routerAs(t, f.admin)
	return f
}

// routerAs is the upload surface behind the context the session chain sets, with the global body cap
// and the JSON content-type check in front, as in production.
//
// 🔴 PULSE-94 Phase 7: "roleID" is resolved and set here explicitly. It used
// to come from RequirePermission's own Path 2 (a DB lookup by
// organizationID+userID) whenever a test set organizationID directly like
// this instead of going through ResolveTeam — Path 2 is deleted along with
// Path 3, so Path 1 (the "roleID" context key) is now the ONLY path, and a
// fixture that bypasses ResolveTeam has to set it itself, the same fact
// ResolveTeam would have resolved from the X-Pulse-Team header.
func (f *uploadFixture) routerAs(t *testing.T, user string) *gin.Engine {
	t.Helper()
	roleID, err := f.db.GetMemberRoleID(context.Background(), f.org, user)
	if err != nil {
		t.Fatalf("resolve role id for %s in %s: %v", user, f.org, err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(BodyLimitMiddleware())
	g := r.Group("/api/v1")
	g.Use(func(c *gin.Context) {
		c.Set("organizationID", f.org)
		c.Set("userID", user)
		c.Set(ctxRoleID, roleID)
		c.Next()
	})
	g.Use(RequireJSONContentType())
	if !MountDataImportSurface(g, &config.Config{EncryptionKey: pullTestKey}, featurestest.New(), f.db, nil, permissions.NewResolver(f.db), dataimport.NewRegistry()) {
		t.Fatal("the surface did not mount")
	}
	return r
}

func send(r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	return sendCtx(context.Background(), r, method, path, body)
}

// uploadSetupCtx is the request context of a FIXTURE request (create, the import a test then
// exercises): a test-only floor on every query's own deadline (database.WithRelaxedDeadline). The
// requests a test asserts on still go through send, under the production deadlines.
//
// WHY (11-10-2026, test/integration on PR pipeline 2654): CreateUploadDataImport's INSERT and its
// read-back share one FastQueryTimeout (3 s). On a CI node running several pipelines the shared
// Postgres was CPU-starved (the neighbouring dashboard tests' statements were being cancelled at
// the same minute), the fixture's create in TestDataImportUploadCreateRefusals ran past 3 s, the
// handler answered 500 "create upload import: context deadline exceeded", and the test failed on
// its setup before it reached the refusal it exists to check.
func uploadSetupCtx() context.Context {
	return database.WithRelaxedDeadline(context.Background(), 30*time.Second)
}

func sendCtx(ctx context.Context, r *gin.Engine, method, path string, body any) *httptest.ResponseRecorder {
	var buf []byte
	switch b := body.(type) {
	case nil:
	case []byte:
		buf = b
	case string:
		buf = []byte(b)
	default:
		buf, _ = json.Marshal(b)
	}
	req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func uploadBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %d %q: %v", w.Code, w.Body.String(), err)
	}
	return out
}

// ago is the UTC day n days before today.
func ago(n int) string { return time.Now().UTC().AddDate(0, 0, -n).Format(time.DateOnly) }

// createBody is a Plausible create request: step 0 is 60..46 days ago in two parts, step 1 is
// 45..31 days ago in one.
func createBody() map[string]any {
	return map[string]any{
		"source": "plausible", "source_timezone": "UTC", "range_start": ago(60), "range_end": ago(31),
		"plan":        []map[string]any{{"start": ago(60), "end": ago(46), "parts": 2}, {"start": ago(45), "end": ago(31), "parts": 1}},
		"fingerprint": testPrint,
		"totals":      map[string]any{"rows": map[string]any{"daily": 30, "monthly": 0, "dimensions": 12, "acquisition": 3}, "visitors": 120, "pageviews": 300},
		"skipped":     map[string]any{"bot_row": 3}, "visits_are_visitors": false,
	}
}

func (f *uploadFixture) path(suffix string) string {
	return "/api/v1/sites/" + f.site.ID + "/data-imports" + suffix
}

func (f *uploadFixture) create(t *testing.T) string {
	t.Helper()
	w := sendCtx(uploadSetupCtx(), f.router, http.MethodPost, f.path(""), createBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	return uploadBody(t, w)["id"].(string)
}

func batchBody(step, part int, rows map[string]any) map[string]any {
	return map[string]any{"step": step, "part": part, "fingerprint": testPrint, "rows": rows}
}

func dailyRows(days ...string) map[string]any {
	var out []map[string]any
	for _, d := range days {
		out = append(out, map[string]any{"date": d, "visitors": 2, "visits": 3, "pageviews": 5, "src_bounces": 1, "src_engagement_seconds": nil})
	}
	return map[string]any{"daily": out}
}

func (f *uploadFixture) count(t *testing.T, table, importID string) int {
	t.Helper()
	var n int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM `+table+` WHERE import_id = $1`, importID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *uploadFixture) audits(t *testing.T, action string) []string {
	t.Helper()
	rows, err := f.db.DB().Query(`SELECT payload::text FROM org_audit_log WHERE org_id = $1 AND action = $2`, f.org, action)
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
		out = append(out, p)
	}
	return out
}

// 🔑 GATE 2 through the routes: create, apply, a retry is a no-op, out of order is 409, a duplicate
// key is refused, a different file is refused, the last part completes the import and sets
// import_through, and the status object says so at every point.
func TestDataImportUploadBatchSemantics(t *testing.T) {
	f := newUploadFixture(t)

	w := send(f.router, http.MethodGet, f.path("/upload-window?source=plausible"), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("upload-window = %d %s", w.Code, w.Body.String())
	}
	win := uploadBody(t, w)
	wantDomain := "test-" + f.site.ID + ".example.com" // dbtesting.SeedSite's stored (already-ASCII, lower-case) domain
	if win["allowed_through"] != ago(1) || win["allowed_from"] == nil || win["existing_import"] != nil ||
		win["kind"] != "upload_aggregate" || win["site_domain"] != wantDomain ||
		win["site_timezone"] != "UTC" || win["source_timezone"] != "UTC" ||
		win["collect"].(map[string]any)["geo_data"] != "full" {
		t.Fatalf("upload-window = %v", win)
	}

	w = send(f.router, http.MethodPost, f.path(""), createBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	st := uploadBody(t, w)
	id := st["id"].(string)
	if st["status"] != "pending" || st["kind"] != "upload_aggregate" || st["fingerprint"] != testPrint || st["steps_total"] != float64(2) ||
		st["range_start"] != ago(60) || st["range_end"] != ago(31) || st["source_timezone"] != "UTC" || st["import_through"] != nil ||
		st["started_at"] != nil || st["visits_are_visitors"] != false ||
		fmt.Sprint(st["cursor"]) != "map[part:0 step:0]" ||
		fmt.Sprint(st["skipped"]) != "map[browser:map[bot_row:3] server:map[]]" ||
		st["totals"].(map[string]any)["visitors"] != float64(120) {
		t.Fatalf("created status object = %v", st)
	}
	if got := f.audits(t, "data_import_started"); len(got) != 1 || !strings.Contains(got[0], `"source": "plausible"`) {
		t.Fatalf("data_import_started = %v", got)
	}

	batches := f.path("/" + id + "/batches")
	w = send(f.router, http.MethodPost, batches, batchBody(0, 0, dailyRows(ago(60), ago(59))))
	body := uploadBody(t, w)
	if w.Code != http.StatusOK || body["status"] != "running" || fmt.Sprint(body["next"]) != "map[part:1 step:0]" ||
		fmt.Sprint(body["applied"]) != "map[acquisition:0 daily:2 dimensions:0 monthly:0]" || fmt.Sprint(body["skipped"]) != "map[]" {
		t.Fatalf("batch (0,0) = %d %v", w.Code, body)
	}

	// * A retry below the cursor writes nothing, and says where to go next.
	w = send(f.router, http.MethodPost, batches, batchBody(0, 0, dailyRows(ago(58))))
	body = uploadBody(t, w)
	if w.Code != http.StatusOK || body["already_applied"] != true || fmt.Sprint(body["next"]) != "map[part:1 step:0]" || body["status"] != "running" {
		t.Fatalf("replay = %d %v", w.Code, body)
	}
	if n := f.count(t, "imported_daily", id); n != 2 {
		t.Fatalf("a replay wrote: %d daily rows, want 2", n)
	}

	// * Above the cursor: 409 with the expected cursor.
	w = send(f.router, http.MethodPost, batches, batchBody(1, 0, dailyRows(ago(45))))
	body = uploadBody(t, w)
	if w.Code != http.StatusConflict || body["code"] != "batch_out_of_order" || fmt.Sprint(body["expected"]) != "map[part:1 step:0]" {
		t.Fatalf("out of order = %d %v", w.Code, body)
	}

	// * A key twice in one batch, and a different file's batch, are refused before anything is written.
	w = send(f.router, http.MethodPost, batches, batchBody(0, 1, dailyRows(ago(50), ago(50))))
	body = uploadBody(t, w)
	if w.Code != http.StatusUnprocessableEntity || body["code"] != "duplicate_row" || body["table"] != "daily" || body["index"] != float64(1) {
		t.Fatalf("duplicate = %d %v", w.Code, body)
	}
	other := batchBody(0, 1, dailyRows(ago(50)))
	other["fingerprint"] = strings.Repeat("0", 64)
	if w = send(f.router, http.MethodPost, batches, other); w.Code != http.StatusConflict || uploadBody(t, w)["code"] != "plan_mismatch" {
		t.Fatalf("different file = %d %s", w.Code, w.Body.String())
	}
	// * A row dated outside this step's window is a client bug: the batch is refused.
	w = send(f.router, http.MethodPost, batches, batchBody(0, 1, dailyRows(ago(40))))
	if body = uploadBody(t, w); w.Code != http.StatusUnprocessableEntity || body["code"] != "row_outside_step" || body["table"] != "daily" {
		t.Fatalf("row outside the step = %d %v", w.Code, body)
	}
	if n := f.count(t, "imported_daily", id); n != 2 {
		t.Fatalf("a refused batch wrote: %d daily rows", n)
	}

	if w = send(f.router, http.MethodPost, batches, batchBody(0, 1, dailyRows(ago(50)))); w.Code != http.StatusOK {
		t.Fatalf("batch (0,1) = %d %s", w.Code, w.Body.String())
	}
	st = uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil))
	if st["status"] != "running" || fmt.Sprint(st["cursor"]) != "map[part:0 step:1]" || st["started_at"] == nil || st["progressed_at"] == nil {
		t.Fatalf("status mid-way = %v", st)
	}

	// * The last part completes the import and makes the whole range visible.
	w = send(f.router, http.MethodPost, batches, batchBody(1, 0, dailyRows(ago(31))))
	body = uploadBody(t, w)
	if w.Code != http.StatusOK || body["status"] != "completed" || body["next"] != nil {
		t.Fatalf("last batch = %d %v", w.Code, body)
	}
	st = uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil))
	if st["status"] != "completed" || st["import_through"] != ago(31) || st["finished_at"] == nil {
		t.Fatalf("completed status = %v", st)
	}
	if got := f.audits(t, "data_import_completed"); len(got) != 1 {
		t.Fatalf("data_import_completed audit rows = %d", len(got))
	}
	// * A late retry of any batch is still a no-op.
	w = send(f.router, http.MethodPost, batches, batchBody(0, 0, dailyRows(ago(60))))
	if body = uploadBody(t, w); w.Code != http.StatusOK || body["already_applied"] != true || body["next"] != nil || body["status"] != "completed" {
		t.Fatalf("replay after completion = %d %v", w.Code, body)
	}
}

// 🔑 M9-j′: `site_domain` is the site's stored sites.domain, lower-cased — an internationalised
// domain is stored as its ASCII/punycode form (internal/database/sites.go, IDN work #526/#531), so a
// site whose domain was recorded in mixed case still answers the lower-cased ASCII form, never a
// re-decoded Unicode label. This also pins the field name and asserts every other key on the
// response is unchanged (additive-only, M9-j′'s "otherwise byte-identical" contract).
func TestDataImportUploadWindowSiteDomainIsStoredAsciiLowerCased(t *testing.T) {
	f := newUploadFixture(t)

	// * münchen.de, as idna.Lookup.ToASCII actually encodes it (verified: xn--mnchen-3ya.de). Written
	// * in mixed case directly, bypassing CreateSiteHandler's own lower-casing, so the assertion
	// * exercises this handler's own lower-casing rather than relying on write-time normalisation.
	const mixedCaseASCII = "XN--Mnchen-3ya.De"
	if _, err := f.db.DB().Exec(`UPDATE sites SET domain = $1 WHERE id = $2`, mixedCaseASCII, f.site.ID); err != nil {
		t.Fatalf("seed IDN domain: %v", err)
	}

	w := send(f.router, http.MethodGet, f.path("/upload-window?source=plausible"), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("upload-window = %d %s", w.Code, w.Body.String())
	}
	win := uploadBody(t, w)
	if win["site_domain"] != "xn--mnchen-3ya.de" {
		t.Fatalf("site_domain = %v, want the stored ASCII form lower-cased", win["site_domain"])
	}
	// * Every other key is exactly what TestDataImportUploadBatchSemantics asserts for a plain
	// * (non-IDN) domain — site_domain is additive, nothing else moved.
	if win["allowed_through"] != ago(1) || win["allowed_from"] == nil || win["existing_import"] != nil ||
		win["kind"] != "upload_aggregate" || win["site_timezone"] != "UTC" || win["source_timezone"] != "UTC" ||
		win["collect"].(map[string]any)["geo_data"] != "full" {
		t.Fatalf("upload-window (IDN site) = %v", win)
	}
	wantKeys := []string{"source", "kind", "site_domain", "site_timezone", "source_timezone",
		"allowed_from", "allowed_through", "collect", "existing_import"}
	if len(win) != len(wantKeys) {
		t.Fatalf("upload-window has %d keys, want %d: %v", len(win), len(wantKeys), win)
	}
	for _, k := range wantKeys {
		if _, ok := win[k]; !ok {
			t.Fatalf("upload-window is missing key %q: %v", k, win)
		}
	}
}

// The same batch from two tabs at once applies once: the loser's write is refused by the cursor guard
// and re-judged as a replay.
func TestDataImportUploadConcurrentBatchesApplyOnce(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	var wg sync.WaitGroup
	codes := make([]int, 6)
	replays := make([]bool, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := send(f.router, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, dailyRows(ago(60))))
			codes[i] = w.Code
			var b map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &b)
			replays[i] = b["already_applied"] == true
		}(i)
	}
	wg.Wait()
	applied := 0
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("request %d = %d", i, c)
		}
		if !replays[i] {
			applied++
		}
	}
	if applied != 1 {
		t.Fatalf("%d requests applied the batch, want exactly 1", applied)
	}
	var visitors int
	if err := f.db.DB().QueryRow(`SELECT visitors FROM imported_daily WHERE import_id = $1`, id).Scan(&visitors); err != nil || visitors != 2 {
		t.Fatalf("visitors = %d (%v): counted more than once", visitors, err)
	}
}

// 🔑 GATE 2's resume: after a closed tab the browser reads the cursor; a different file is refused;
// an upload abandoned at 24 hours keeps its rows as partial history, and the next batch revives it.
func TestDataImportUploadResumesAfterAbandonment(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	batches := f.path("/" + id + "/batches")
	if w := send(f.router, http.MethodPost, batches, batchBody(0, 0, dailyRows(ago(60)))); w.Code != http.StatusOK {
		t.Fatalf("batch = %d %s", w.Code, w.Body.String())
	}
	if w := send(f.router, http.MethodPost, batches, batchBody(0, 1, dailyRows(ago(50)))); w.Code != http.StatusOK {
		t.Fatalf("batch = %d %s", w.Code, w.Body.String())
	}
	if _, err := f.db.DB().Exec(`UPDATE data_imports SET progressed_at = now() - interval '25 hours' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AbandonUploadDataImport(t.Context(), id); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	st := uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil))
	if st["status"] != "failed" || st["error_code"] != "upload_abandoned" || fmt.Sprint(st["cursor"]) != "map[part:0 step:1]" ||
		st["import_through"] != ago(46) {
		t.Fatalf("abandoned status = %v (step 0 whole: import_through the day before step 1)", st)
	}
	other := batchBody(1, 0, dailyRows(ago(40)))
	other["fingerprint"] = strings.Repeat("1", 64)
	if w := send(f.router, http.MethodPost, batches, other); w.Code != http.StatusConflict || uploadBody(t, w)["code"] != "plan_mismatch" {
		t.Fatalf("a different file must not resume: %d %s", w.Code, w.Body.String())
	}
	w := send(f.router, http.MethodPost, batches, batchBody(1, 0, dailyRows(ago(40))))
	if body := uploadBody(t, w); w.Code != http.StatusOK || body["status"] != "completed" {
		t.Fatalf("resume = %d %v", w.Code, body)
	}
	if n := f.count(t, "imported_daily", id); n != 3 {
		t.Fatalf("rows after the resume = %d, want 3", n)
	}

	// * Any other failure is final: import_not_active.
	g := newUploadFixture(t)
	gid := g.create(t)
	if err := g.db.FailDataImport(t.Context(), gid, "source_unavailable"); err != nil {
		t.Fatal(err)
	}
	if w := send(g.router, http.MethodPost, g.path("/"+gid+"/batches"), batchBody(0, 0, dailyRows(ago(60)))); w.Code != http.StatusConflict ||
		uploadBody(t, w)["code"] != "import_not_active" {
		t.Fatalf("a failed import = %d %s", w.Code, w.Body.String())
	}
}

// 🔴 EVERY :importId LOOKUP IS SITE-SCOPED (M2-f). Another site's import id — in the same workspace,
// which the membership check lets through — answers 404 on every route, and nothing is written to it.
//
// MUTATION CHECK: resolve :importId with GetDataImport(ctx, id) in siteUploadImport and this goes red.
func TestDataImportUploadRoutesAreSiteScoped(t *testing.T) {
	f := newUploadFixture(t)
	victim := dbtesting.SeedSite(t, f.db, f.org)
	imp, err := f.db.CreateUploadDataImport(t.Context(), database.NewUploadDataImport{SiteID: victim.ID, Source: "plausible",
		SourceTimezone: "UTC", RangeStart: ago(60), RangeEnd: ago(31),
		Steps:  []database.UploadStep{{Start: ago(60), End: ago(31), Parts: 1}},
		Upload: json.RawMessage(`{"fingerprint":"` + testPrint + `","totals":{},"skipped":{},"visits_are_visitors":false}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, f.path("/" + imp.ID), nil},
		{http.MethodPost, f.path("/" + imp.ID + "/batches"), batchBody(0, 0, dailyRows(ago(60)))},
		{http.MethodDelete, f.path("/" + imp.ID), nil},
		{http.MethodGet, f.path("/" + uuid.NewString()), nil},
		{http.MethodGet, f.path("/not-a-uuid"), nil},
	} {
		w := send(f.router, c.method, c.path, c.body)
		if w.Code != http.StatusNotFound || uploadBody(t, w)["code"] != "not_found" {
			t.Errorf("%s %s = %d %s, want 404 not_found", c.method, c.path, w.Code, w.Body.String())
		}
	}
	got, err := f.db.GetDataImport(t.Context(), imp.ID)
	if err != nil || got.Status != database.DataImportPending || got.CursorOffset != 0 {
		t.Fatalf("another site's import was touched: %+v %v", got, err)
	}
	if n := f.count(t, "imported_daily", imp.ID); n != 0 {
		t.Fatalf("another site's import took %d rows", n)
	}

	// * A pull import is not an upload: the upload routes do not serve it either.
	pull, err := f.db.CreateDataImport(t.Context(), database.NewDataImport{SiteID: f.site.ID, Source: "ga4"})
	if err != nil {
		t.Fatal(err)
	}
	if w := send(f.router, http.MethodGet, f.path("/"+pull.ID), nil); w.Code != http.StatusNotFound {
		t.Fatalf("a pull import through the upload route = %d", w.Code)
	}
}

// A soft-deleted site takes no new history: through its 7-day restore window every upload route
// answers it as a site that does not exist — as native ingest does — and nothing is written or
// cancelled; restored, it has its import back. The red team (PULSE-107) had a batch write into a
// deleted site's import: verifySiteOwnership does not filter deleted_at.
//
// MUTATION CHECK: drop the DeletedAt check from importSite and this goes red.
func TestDataImportUploadSoftDeletedSiteHasNoSurface(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	if err := f.db.SoftDeleteSite(t.Context(), f.site.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, f.path("/upload-window?source=plausible"), nil},
		{http.MethodPost, f.path(""), createBody()},
		{http.MethodPost, f.path("/" + id + "/batches"), batchBody(0, 0, dailyRows(ago(60)))},
		{http.MethodGet, f.path("/" + id), nil},
		{http.MethodDelete, f.path("/" + id), nil},
	} {
		w := send(f.router, c.method, c.path, c.body)
		if w.Code != http.StatusNotFound || uploadBody(t, w)["error"] != "Site not found" {
			t.Errorf("%s %s on a deleted site = %d %s, want 404 Site not found", c.method, c.path, w.Code, w.Body.String())
		}
	}
	if n := f.count(t, "imported_daily", id); n != 0 {
		t.Fatalf("a deleted site's import took %d rows", n)
	}
	got, err := f.db.GetDataImport(t.Context(), id)
	if err != nil || got.Status != database.DataImportPending || got.CursorOffset != 0 {
		t.Fatalf("a deleted site's import was touched: %+v %v", got, err)
	}

	if err := f.db.RestoreSite(t.Context(), f.site.ID); err != nil {
		t.Fatal(err)
	}
	if w := send(f.router, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, dailyRows(ago(60)))); w.Code != http.StatusOK {
		t.Fatalf("a batch after the restore = %d %s", w.Code, w.Body.String())
	}
}

// Writes need integrations.manage; the window and the status are for any member (§3.9).
func TestDataImportUploadWritesNeedIntegrationsManage(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	viewer := f.routerAs(t, f.viewer)
	for _, c := range []struct {
		method, path string
		body         any
		want         int
	}{
		{http.MethodPost, f.path(""), createBody(), http.StatusForbidden},
		{http.MethodPost, f.path("/" + id + "/batches"), batchBody(0, 0, dailyRows(ago(60))), http.StatusForbidden},
		{http.MethodDelete, f.path("/" + id), nil, http.StatusForbidden},
		{http.MethodGet, f.path("/" + id), nil, http.StatusOK},
		{http.MethodGet, f.path("/upload-window?source=plausible"), nil, http.StatusOK},
	} {
		if w := send(viewer, c.method, c.path, c.body); w.Code != c.want {
			t.Errorf("viewer %s %s = %d, want %d", c.method, c.path, w.Code, c.want)
		}
	}
	if n := f.count(t, "imported_daily", id); n != 0 {
		t.Fatal("a viewer's batch was written")
	}
}

// The create request's refusals, each with its code and extras (M2-h, M2-r).
func TestDataImportUploadCreateRefusals(t *testing.T) {
	f := newUploadFixture(t)
	mutate := func(fn func(map[string]any)) map[string]any {
		b := createBody()
		fn(b)
		return b
	}
	for name, c := range map[string]struct {
		body   any
		status int
		code   string
	}{
		"an unknown field":     {mutate(func(b map[string]any) { b["file_name"] = "export.zip" }), 400, "invalid_plan"},
		"a missing field":      {mutate(func(b map[string]any) { delete(b, "totals") }), 400, "invalid_plan"},
		"a source not enabled": {mutate(func(b map[string]any) { b["source"] = "fathom" }), 422, "source_not_enabled"},
		"a bad timezone":       {mutate(func(b map[string]any) { b["source_timezone"] = "Mars/Olympus" }), 422, "bad_source_timezone"},
		"a bad fingerprint":    {mutate(func(b map[string]any) { b["fingerprint"] = "abc" }), 400, "invalid_plan"},
		"an overlapping plan": {mutate(func(b map[string]any) {
			b["plan"] = []map[string]any{{"start": ago(60), "end": ago(45), "parts": 1}, {"start": ago(45), "end": ago(31), "parts": 1}}
		}), 400, "invalid_plan"},
		"a plan too large": {mutate(func(b map[string]any) {
			b["plan"] = []map[string]any{{"start": ago(60), "end": ago(46), "parts": 51}, {"start": ago(45), "end": ago(31), "parts": 1}}
		}), 422, "plan_too_large"},
		"today": {mutate(func(b map[string]any) {
			b["range_end"] = ago(0)
			b["plan"] = []map[string]any{{"start": ago(60), "end": ago(0), "parts": 1}}
		}), 422, "range_outside_window"},
	} {
		w := send(f.router, http.MethodPost, f.path(""), c.body)
		if body := uploadBody(t, w); w.Code != c.status || body["code"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", name, w.Code, body, c.status, c.code)
		}
	}

	// * Past the history window: the window is in the refusal, so the browser can clip.
	w := send(f.router, http.MethodPost, f.path(""), mutate(func(b map[string]any) {
		b["range_start"] = ago(1000)
		b["plan"] = []map[string]any{{"start": ago(1000), "end": ago(31), "parts": 1}}
	}))
	body := uploadBody(t, w)
	if w.Code != http.StatusUnprocessableEntity || body["code"] != "range_outside_window" || body["allowed_through"] != ago(1) ||
		body["allowed_from"] == nil {
		t.Fatalf("past the history window = %d %v", w.Code, body)
	}

	id := f.create(t)
	w = send(f.router, http.MethodPost, f.path(""), createBody())
	if body = uploadBody(t, w); w.Code != http.StatusConflict || body["code"] != "import_exists" || body["import_id"] != id {
		t.Fatalf("a second import = %d %v", w.Code, body)
	}
	win := uploadBody(t, send(f.router, http.MethodGet, f.path("/upload-window?source=plausible"), nil))
	if win["existing_import"].(map[string]any)["id"] != id {
		t.Fatalf("upload-window must show the existing import: %v", win["existing_import"])
	}
	for q, code := range map[string]string{"?source=fathom": "source_not_enabled", "?source=ga4": "source_not_enabled",
		"?source=plausible&source_timezone=": "bad_source_timezone"} {
		if w := send(f.router, http.MethodGet, f.path("/upload-window"+q), nil); w.Code != http.StatusUnprocessableEntity || uploadBody(t, w)["code"] != code {
			t.Errorf("upload-window%s = %d %s", q, w.Code, w.Body.String())
		}
	}
}

// 🔑 GATE 3 at the route: a body of 1 MiB + 1 byte is 413 batch_too_large (the global reader is not
// loosened), more than 5,000 rows is 413 before anything is read or written, and an undeclared field
// is 400 — in every case nothing is written.
//
// MUTATION CHECK: raise upload.MaxImportBatchRows to 6,000 and the 5,001-row case goes red.
func TestDataImportUploadBatchBodyLimits(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	batches := f.path("/" + id + "/batches")

	prefix := []byte(`{"step":0,"part":0,"fingerprint":"` + testPrint + `","rows":{"daily":[]},"pad":"`)
	pad := bytes.Repeat([]byte("x"), MaxRequestBody+1-len(prefix)-2)
	over := append(append(append([]byte{}, prefix...), pad...), '"', '}')
	if len(over) != MaxRequestBody+1 {
		t.Fatalf("the body is %d bytes, want 1 MiB + 1", len(over))
	}
	w := send(f.router, http.MethodPost, batches, over)
	if body := uploadBody(t, w); w.Code != http.StatusRequestEntityTooLarge || body["code"] != "batch_too_large" {
		t.Fatalf("1 MiB + 1 byte = %d %v", w.Code, body)
	}

	var rows []map[string]any
	for i := 0; i < 5001; i++ {
		rows = append(rows, map[string]any{"date": ago(60), "dimension": "page", "value": fmt.Sprintf("/%d", i), "visitors": 1})
	}
	w = send(f.router, http.MethodPost, batches, batchBody(0, 0, map[string]any{"dimensions": rows}))
	if body := uploadBody(t, w); w.Code != http.StatusRequestEntityTooLarge || body["code"] != "batch_too_large" {
		t.Fatalf("5,001 rows = %d %v", w.Code, body)
	}

	w = send(f.router, http.MethodPost, batches, `{"step":0,"part":0,"fingerprint":"`+testPrint+`","rows":{"daily":[{"date":"`+ago(60)+`","session_id":"s"}]}}`)
	if body := uploadBody(t, w); w.Code != http.StatusBadRequest || body["code"] != "invalid_batch" {
		t.Fatalf("an undeclared field = %d %v", w.Code, body)
	}
	if st := uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil)); fmt.Sprint(st["cursor"]) != "map[part:0 step:0]" {
		t.Fatalf("a refused batch moved the cursor: %v", st["cursor"])
	}
	if n := f.count(t, "imported_dimensions", id) + f.count(t, "imported_daily", id); n != 0 {
		t.Fatalf("a refused batch wrote %d rows", n)
	}
}

// 🔴 Counts added across batches (M2-d) past what imported_daily.visitors holds (INT, §3.2) are a
// 400 invalid_batch, every time the batch is sent, with nothing written and the cursor unmoved; the
// import then takes a batch that fits. The red team (PULSE-107) had the third 1e9 part answer a bare
// 500, identically on every retry, wedging the import behind the client's retry loop.
//
// MUTATION CHECK: drop the ErrDataImportCountOutOfRange case from applyUploadBatch and this goes red.
func TestDataImportUploadCountPastItsColumnIsInvalidBatch(t *testing.T) {
	f := newUploadFixture(t)
	d := ago(60)
	create := map[string]any{
		"source": "plausible", "source_timezone": "UTC", "range_start": d, "range_end": d,
		"plan": []map[string]any{{"start": d, "end": d, "parts": 4}}, "fingerprint": testPrint,
		"totals":  map[string]any{"rows": map[string]any{"daily": 1, "monthly": 0, "dimensions": 0, "acquisition": 0}, "visitors": 1, "pageviews": 1},
		"skipped": map[string]any{}, "visits_are_visitors": false,
	}
	w := send(f.router, http.MethodPost, f.path(""), create)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	id := uploadBody(t, w)["id"].(string)
	batches := f.path("/" + id + "/batches")
	daily := func(v int) map[string]any {
		return map[string]any{"daily": []map[string]any{{"date": d, "visitors": v, "visits": v, "pageviews": v}}}
	}
	for part := 0; part < 2; part++ {
		if w := send(f.router, http.MethodPost, batches, batchBody(0, part, daily(1_000_000_000))); w.Code != http.StatusOK {
			t.Fatalf("part %d = %d %s", part, w.Code, w.Body.String())
		}
	}
	for try := 0; try < 2; try++ {
		w := send(f.router, http.MethodPost, batches, batchBody(0, 2, daily(1_000_000_000)))
		if body := uploadBody(t, w); w.Code != http.StatusBadRequest || body["code"] != "invalid_batch" {
			t.Fatalf("a third 1e9 part (3e9 > 2^31-1), try %d = %d %v, want 400 invalid_batch", try, w.Code, body)
		}
	}
	if st := uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil)); fmt.Sprint(st["cursor"]) != "map[part:2 step:0]" {
		t.Fatalf("a refused batch moved the cursor: %v", st["cursor"])
	}
	var visitors int64
	if err := f.db.DB().QueryRow(`SELECT visitors FROM imported_daily WHERE import_id = $1`, id).Scan(&visitors); err != nil || visitors != 2_000_000_000 {
		t.Fatalf("stored visitors %d (%v), want 2e9", visitors, err)
	}
	if w := send(f.router, http.MethodPost, batches, batchBody(0, 2, daily(1))); w.Code != http.StatusOK {
		t.Fatalf("a batch that fits after the refusal = %d %s", w.Code, w.Body.String())
	}
}

// 🔴 A place-name miss is counted once per row of a batch that was WRITTEN (PULSE-113, M6-d), never
// per attempt. The pipeline runs before the write, and one batch can reach it more than once: copies
// sent together (two tabs, a retried request) all pass the cursor check before any of them commits,
// all run the pipeline, and all but one lose the cursor at the write and answer already_applied. The
// red team (M6) had five copies move pulse_data_import_place_name_miss_total by four for the one row
// stored. A batch refused at the write moved it on every try, and it had stored nothing. Here a row
// lock on the import holds every copy at the write until all of them have run the pipeline, so the
// interleaving that over-counted is forced rather than hoped for.
//
// MUTATION CHECK: count the miss in normalisePlace again, or call RecordPlaceNameMisses before
// ApplyDataImportBatch, and this goes red.
func TestDataImportUploadCountsAPlaceNameMissOncePerWrittenBatch(t *testing.T) {
	f := newUploadFixture(t)
	d := ago(60)
	create := map[string]any{
		"source": "plausible", "source_timezone": "UTC", "range_start": d, "range_end": d,
		"plan": []map[string]any{{"start": d, "end": d, "parts": 4}}, "fingerprint": testPrint,
		"totals":  map[string]any{"rows": map[string]any{"daily": 4, "monthly": 0, "dimensions": 3, "acquisition": 0}, "visitors": 1, "pageviews": 1},
		"skipped": map[string]any{}, "visits_are_visitors": false,
	}
	w := send(f.router, http.MethodPost, f.path(""), create)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	id := uploadBody(t, w)["id"].(string)
	batches := f.path("/" + id + "/batches")
	misses := func() float64 { return testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("region")) }
	rows := func(value string, daily int) map[string]any {
		return map[string]any{
			"daily":      []map[string]any{{"date": d, "visitors": daily, "visits": daily, "pageviews": daily}},
			"dimensions": []map[string]any{{"date": d, "dimension": "region", "value": value, "parent": "BE", "visitors": 7, "visits": 7, "pageviews": 7}},
		}
	}

	// * Five copies of part 0, each carrying one region code the index does not hold, held at the
	// * write by a lock on the import's row until every one of them is waiting there.
	const copies = 5
	ctx := context.Background()
	lock, err := f.db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	var lockPID int
	if err := lock.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&lockPID); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(ctx, `SELECT 1 FROM data_imports WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	before := misses()
	body := batchBody(0, 0, rows("XX-ZZRACE", 1_000_000_000))
	responses := make([]*httptest.ResponseRecorder, copies)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			responses[i] = send(f.router, http.MethodPost, batches, body)
		}(i)
	}
	// * Every backend waiting behind the lock, directly or behind another waiter's tuple lock.
	waiting := 0
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := f.db.DB().QueryRowContext(ctx, `
			WITH RECURSIVE blocked(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
				UNION
				SELECT a.pid FROM pg_stat_activity a JOIN blocked b ON b.pid = ANY(pg_blocking_pids(a.pid))
			) SELECT count(*) FROM blocked`, lockPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == copies {
			break
		}
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if waiting != copies {
		t.Fatalf("%d of %d copies reached the write while it was held; the race was not forced", waiting, copies)
	}
	written, replays := 0, 0
	for i, w := range responses {
		switch body := uploadBody(t, w); {
		case w.Code == http.StatusOK && body["applied"] != nil:
			written++
		case w.Code == http.StatusOK && body["already_applied"] == true:
			replays++
		default:
			t.Fatalf("copy %d = %d %v", i, w.Code, body)
		}
	}
	if written != 1 || replays != copies-1 {
		t.Fatalf("%d copies written and %d answered already_applied, want 1 and %d", written, replays, copies-1)
	}
	var stored, visitors int
	if err := f.db.DB().QueryRow(`SELECT count(*), COALESCE(sum(visitors), 0) FROM imported_dimensions WHERE import_id = $1`, id).
		Scan(&stored, &visitors); err != nil || stored != 1 || visitors != 7 {
		t.Fatalf("stored %d rows with %d visitors (%v), want the one row with 7", stored, visitors, err)
	}
	if missed := misses() - before; missed != 1 {
		t.Fatalf("%d copies of a batch written once counted %v place-name misses, want 1", copies, missed)
	}

	// * Refused at the write: a third 1e9 on the day's visitors (3e9 > 2^31-1) is 400 invalid_batch
	// * every time, stores nothing, and counts no miss, however often it is sent.
	if w := send(f.router, http.MethodPost, batches, batchBody(0, 1, map[string]any{
		"daily": rows("", 1_000_000_000)["daily"]})); w.Code != http.StatusOK {
		t.Fatalf("part 1 = %d %s", w.Code, w.Body.String())
	}
	before = misses()
	for try := 0; try < 2; try++ {
		w := send(f.router, http.MethodPost, batches, batchBody(0, 2, rows("XX-ZZREFUSED", 1_000_000_000)))
		if body := uploadBody(t, w); w.Code != http.StatusBadRequest || body["code"] != "invalid_batch" {
			t.Fatalf("an overflowing part 2, try %d = %d %v, want 400 invalid_batch", try, w.Code, body)
		}
	}
	if missed := misses() - before; missed != 0 {
		t.Fatalf("a batch refused twice at the write counted %v place-name misses, want 0", missed)
	}

	// * The same part once it fits: written, and counted once; sent again, a replay that counts nothing.
	for try, want := range []float64{1, 1} {
		if w := send(f.router, http.MethodPost, batches, batchBody(0, 2, rows("XX-ZZREFUSED", 1))); w.Code != http.StatusOK {
			t.Fatalf("part 2 that fits, try %d = %d %s", try, w.Code, w.Body.String())
		}
		if missed := misses() - before; missed != want {
			t.Fatalf("part 2 that fits, try %d: counted %v place-name misses in all, want %v", try, missed, want)
		}
	}
	// * Both codes store as Unknown under BE: one row, the two written batches' visitors and none of
	// * the refused tries'.
	if err := f.db.DB().QueryRow(`SELECT count(*), COALESCE(sum(visitors), 0) FROM imported_dimensions WHERE import_id = $1`, id).
		Scan(&stored, &visitors); err != nil || stored != 1 || visitors != 14 {
		t.Fatalf("stored %d rows with %d visitors (%v), want one row with 14", stored, visitors, err)
	}
}

// 🔑 GATE 3's live stages: the first day Pulse measured is read fresh on every batch (Pulse installed
// mid-upload), and the history window as it is now (the team's plan moved to a shorter retention mid-upload).
func TestDataImportUploadDropsPulseMeasuredAndOutOfWindowDays(t *testing.T) {
	f := newUploadFixture(t)
	ensurePartitionsBack(t, f.db, 3)
	id := f.create(t)
	batches := f.path("/" + id + "/batches")
	for _, p := range []int{0, 1} {
		if w := send(f.router, http.MethodPost, batches, batchBody(0, p, nil)); w.Code != http.StatusOK {
			t.Fatalf("empty batch = %d %s", w.Code, w.Body.String())
		}
	}
	// * Pulse starts measuring 40 days ago, inside step 1, after the import was planned.
	seedWindowEvents(t, f.db, f.site.ID, time.Now().UTC().AddDate(0, 0, -40).Truncate(24*time.Hour).Add(9*time.Hour))
	w := send(f.router, http.MethodPost, batches, batchBody(1, 0, dailyRows(ago(45), ago(41), ago(40), ago(35))))
	body := uploadBody(t, w)
	if w.Code != http.StatusOK || fmt.Sprint(body["skipped"]) != "map[pulse_measured:2]" ||
		fmt.Sprint(body["applied"]) != "map[acquisition:0 daily:2 dimensions:0 monthly:0]" {
		t.Fatalf("batch across the native day = %d %v", w.Code, body)
	}
	var server map[string]any
	st := uploadBody(t, send(f.router, http.MethodGet, f.path("/"+id), nil))
	server = st["skipped"].(map[string]any)["server"].(map[string]any)
	if server["pulse_measured"] != float64(2) {
		t.Fatalf("flags.skipped = %v", server)
	}

	// * An import planned on the 24-month plan, 300 to 200 days back; then the team moves to the free tier,
	// * whose 6 months end after every one of its days.
	g := newUploadFixture(t)
	old := createBody()
	old["range_start"], old["range_end"] = ago(300), ago(200)
	old["plan"] = []map[string]any{{"start": ago(300), "end": ago(200), "parts": 1}}
	cw := sendCtx(uploadSetupCtx(), g.router, http.MethodPost, g.path(""), old)
	if cw.Code != http.StatusCreated {
		t.Fatalf("create 300..200 days back = %d %s", cw.Code, cw.Body.String())
	}
	gid := uploadBody(t, cw)["id"].(string)
	dbtesting.SetSiteRetention(t, g.db, g.site.ID, 6)
	w = send(g.router, http.MethodPost, g.path("/"+gid+"/batches"), batchBody(0, 0, dailyRows(ago(300), ago(250))))
	if body = uploadBody(t, w); w.Code != http.StatusOK || fmt.Sprint(body["skipped"]) != "map[outside_history_window:2]" {
		t.Fatalf("days before the history window = %d %v", w.Code, body)
	}
}

// A Plausible-shaped batch lands as native ingest would store it: paths through the site's page rules,
// labels through the vocabulary, the site's own host as Direct, entry pages' visits not swapped, a
// region code and a city id through the place-name index to the names the geo database gives, under
// their country (M6), a city id the index does not hold as Unknown and counted as a miss — never
// skipped — and each drop counted.
func TestDataImportUploadStoresWhatNativeIngestWould(t *testing.T) {
	f := newUploadFixture(t)
	if _, err := f.db.DB().Exec(`UPDATE sites SET page_rules = '[{"type":"exclude","pattern":"/admin/**"}]'::jsonb WHERE id = $1`, f.site.ID); err != nil {
		t.Fatal(err)
	}
	id := f.create(t)
	d := ago(60)
	dim := func(dimension, value string, visitors, visits, pageviews int) map[string]any {
		return map[string]any{"date": d, "dimension": dimension, "value": value, "visitors": visitors, "visits": visits, "pageviews": pageviews}
	}
	place := func(dimension, value, parent string) map[string]any {
		r := dim(dimension, value, 1, 1, 1)
		r["parent"] = parent
		return r
	}
	src := func(referrer, source string) map[string]any {
		return map[string]any{"date": d, "referrer": referrer, "utm_source": nil, "utm_medium": nil, "utm_campaign": nil,
			"src_source": source, "src_medium": "", "src_campaign": "", "src_channel_group": "", "visitors": 3, "visits": 4, "pageviews": 5}
	}
	rows := map[string]any{
		"dimensions": []map[string]any{
			dim("page", "/pricing/", 5, 6, 9), dim("page", "/admin/users", 1, 1, 1), dim("page", "https://evil.example/", 1, 1, 1),
			dim("entry_page", "/pricing", 4, 7, 11), dim("browser", "Microsoft Edge", 2, 2, 3), dim("device", "Laptop", 2, 2, 3),
			dim("os", "Mac", 2, 2, 3), dim("country", "be", 2, 2, 3), place("region", "BE-VOV", "BE"),
			place("city", "999999", "BE"), // * a GeoNames id the fixture does not hold
		},
		"acquisition": []map[string]any{src("Google", "Google"), src("Direct / None", "Direct / None"), src("www."+f.siteDomain(t), "self")},
	}
	missesBefore := testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("city"))
	w := send(f.router, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, rows))
	body := uploadBody(t, w)
	if w.Code != http.StatusOK || fmt.Sprint(body["skipped"]) != "map[invalid_path:1 page_rule_excluded:1]" ||
		fmt.Sprint(body["applied"]) != "map[acquisition:3 daily:0 dimensions:8 monthly:0]" {
		t.Fatalf("batch = %d %v", w.Code, body)
	}
	if missed := testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("city")) - missesBefore; missed != 1 {
		t.Fatalf("the unknown city id counted %v place-name misses, want 1", missed)
	}
	got := map[string]string{}
	rs, err := f.db.DB().Query(`SELECT dimension, parent, value, visits, pageviews FROM imported_dimensions WHERE import_id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var dimension, parent, value string
		var visits, pageviews int
		if err := rs.Scan(&dimension, &parent, &value, &visits, &pageviews); err != nil {
			t.Fatal(err)
		}
		if parent != "" {
			value += " in " + parent
		}
		got[dimension] = fmt.Sprintf("%s %d/%d", value, visits, pageviews)
	}
	rs.Close()
	want := map[string]string{"page": "/pricing 6/9", "entry_page": "/pricing 7/11", "browser": "Edge 2/3", "device": "desktop 2/3",
		"os": "macOS 2/3", "country": "BE 2/3", "region": "Test Region VOV in BE 1/1", "city": "Unknown in BE 1/1"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("stored dimensions %v, want %v", got, want)
	}
	var refs []string
	rs, err = f.db.DB().Query(`SELECT referrer || ':' || visitors FROM imported_acquisition WHERE import_id = $1 ORDER BY referrer`, id)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var r string
		if err := rs.Scan(&r); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, r)
	}
	rs.Close()
	// * "Direct / None" and the site's own host both become Direct (two tuples: their src_source differs).
	if fmt.Sprint(refs) != "[Direct:3 Direct:3 google.com:3]" {
		t.Fatalf("stored referrers %v", refs)
	}
}

// A place name the geo database gives is cleaned before Postgres stores it, like every other stored
// string (stage 5): the fixture's ES-ZZ carries a bidi override, a zero-width space, angle brackets
// and a tab, and its city 9990001 an invalid UTF-8 byte, which Postgres would refuse outright
// (PULSE-113, the M6 fix pass). The production database holds no such name (0 of 78,604 cities and
// 3,157 regions, measured 27-09-2026), so cleaning changes nothing a native row stores.
func TestDataImportUploadCleansAResolvedPlaceName(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	place := func(dimension, value string) map[string]any {
		return map[string]any{"date": ago(60), "dimension": dimension, "value": value, "parent": "ES", "visitors": 1, "visits": 1, "pageviews": 1}
	}
	rows := map[string]any{"dimensions": []map[string]any{place("region", "ES-ZZ"), place("city", "9990001")}}
	w := send(f.router, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, rows))
	if w.Code != http.StatusOK {
		t.Fatalf("batch = %d %s", w.Code, w.Body.String())
	}
	if body := uploadBody(t, w); fmt.Sprint(body["applied"]) != "map[acquisition:0 daily:0 dimensions:2 monthly:0]" {
		t.Fatalf("batch = %v", body)
	}
	got := map[string]string{}
	rs, err := f.db.DB().Query(`SELECT dimension, value FROM imported_dimensions WHERE import_id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	for rs.Next() {
		var dimension, value string
		if err := rs.Scan(&dimension, &value); err != nil {
			t.Fatal(err)
		}
		got[dimension] = value
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"region": "Test Region ZZ", "city": "Dirtyville\ufffd"}; fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Fatalf("stored %q, want %q", got, want)
	}
}

func (f *uploadFixture) siteDomain(t *testing.T) string {
	t.Helper()
	var d string
	if err := f.db.DB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, f.site.ID).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

// DELETE cancels: the rows vanish from every surface at once (import_through cleared), the worker
// purges them, the import 404s afterwards, and data_import_cancelled is audited.
func TestDataImportUploadDeleteCancels(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	if w := send(f.router, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, dailyRows(ago(60)))); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	if w := send(f.router, http.MethodDelete, f.path("/"+id), nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
	got, err := f.db.GetDataImport(t.Context(), id)
	if err != nil || got.Status != database.DataImportCancelled {
		t.Fatalf("after delete: %+v %v", got, err)
	}
	for _, c := range []struct{ method, path string }{{http.MethodGet, f.path("/" + id)}, {http.MethodDelete, f.path("/" + id)},
		{http.MethodPost, f.path("/" + id + "/batches")}} {
		if w := send(f.router, c.method, c.path, batchBody(0, 1, nil)); w.Code != http.StatusNotFound {
			t.Errorf("%s after delete = %d", c.method, w.Code)
		}
	}
	if got := f.audits(t, "data_import_cancelled"); len(got) != 1 || !strings.Contains(got[0], id) {
		t.Fatalf("data_import_cancelled = %v", got)
	}
	// * The site may start again.
	if w := send(f.router, http.MethodPost, f.path(""), createBody()); w.Code != http.StatusCreated {
		t.Fatalf("a new import after delete = %d %s", w.Code, w.Body.String())
	}
}

// M13-f (design §3.10c, PULSE-121): the member whose request creates an upload is recorded as its
// starter, the person its notifications are addressed to. An upload has no connector, so without
// this column nobody could be told it stopped.
func TestDataImportUploadRecordsItsStarter(t *testing.T) {
	f := newUploadFixture(t)
	id := f.create(t)
	var started *string
	var connected *string
	if err := f.db.DB().QueryRow(`SELECT started_by_user_id::text, connected_by_user_id::text FROM data_imports WHERE id = $1`, id).
		Scan(&started, &connected); err != nil {
		t.Fatal(err)
	}
	if started == nil || *started != f.admin || connected != nil {
		t.Fatalf("started_by = %v, connected_by = %v; want the creating member %s and no connector", started, connected, f.admin)
	}
}
