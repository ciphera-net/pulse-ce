package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// dataImportRoutesTable is every route MountDataImportSurface registers (M2-f, M2-r, M11-b).
var dataImportRoutesTable = []struct{ method, path, probe string }{
	{http.MethodGet, "/api/v1/sites/:id/data-imports/sources", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/sources"},
	{http.MethodGet, "/api/v1/sites/:id/data-imports/upload-window", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/upload-window?source=plausible"},
	{http.MethodPost, "/api/v1/sites/:id/data-imports", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports"},
	{http.MethodPost, "/api/v1/sites/:id/data-imports/:importId/batches", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002/batches"},
	{http.MethodGet, "/api/v1/sites/:id/data-imports/:importId", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002"},
	{http.MethodDelete, "/api/v1/sites/:id/data-imports/:importId", "/api/v1/sites/00000000-0000-0000-0000-000000000001/data-imports/00000000-0000-0000-0000-000000000002"},
}

// 🔑 GATE 7 (design §3.12b M2-p), now the data-import-disabled kill switch: engaged, every import
// route is the router's own 404 — byte for byte what a path that never existed answers, Content-Type
// included — and nothing behind it runs; clear, each is registered and served. The switch fails OPEN,
// so a process whose Unleash has not answered yet serves the routes. Without a usable ENCRYPTION_KEY
// (development only) nothing is registered.
//
// MUTATION CHECK: drop the KillSwitchGate from MountDataImportSurface's group and every "engaged"
// subtest goes red.
func TestDataImportSurfaceIsOneFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mount := func(flags features.Flags, key string) (*gin.Engine, bool) {
		r := gin.New()
		got := MountDataImportSurface(r.Group("/api/v1"), &config.Config{EncryptionKey: key}, flags, nil, nil, nil, nil)
		return r, got
	}
	serve := func(r *gin.Engine, method, probe string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, probe, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	control := serve(gin.New(), http.MethodGet, "/api/v1/sites/x/never-existed")

	engaged := featurestest.New()
	engaged.Set(features.DataImportDisabled, true)
	off, mounted := mount(engaged, pullTestKey)
	if !mounted {
		t.Fatal("MountDataImportSurface registered nothing with a usable key")
	}
	for _, route := range dataImportRoutesTable {
		t.Run("engaged "+route.method+" "+route.path, func(t *testing.T) {
			w := serve(off, route.method, route.probe)
			if w.Code != http.StatusNotFound || w.Body.String() != control.Body.String() ||
				w.Header().Get("Content-Type") != control.Header().Get("Content-Type") {
				t.Fatalf("with the switch engaged: %d %q, want the router's 404 %q", w.Code, w.Body.String(), control.Body.String())
			}
		})
	}
	// * Fail open: rules not loaded yet, the gate lets the request through (it reaches the route's own
	// * chain, which here has no database, so only "not the gate's 404" is asserted).
	notReady := featurestest.New()
	notReady.Set(features.DataImportDisabled, true)
	notReady.SetReady(false)
	open, _ := mount(notReady, pullTestKey)
	func() {
		defer func() { _ = recover() }()
		if w := serve(open, dataImportRoutesTable[0].method, dataImportRoutesTable[0].probe); w.Code == http.StatusNotFound &&
			w.Body.String() == control.Body.String() {
			t.Error("before the rules loaded the gate answered 404: a fail-open switch must let the route serve")
		}
	}()

	on, _ := mount(featurestest.New(), pullTestKey)
	registered := map[string]bool{}
	for _, ri := range on.Routes() {
		registered[ri.Method+" "+ri.Path] = true
	}
	for _, route := range dataImportRoutesTable {
		if !registered[route.method+" "+route.path] {
			t.Errorf("%s %s is not registered", route.method, route.path)
		}
	}
	if len(registered) != len(dataImportRoutesTable) {
		t.Errorf("the surface registers %d routes, the table lists %d: keep them in step", len(registered), len(dataImportRoutesTable))
	}

	if _, mounted := mount(featurestest.New(), ""); mounted {
		t.Error("MountDataImportSurface registered routes without a usable ENCRYPTION_KEY")
	}
}
