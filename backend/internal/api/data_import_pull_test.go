package api

// Connected (pull) imports through their routes (PULSE-117, M10; design §3.12m10 "Routes"): the
// Matomo connect and property routes, the shared confirm, status and delete, against a real Postgres
// and a scripted adapter registered as Matomo — the real adapter's behaviour against a real Matomo
// is internal/dataimport/source/matomo's to prove. Integration tests: they self-skip without
// TEST_DATABASE_URL.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/source/matomo"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/encryption"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

const pullTestKey = "0123456789abcdef0123456789abcdef"

// scriptedMatomo stands in for the Matomo adapter at the route boundary.
type scriptedMatomo struct {
	mu         sync.Mutex
	connectErr error
	options    json.RawMessage
	properties []dataimport.Property
	listErr    error
	plan       func(req dataimport.PlanRequest) (*dataimport.Plan, error)
	lastKey    []byte
	listedWith []byte
	connects   int
}

func (s *scriptedMatomo) Source() string        { return sourceid.Matomo }
func (s *scriptedMatomo) Kind() dataimport.Kind { return dataimport.KindAPIKey }
func (s *scriptedMatomo) FetchStep(context.Context, dataimport.Job, dataimport.Step, int64) (*dataimport.StepResult, error) {
	return nil, errors.New("not used by the routes")
}
func (s *scriptedMatomo) Revoke(context.Context, []byte) error { return nil }

func (s *scriptedMatomo) Connect(_ context.Context, baseURL string, key []byte) (*dataimport.KeyConnection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connects++
	s.lastKey = append([]byte(nil), key...)
	if s.connectErr != nil {
		return nil, s.connectErr
	}
	opts := s.options
	if opts == nil {
		opts, _ = json.Marshal(map[string]string{"base_url": strings.TrimSuffix(baseURL, "/"), "matomo_version": "5.14.0"})
	}
	return &dataimport.KeyConnection{Options: opts, Properties: s.properties}, nil
}

func (s *scriptedMatomo) ListProperties(_ context.Context, job dataimport.Job) ([]dataimport.Property, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listedWith = append([]byte(nil), job.Credential...)
	return s.properties, s.listErr
}

func (s *scriptedMatomo) Plan(_ context.Context, req dataimport.PlanRequest) (*dataimport.Plan, error) {
	if s.plan != nil {
		return s.plan(req)
	}
	start, end := ago(40), ago(2)
	return &dataimport.Plan{SourceTimezone: req.Job.SourceTimezone, RangeStart: start, RangeEnd: end,
		Steps: []dataimport.Step{{Report: matomo.Report, Start: start, End: end}}}, nil
}

type pullFixture struct {
	*uploadFixture
	adapter  *scriptedMatomo
	asAdmin  *gin.Engine
	asMember *gin.Engine
}

func newPullFixture(t *testing.T) *pullFixture {
	t.Helper()
	f := &pullFixture{uploadFixture: newUploadFixture(t), adapter: &scriptedMatomo{
		properties: []dataimport.Property{
			{ID: "1", Name: "Shop", Timezone: "Europe/Brussels"},
			{ID: "7", Name: "Blog", URL: "https://blog.example.test", Timezone: "UTC"},
		},
	}}
	// * The importing site's domain, which the picker's hostname match reads.
	domain := "shop-" + strings.ToLower(f.site.ID[:8]) + ".example.test"
	if _, err := f.db.DB().Exec(`UPDATE sites SET domain = $2 WHERE id = $1`, f.site.ID, domain); err != nil {
		t.Fatal(err)
	}
	f.site.Domain = domain
	f.adapter.properties[0].URL = "https://WWW." + domain + "/"
	f.asAdmin = f.pullRouter(t, f.admin)
	f.asMember = f.pullRouter(t, f.viewer)
	return f
}

func (f *pullFixture) pullRouter(t *testing.T, user string) *gin.Engine {
	t.Helper()
	// PULSE-94 Phase 7: sessions resolve their role through RequireTeam and
	// RequirePermission reads only the "roleID" key it sets (the claim and
	// lookup fallbacks are deleted), so the fixture sets it the same way
	// data_import_uploads_test.go's routerAs does. A non-member gets "".
	roleID, err := f.db.GetMemberRoleID(context.Background(), f.org, user)
	if err != nil {
		t.Fatalf("resolve role: %v", err)
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(BodyLimitMiddleware())
	g := r.Group("/api/v1")
	g.Use(func(c *gin.Context) {
		c.Set("organizationID", f.org)
		c.Set("userID", user)
		if roleID != "" {
			c.Set(ctxRoleID, roleID)
		}
		c.Next()
	})
	g.Use(RequireJSONContentType())
	cfg := &config.Config{EncryptionKey: pullTestKey}
	if !MountDataImportSurface(g, cfg, featurestest.New(), f.db, nil, permissions.NewResolver(f.db), dataimport.NewRegistry(f.adapter)) {
		t.Fatal("the surface did not mount")
	}
	return r
}

func (f *pullFixture) connect(t *testing.T, body map[string]any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	w := send(f.asAdmin, http.MethodPost, f.path("/matomo/connect"), body)
	return w, uploadBody(t, w)
}

// 🔑 The connect → properties → confirm → status → delete contract M11 builds against.
func TestDataImportMatomoRoutesContract(t *testing.T) {
	f := newPullFixture(t)
	const token = "abcdefabcdefabcdefabcdefabcdef12"

	w, body := f.connect(t, map[string]any{"base_url": "https://matomo.example.test/", "token": " " + token + " "})
	if w.Code != http.StatusCreated || body["status"] != "awaiting_property" || body["source"] != "matomo" || body["kind"] != "api_key" ||
		body["source_property_id"] != nil || body["range_start"] != nil || body["steps_total"] != nil {
		t.Fatalf("connect = %d %v", w.Code, body)
	}
	id := body["id"].(string)
	if string(f.adapter.lastKey) != token {
		t.Fatalf("the adapter was handed %q, want the trimmed token", f.adapter.lastKey)
	}
	imp, err := f.db.GetDataImport(t.Context(), id)
	if err != nil || imp == nil {
		t.Fatal(err)
	}
	// * The token is sealed, never stored plain; the base URL is a source option, not in the credential.
	if strings.Contains(string(imp.EncryptedCredential), token) {
		t.Fatal("the token is stored in plain text")
	}
	if plain, err := encryption.Decrypt(imp.EncryptedCredential, []byte(pullTestKey)); err != nil || string(plain) != token {
		t.Fatalf("the stored credential opens to %q, %v", plain, err)
	}
	if !strings.Contains(string(imp.SourceOptions), `"base_url": "https://matomo.example.test"`) || imp.ConnectedByUserID == nil || *imp.ConnectedByUserID != f.admin {
		t.Fatalf("source options %s, connected by %v", imp.SourceOptions, imp.ConnectedByUserID)
	}
	// * data_import_connected is audited with no base URL and no token.
	audits := f.audits(t, "data_import_connected")
	if len(audits) != 1 || strings.Contains(audits[0], "matomo.example.test") || strings.Contains(audits[0], token) || !strings.Contains(audits[0], `"source": "matomo"`) {
		t.Fatalf("data_import_connected = %v", audits)
	}

	// * A second connect while this one exists: 409 with its id.
	w, body = f.connect(t, map[string]any{"base_url": "https://matomo.example.test", "token": token})
	if w.Code != http.StatusConflict || body["code"] != "import_exists" || body["import_id"] != id {
		t.Fatalf("second connect = %d %v", w.Code, body)
	}

	// * Properties: any member; the hostname match is suggested.
	w = send(f.asMember, http.MethodGet, f.path("/matomo/properties?import_id="+id), nil)
	body = uploadBody(t, w)
	if w.Code != http.StatusOK || body["suggested_id"] != "1" || len(body["properties"].([]any)) != 2 {
		t.Fatalf("properties = %d %v", w.Code, body)
	}
	first := body["properties"].([]any)[0].(map[string]any)
	if first["id"] != "1" || first["name"] != "Shop" || first["timezone"] != "Europe/Brussels" || first["main_url"] != "https://WWW."+f.site.Domain+"/" {
		t.Fatalf("a property = %v", first)
	}
	if string(f.adapter.listedWith) != token {
		t.Fatal("the properties were not listed with the stored token")
	}

	// * Confirm: integrations.manage only; an unknown property is refused; the plan runs.
	if w := send(f.asMember, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"}); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage confirmed: %d", w.Code)
	}
	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "99"})
	if body = uploadBody(t, w); w.Code != http.StatusUnprocessableEntity || body["code"] != "property_not_found" {
		t.Fatalf("an unknown property = %d %v", w.Code, body)
	}
	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"})
	body = uploadBody(t, w)
	if w.Code != http.StatusOK || body["status"] != "pending" || body["source_property_id"] != "1" || body["source_property_name"] != "Shop" ||
		body["source_timezone"] != "Europe/Brussels" || body["range_start"] != ago(40) || body["range_end"] != ago(2) || body["steps_total"] != float64(1) {
		t.Fatalf("confirm = %d %v", w.Code, body)
	}
	if got := f.audits(t, "data_import_started"); len(got) != 1 || !strings.Contains(got[0], `"steps": 1`) {
		t.Fatalf("data_import_started = %v", got)
	}
	// * Confirmed once: a second confirm is not active.
	w = send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"})
	if body = uploadBody(t, w); w.Code != http.StatusConflict || body["code"] != "import_not_active" {
		t.Fatalf("a second confirm = %d %v", w.Code, body)
	}
	w = send(f.asMember, http.MethodGet, f.path("/matomo/properties?import_id="+id), nil)
	if body = uploadBody(t, w); w.Code != http.StatusConflict || body["code"] != "import_not_active" {
		t.Fatalf("properties after confirm = %d %v", w.Code, body)
	}

	// * Status: any member, the row's own columns.
	w = send(f.asMember, http.MethodGet, f.path("/"+id), nil)
	if body = uploadBody(t, w); w.Code != http.StatusOK || body["status"] != "pending" || body["source"] != "matomo" || body["source_property_name"] != "Shop" {
		t.Fatalf("status = %d %v", w.Code, body)
	}
	// * The batch route stays an upload's: a connected import takes no batch.
	if w := send(f.asAdmin, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, dailyRows(ago(10)))); w.Code != http.StatusNotFound {
		t.Fatalf("a batch for a connected import = %d", w.Code)
	}
	// * Delete: integrations.manage; cancelled, the credential forgotten (queued), gone from status.
	if w := send(f.asMember, http.MethodDelete, f.path("/"+id), nil); w.Code != http.StatusForbidden {
		t.Fatalf("a member deleted: %d", w.Code)
	}
	if w := send(f.asAdmin, http.MethodDelete, f.path("/"+id), nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
	if got, _ := f.db.GetDataImport(t.Context(), id); got.Status != database.DataImportCancelled || got.EncryptedCredential != nil {
		t.Fatalf("after delete: %s, credential kept %v", got.Status, got.EncryptedCredential != nil)
	}
	if w := send(f.asMember, http.MethodGet, f.path("/"+id), nil); w.Code != http.StatusNotFound {
		t.Fatalf("a deleted import's status = %d", w.Code)
	}
	var queued int
	_ = f.db.DB().QueryRow(`SELECT count(*) FROM data_import_revocations WHERE import_id = $1`, id).Scan(&queued)
	if queued != 1 {
		t.Fatalf("the forgotten token was queued %d times, want once", queued)
	}
	_, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, id)
}

// The connect form's errors, each its code, status and sentence; the source's verified message only as
// `detail`; never 401 (a 401 from this API makes the frontend refresh the Pulse session and re-send).
func TestDataImportMatomoConnectErrorsThroughTheRoute(t *testing.T) {
	f := newPullFixture(t)
	for _, c := range []struct {
		err    error
		status int
		code   string
		detail string
	}{
		{dataimport.Terminal(matomo.CodeBadURL, errors.New("x")), 400, "bad_url", ""},
		{dataimport.Terminal(matomo.CodeNotMatomo, errors.New("x")), 422, "matomo_not_matomo", ""},
		{dataimport.Terminal(matomo.CodePrivateAddress, errors.New("dial 10.0.0.1:443")), 422, "matomo_private_address", ""},
		{dataimport.Terminal(matomo.CodeBadPort, errors.New("x")), 422, "matomo_bad_port", ""},
		{dataimport.Terminal(matomo.CodeBadToken, &dataimport.SourceDetail{Text: "Unable to authenticate with the provided token."}), 422, "matomo_bad_token",
			"Unable to authenticate with the provided token."},
		{dataimport.Terminal(dataimport.CodeNoProperties, errors.New("x")), 422, "no_properties", ""},
		{dataimport.Terminal(dataimport.CodeSourceUnavailable, errors.New("x")), 502, "source_unavailable", ""},
		{errors.New("an adapter bug"), 502, "source_unavailable", ""},
	} {
		f.adapter.connectErr = c.err
		w, body := f.connect(t, map[string]any{"base_url": "https://m.example.test", "token": "t"})
		if w.Code != c.status || body["code"] != c.code || body["error"] == "" || strings.Contains(body["error"].(string), "dial") {
			t.Errorf("%v: %d %v, want %d %s", c.err, w.Code, body, c.status, c.code)
		}
		if got, _ := body["detail"].(string); got != c.detail {
			t.Errorf("%v: detail %q, want %q", c.err, got, c.detail)
		}
		if strings.ContainsAny(body["error"].(string), "—–!") {
			t.Errorf("%s: the sentence breaks the house voice: %q", c.code, body["error"])
		}
	}
	if imp, _ := f.db.GetSiteDataImport(t.Context(), f.site.ID); imp != nil {
		t.Fatal("a failed connect stored an import")
	}
	f.adapter.connectErr = nil
	for _, bad := range []any{`{"base_url":"https://m","token":"t","extra":1}`, map[string]any{"base_url": "https://m"}, map[string]any{"token": "t"}} {
		if w := send(f.asAdmin, http.MethodPost, f.path("/matomo/connect"), bad); w.Code != http.StatusBadRequest || uploadBody(t, w)["code"] != "invalid_request" {
			t.Errorf("%v = %d %s", bad, w.Code, w.Body.String())
		}
	}
	if w := send(f.asMember, http.MethodPost, f.path("/matomo/connect"), map[string]any{"base_url": "https://m", "token": "t"}); w.Code != http.StatusForbidden {
		t.Fatalf("a member without integrations.manage connected: %d", w.Code)
	}
}

// A confirm the planner refuses: no data, a token Matomo now refuses, an unreadable timezone, and a
// plan that reaches a day Pulse measured — refused by StoreDataImportPlan's assertion, the safety net
// behind the planner's own clamp (gate 7).
func TestDataImportMatomoConfirmRefusals(t *testing.T) {
	f := newPullFixture(t)
	_, body := f.connect(t, map[string]any{"base_url": "https://m.example.test", "token": "t"})
	id := body["id"].(string)
	for _, c := range []struct {
		plan   func(dataimport.PlanRequest) (*dataimport.Plan, error)
		status int
		code   string
	}{
		{func(dataimport.PlanRequest) (*dataimport.Plan, error) {
			return nil, dataimport.Terminal(dataimport.CodeNoDataInRange, errors.New("x"))
		}, 422, "no_data_in_range"},
		{func(dataimport.PlanRequest) (*dataimport.Plan, error) {
			return nil, dataimport.Terminal(dataimport.CodeReconnectRequired, errors.New("x"))
		}, 422, "reconnect_required"},
		{func(dataimport.PlanRequest) (*dataimport.Plan, error) {
			return nil, dataimport.Terminal(matomo.CodeBadSourceTimezone, errors.New("x"))
		}, 422, "bad_source_timezone"},
		{func(req dataimport.PlanRequest) (*dataimport.Plan, error) {
			return nil, errors.New("matomo timed out")
		}, 502, "source_unavailable"},
	} {
		f.adapter.plan = c.plan
		w := send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"})
		if b := uploadBody(t, w); w.Code != c.status || b["code"] != c.code {
			t.Errorf("confirm = %d %v, want %d %s", w.Code, b, c.status, c.code)
		}
	}

	// * A native pageview on the site, and a plan that ignores it: the store's assertion refuses it.
	ensurePartitionsBack(t, f.db, 1)
	seedWindowEvents(t, f.db, f.site.ID, time.Now().UTC().AddDate(0, 0, -10).Truncate(24*time.Hour).Add(9*time.Hour))
	var sawNative bool
	f.adapter.plan = func(req dataimport.PlanRequest) (*dataimport.Plan, error) {
		sawNative = req.NativeStartAt != nil
		return &dataimport.Plan{SourceTimezone: "UTC", RangeStart: ago(20), RangeEnd: ago(2),
			Steps: []dataimport.Step{{Report: matomo.Report, Start: ago(20), End: ago(2)}}}, nil
	}
	w := send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"})
	if b := uploadBody(t, w); w.Code != http.StatusUnprocessableEntity || b["code"] != "native_overlap" || !sawNative {
		t.Fatalf("an overlapping plan = %d %v (the planner saw the native start: %v)", w.Code, b, sawNative)
	}
	if imp, _ := f.db.GetDataImport(t.Context(), id); imp.Status != database.DataImportAwaitingProperty {
		t.Fatalf("a refused confirm moved the import to %s", imp.Status)
	}
}

// Reconnect (§3.12m10): POST connect with the import's id stores the new token on the SAME row; a
// failed import resumes from where it stopped; a planned import only takes a token for the same
// Matomo that can still see its site; another site's import is a 404.
func TestDataImportMatomoReconnect(t *testing.T) {
	f := newPullFixture(t)
	_, body := f.connect(t, map[string]any{"base_url": "https://m.example.test", "token": "first-token"})
	id := body["id"].(string)
	if w := send(f.asAdmin, http.MethodPost, f.path("/"+id+"/confirm"), map[string]any{"property_id": "1"}); w.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", w.Code, w.Body.String())
	}
	// * The worker failed it: Matomo refused the token mid-import.
	if err := f.db.FailDataImport(t.Context(), id, dataimport.CodeReconnectRequired); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.db.DB().Exec(`DELETE FROM data_import_revocations WHERE import_id = $1`, id) })

	w, body := f.connect(t, map[string]any{"base_url": "https://other.example.test", "token": "second-token", "import_id": id})
	if w.Code != http.StatusConflict || body["code"] != "matomo_other_instance" {
		t.Fatalf("another Matomo = %d %v", w.Code, body)
	}
	f.adapter.properties = f.adapter.properties[1:]
	w, body = f.connect(t, map[string]any{"base_url": "https://m.example.test", "token": "second-token", "import_id": id})
	if w.Code != http.StatusUnprocessableEntity || body["code"] != "property_not_found" {
		t.Fatalf("a token that cannot see the site = %d %v", w.Code, body)
	}
	f.adapter.properties = append([]dataimport.Property{{ID: "1", Name: "Shop", Timezone: "Europe/Brussels"}}, f.adapter.properties...)
	w, body = f.connect(t, map[string]any{"base_url": "https://m.example.test/", "token": "second-token", "import_id": id})
	if w.Code != http.StatusOK || body["id"] != id || body["status"] != "pending" || body["error_code"] != nil {
		t.Fatalf("reconnect = %d %v", w.Code, body)
	}
	imp, _ := f.db.GetDataImport(t.Context(), id)
	if plain, err := encryption.Decrypt(imp.EncryptedCredential, []byte(pullTestKey)); err != nil || string(plain) != "second-token" ||
		imp.NextAttemptAt == nil || imp.FinishedAt != nil {
		t.Fatalf("after reconnect: %q %v, next %v, finished %v", plain, err, imp.NextAttemptAt, imp.FinishedAt)
	}
	if got := f.audits(t, "data_import_reconnected"); len(got) != 1 || !strings.Contains(got[0], `"previous_status": "failed"`) {
		t.Fatalf("data_import_reconnected = %v", got)
	}

	// * Another site's import id is a 404, and an unknown one too.
	other := newPullFixture(t)
	if w := send(other.asAdmin, http.MethodPost, other.path("/matomo/connect"), map[string]any{"base_url": "https://m.example.test", "token": "x", "import_id": id}); w.Code != http.StatusNotFound {
		t.Fatalf("another site's import through reconnect = %d", w.Code)
	}
	if w := send(other.asMember, http.MethodGet, other.path("/matomo/properties?import_id="+id), nil); w.Code != http.StatusNotFound {
		t.Fatalf("another site's import through properties = %d", w.Code)
	}
	if w := send(other.asAdmin, http.MethodPost, other.path("/"+id+"/confirm"), map[string]any{"property_id": "1"}); w.Code != http.StatusNotFound {
		t.Fatalf("another site's import through confirm = %d", w.Code)
	}
	if w := send(other.asMember, http.MethodGet, other.path("/"+id), nil); w.Code != http.StatusNotFound {
		t.Fatalf("another site's import through status = %d", w.Code)
	}
}

// §3.12c amendment 3 and gate 9: the Matomo routes mount with the import surface, through
// MountDataImportSurface, once Matomo's adapter is registered — no flag of their own. With the
// data-import-disabled kill switch engaged each is the router's own 404, byte for byte; with it clear
// and no Matomo adapter, they are absent.
func TestDataImportPullSurfaceFollowsTheOneSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pullRoutes := []struct{ method, path, probe string }{
		{http.MethodPost, "/api/v1/sites/:id/data-imports/matomo/connect", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/matomo/connect"},
		{http.MethodGet, "/api/v1/sites/:id/data-imports/matomo/properties", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/matomo/properties?import_id=00000000-0000-0000-0000-000000000002"},
		{http.MethodPost, "/api/v1/sites/:id/data-imports/:importId/confirm", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002/confirm"},
		// * PULSE-120 M12 (§3.12m12b.5): the events preview, behind the same one switch.
		{http.MethodPost, "/api/v1/sites/:id/data-imports/:importId/events-preview", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002/events-preview"},
	}
	mount := func(on bool, registry *dataimport.Registry) *gin.Engine {
		r := gin.New()
		flags := featurestest.New()
		flags.Set(features.DataImportDisabled, !on)
		MountDataImportSurface(r.Group("/api/v1"), &config.Config{EncryptionKey: pullTestKey}, flags, nil, nil, nil, registry)
		return r
	}
	withMatomo := dataimport.NewRegistry(matomo.New(nil))
	off := mount(false, withMatomo)
	control := httptest.NewRecorder()
	off.ServeHTTP(control, httptest.NewRequest(http.MethodGet, "/api/v1/sites/x/never-existed", nil))
	for _, route := range pullRoutes {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(route.method, route.probe, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		off.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound || w.Body.String() != control.Body.String() {
			t.Errorf("switch engaged, %s %s: %d %q", route.method, route.path, w.Code, w.Body.String())
		}
	}
	registered := func(r *gin.Engine) map[string]bool {
		out := map[string]bool{}
		for _, ri := range r.Routes() {
			out[ri.Method+" "+ri.Path] = true
		}
		return out
	}
	on := registered(mount(true, withMatomo))
	without := registered(mount(true, nil))
	for _, route := range pullRoutes {
		if !on[route.method+" "+route.path] {
			t.Errorf("with Matomo registered: %s %s is not registered", route.method, route.path)
		}
		if without[route.method+" "+route.path] {
			t.Errorf("with no Matomo adapter: %s %s is registered", route.method, route.path)
		}
	}
	if len(on) != len(dataImportRoutesTable)+len(pullRoutes) {
		t.Errorf("the surface registers %d routes with Matomo, want %d", len(on), len(dataImportRoutesTable)+len(pullRoutes))
	}
}
