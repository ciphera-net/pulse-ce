package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

const dashboardLayoutTestFunnel = "5b0f0c1e-2c55-4a59-9a43-0a7f6f1d2e3c"

func TestParseDashboardLayout(t *testing.T) {
	ok := []string{
		`[]`,
		`[{"id":"chart","size":"xl"},{"id":"numbers","size":"s","view":"bounce_rate"}]`,
		`[{"id":"funnels","size":"m","funnel":"` + dashboardLayoutTestFunnel + `"}]`,
		`[{"id":"a-widget-retired-later","size":"row"}]`,
		`[{"id":"funnels","size":"s"},{"id":"funnels:2","size":"m"},{"id":"funnels:12","size":"s"}]`,
		`[{"id":"event","size":"s","event":"add_to_cart"},{"id":"event:2","size":"m","event":"404"}]`,
		`[{"id":"event","size":"s","event":"` + strings.Repeat("a", 64) + `"}]`,
	}
	for _, in := range ok {
		if _, msg := ParseDashboardLayout(json.RawMessage(in)); msg != "" {
			t.Errorf("%s refused: %s", in, msg)
		}
	}
	bad := []string{
		``, `null`, `{}`, `"chart"`, `[1]`, `[{"id":"chart"}]`,
		`[{"id":"chart","size":"huge"}]`,
		`[{"id":"Chart","size":"xl"}]`,
		`[{"id":"funnels:","size":"s"}]`,
		`[{"id":"funnels:0","size":"s"}]`,
		`[{"id":"funnels:2:3","size":"s"}]`,
		`[{"id":"chart","size":"xl","colour":"red"}]`,
		`[{"id":"chart","size":"xl","view":"<script>"}]`,
		`[{"id":"funnels","size":"s","funnel":"not-a-uuid"}]`,
		`[{"id":"event","size":"s","event":"add to cart"}]`,
		`[{"id":"event","size":"s","event":"<script>"}]`,
		`[{"id":"event","size":"s","event":"café"}]`,
		`[{"id":"event","size":"s","event":"` + strings.Repeat("a", 65) + `"}]`,
		`[{"id":"chart","size":"xl"}][]`,
		`[` + strings.Repeat(`{"id":"chart","size":"s"},`, MaxDashboardLayoutEntries) + `{"id":"chart","size":"s"}]`,
	}
	for _, in := range bad {
		if _, msg := ParseDashboardLayout(json.RawMessage(in)); msg == "" {
			t.Errorf("%q accepted, want a refusal", in)
		}
	}
	// Re-encoded: what is stored is the five fields, empty ones left out, whitespace gone.
	out, _ := ParseDashboardLayout(json.RawMessage(` [ { "size":"l", "id":"sources", "view":"" } ] `))
	if string(out) != `[{"id":"sources","size":"l"}]` {
		t.Errorf("stored %s", out)
	}
}

type fakePublicLayouts struct{ layout json.RawMessage }

func (f fakePublicLayouts) GetSiteDashboardLayout(context.Context, string) (json.RawMessage, error) {
	return f.layout, nil
}

// A share link shows the team's layout, and the standard dashboard (null) when the team has not arranged one.
func TestDashboardLayout_PublicAnswersTheTeamsLayout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	org := "9a5c6a32-1a41-4d0e-9d38-3d3a1f6a7b10"
	site := &database.Site{ID: "c0a80121-7ac0-4e1c-9f1e-1a2b3c4d5e6f", OrganizationID: &org, IsPublic: true}
	get := func(stored json.RawMessage) string {
		r := gin.New()
		r.GET("/sites/:id/dashboard-layout", func(c *gin.Context) { c.Set(publicShareSiteKey, site); c.Next() },
			PublicDashboardLayoutHandler(fakePublicLayouts{stored}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard-layout", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		return w.Body.String()
	}
	if got := get(json.RawMessage(`[{"id":"chart","size":"l"}]`)); got != `{"layout":[{"id":"chart","size":"l"}]}` {
		t.Errorf("a saved layout: %s", got)
	}
	if got := get(nil); got != `{"layout":null}` {
		t.Errorf("no saved layout: %s, want null", got)
	}
}

// Integration from here; self-skips without TEST_DATABASE_URL.

type dashboardLayoutEnv struct {
	db       *database.Client
	org      string
	site     *database.Site
	editor   string
	reader   string
	resolver *permissions.Resolver
}

func newDashboardLayoutEnv(t *testing.T) *dashboardLayoutEnv {
	t.Helper()
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	org := dbtesting.SeedOrg(t, db)
	return &dashboardLayoutEnv{
		db: db, org: org, site: dbtesting.SeedSite(t, db, org),
		editor:   seedRoleWithPermissions(t, db, org, []string{"sites.edit"}),
		reader:   seedRoleWithPermissions(t, db, org, []string{"sites.view"}),
		resolver: permissions.NewResolver(db),
	}
}

func (e *dashboardLayoutEnv) do(t *testing.T, roleID, method, siteID, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.doQuery(t, roleID, method, siteID, "", body)
}

// doQuery is do with a query string (a reset's ?base=).
func (e *dashboardLayoutEnv) doQuery(t *testing.T, roleID, method, siteID, query, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Use(setOrg(e.org), func(c *gin.Context) { c.Set("roleID", roleID); c.Next() })
	MountDashboardLayoutSurface(r.Group(""), e.db, func(p permissions.Permission) gin.HandlerFunc {
		return RequirePermission(e.db, e.resolver, p)
	})
	req := httptest.NewRequest(method, "/sites/"+siteID+"/dashboard-layout"+query, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// memberAnswer is a member's dashboard-layout answer, decoded.
type memberAnswer struct {
	Layout   json.RawMessage `json:"layout"`
	Revision string          `json:"revision"`
	Code     string          `json:"code"`
}

func decodeAnswer(t *testing.T, w *httptest.ResponseRecorder) memberAnswer {
	t.Helper()
	var a memberAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("answer %q: %v", w.Body.String(), err)
	}
	return a
}

func TestDashboardLayout_ArrangeReadReset(t *testing.T) {
	e := newDashboardLayoutEnv(t)
	if w := e.do(t, e.reader, http.MethodGet, e.site.ID, ""); w.Code != 200 || w.Body.String() != `{"layout":null,"revision":""}` {
		t.Fatalf("a site never arranged: %d %s, want the standard dashboard (null, no revision)", w.Code, w.Body)
	}
	body := `{"layout":[{"id":"chart","size":"l"},{"id":"sources","size":"s","view":"channels"}]}`
	w := e.do(t, e.editor, http.MethodPut, e.site.ID, body)
	if w.Code != 200 {
		t.Fatalf("arrange: %d %s", w.Code, w.Body)
	}
	saved := decodeAnswer(t, w)
	w = e.do(t, e.reader, http.MethodGet, e.site.ID, "")
	read := decodeAnswer(t, w)
	if w.Code != 200 || string(read.Layout) != `[{"id":"chart","size":"l"},{"id":"sources","size":"s","view":"channels"}]` {
		t.Fatalf("every member reads the team's layout: %d %s", w.Code, w.Body)
	}
	if read.Revision == "" || read.Revision != saved.Revision {
		t.Fatalf("the read's revision %q, the save's %q: want the same, not empty", read.Revision, saved.Revision)
	}
	if w := e.do(t, e.editor, http.MethodPut, e.site.ID, `{"layout":[{"id":"chart","size":"xl"}]}`); w.Code != 200 {
		t.Fatalf("re-arrange: %d", w.Code)
	}
	var n int
	if err := e.db.DB().QueryRow(`SELECT count(*) FROM site_dashboard_layouts WHERE site_id = $1`, e.site.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one row per site: %d, %v", n, err)
	}
	if w := e.do(t, e.editor, http.MethodDelete, e.site.ID, ""); w.Code != 200 || w.Body.String() != `{"layout":null,"revision":""}` {
		t.Fatalf("reset: %d %s", w.Code, w.Body)
	}
	if w := e.do(t, e.reader, http.MethodGet, e.site.ID, ""); w.Body.String() != `{"layout":null,"revision":""}` {
		t.Fatalf("after reset: %s", w.Body)
	}
	if err := e.db.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action IN ('site_dashboard_layout_changed','site_dashboard_layout_reset')`, e.org).Scan(&n); err != nil || n != 3 {
		t.Fatalf("audit rows: %d, %v, want 3", n, err)
	}
}

func TestDashboardLayout_PermissionsValidationAndTeams(t *testing.T) {
	e := newDashboardLayoutEnv(t)
	if w := e.do(t, e.reader, http.MethodPut, e.site.ID, `{"layout":[]}`); w.Code != http.StatusForbidden {
		t.Fatalf("arrange without sites.edit: %d, want 403", w.Code)
	}
	if w := e.do(t, e.reader, http.MethodDelete, e.site.ID, ""); w.Code != http.StatusForbidden {
		t.Fatalf("reset without sites.edit: %d, want 403", w.Code)
	}
	if w := e.do(t, e.editor, http.MethodPut, e.site.ID, `{"layout":[{"id":"chart","size":"huge"}]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a bad size: %d, want 400", w.Code)
	}
	if w := e.do(t, e.editor, http.MethodPut, "not-a-uuid", `{"layout":[]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a malformed site id: %d, want 400", w.Code)
	}
	foreign := dbtesting.SeedSite(t, e.db, dbtesting.SeedOrg(t, e.db))
	if w := e.do(t, e.editor, http.MethodPut, foreign.ID, `{"layout":[]}`); w.Code != http.StatusForbidden {
		t.Fatalf("another team's site: %d, want 403", w.Code)
	}
	if w := e.do(t, e.reader, http.MethodGet, foreign.ID, ""); w.Code != http.StatusForbidden {
		t.Fatalf("read another team's site: %d, want 403", w.Code)
	}
}

// Two people arranging at once (review I3): a save names the revision it started from, and one that no longer matches
// is refused with the layout stored now. A save without a base (Keep mine, a copy to another site) still writes.
func TestDashboardLayout_ASaveFromAnOlderLayoutIsRefused(t *testing.T) {
	e := newDashboardLayoutEnv(t)
	put := func(base string, layout string) *httptest.ResponseRecorder {
		body := `{"layout":` + layout + `,"base":` + base + `}`
		if base == "" {
			body = `{"layout":` + layout + `}`
		}
		return e.do(t, e.editor, http.MethodPut, e.site.ID, body)
	}
	// Both started from the standard dashboard: the first save lands, the second is told.
	w := put(`""`, `[{"id":"chart","size":"xl"}]`)
	if w.Code != 200 {
		t.Fatalf("first save from the standard dashboard: %d %s", w.Code, w.Body)
	}
	first := decodeAnswer(t, w)
	w = put(`""`, `[{"id":"pages","size":"l"}]`)
	if w.Code != http.StatusConflict {
		t.Fatalf("second save from the standard dashboard: %d %s, want 409", w.Code, w.Body)
	}
	if a := decodeAnswer(t, w); a.Code != "layout_changed" || a.Revision != first.Revision || string(a.Layout) != `[{"id":"chart","size":"xl"}]` {
		t.Fatalf("the 409 carries the layout stored now: %s", w.Body)
	}
	// A save from the current revision lands and moves it; one from the old revision is refused.
	w = put(`"`+first.Revision+`"`, `[{"id":"sources","size":"l"}]`)
	if w.Code != 200 {
		t.Fatalf("save from the current revision: %d %s", w.Code, w.Body)
	}
	second := decodeAnswer(t, w)
	if second.Revision == first.Revision {
		t.Fatalf("a save did not move the revision (%s)", second.Revision)
	}
	if w = put(`"`+first.Revision+`"`, `[{"id":"live","size":"s"}]`); w.Code != http.StatusConflict {
		t.Fatalf("save from a stale revision: %d %s, want 409", w.Code, w.Body)
	}
	// Keep mine: no base, whatever is stored is replaced.
	w = put("", `[{"id":"live","size":"s"}]`)
	if w.Code != 200 {
		t.Fatalf("keep mine: %d %s", w.Code, w.Body)
	}
	third := decodeAnswer(t, w)
	// A reset from a stale revision is refused; from the current one it lands; again, it is already done.
	if w = e.doQuery(t, e.editor, http.MethodDelete, e.site.ID, "?base="+second.Revision, ""); w.Code != http.StatusConflict {
		t.Fatalf("reset from a stale revision: %d %s, want 409", w.Code, w.Body)
	}
	if w = e.doQuery(t, e.editor, http.MethodDelete, e.site.ID, "?base="+third.Revision, ""); w.Code != 200 {
		t.Fatalf("reset from the current revision: %d %s", w.Code, w.Body)
	}
	if w = e.doQuery(t, e.editor, http.MethodDelete, e.site.ID, "?base="+third.Revision, ""); w.Code != 200 {
		t.Fatalf("reset of a layout already reset: %d %s, want 200 (the result is the same)", w.Code, w.Body)
	}
	// A reset from the standard dashboard while a layout exists is refused.
	if w = put("", `[{"id":"chart","size":"l"}]`); w.Code != 200 {
		t.Fatalf("save: %d", w.Code)
	}
	if w = e.doQuery(t, e.editor, http.MethodDelete, e.site.ID, "?base=", ""); w.Code != http.StatusConflict {
		t.Fatalf("reset from the standard dashboard over a saved layout: %d %s, want 409", w.Code, w.Body)
	}
	// A base that is not a revision is a bad request, for a save and a reset.
	if w = put(`"yesterday"`, `[]`); w.Code != http.StatusBadRequest {
		t.Fatalf("a save with a bad base: %d, want 400", w.Code)
	}
	if w = e.doQuery(t, e.editor, http.MethodDelete, e.site.ID, "?base=-1", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("a reset with a bad base: %d, want 400", w.Code)
	}
	// Only what landed is audited: 4 saves and 2 resets (the second reset found nothing to remove and is still a
	// reset, as an unconditional one always was). The 409s and 400s wrote nothing.
	var n int
	if err := e.db.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action IN ('site_dashboard_layout_changed','site_dashboard_layout_reset')`, e.org).Scan(&n); err != nil || n != 6 {
		t.Fatalf("audit rows: %d, %v, want 6", n, err)
	}
}
