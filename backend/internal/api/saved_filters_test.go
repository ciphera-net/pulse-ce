package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// Integration; self-skips without TEST_DATABASE_URL.

const savedFiltersTestValue = "v2:country|is|NO,device|is|mobile"

type savedFiltersEnv struct {
	db       *database.Client
	org      string
	site     *database.Site
	editor   string // role with sites.edit
	reader   string // role without it
	resolver *permissions.Resolver
}

func newSavedFiltersEnv(t *testing.T) *savedFiltersEnv {
	t.Helper()
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	org := dbtesting.SeedOrg(t, db)
	e := &savedFiltersEnv{
		db:       db,
		org:      org,
		site:     dbtesting.SeedSite(t, db, org),
		editor:   seedRoleWithPermissions(t, db, org, []string{"sites.edit"}),
		reader:   seedRoleWithPermissions(t, db, org, []string{"sites.view"}),
		resolver: permissions.NewResolver(db),
	}
	return e
}

// do sends one request through the real mount, as a member of the env's team holding roleID.
func (e *savedFiltersEnv) do(t *testing.T, roleID, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Use(setOrg(e.org), func(c *gin.Context) {
		c.Set("roleID", roleID)
		c.Next()
	})
	MountSavedFiltersSurface(r.Group(""), e.db, func(p permissions.Permission) gin.HandlerFunc {
		return RequirePermission(e.db, e.resolver, p)
	})
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func (e *savedFiltersEnv) create(t *testing.T, siteID, name, filters string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"name": name, "filters": filters})
	return e.do(t, e.editor, http.MethodPost, "/sites/"+siteID+"/saved-filters", string(b))
}

type savedFilterJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Filters   string `json:"filters"`
	CreatedAt string `json:"created_at"`
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("error body is not JSON: %q", w.Body.String())
	}
	return b.Code
}

func (e *savedFiltersEnv) list(t *testing.T, siteID string) []savedFilterJSON {
	t.Helper()
	w := e.do(t, e.reader, http.MethodGet, "/sites/"+siteID+"/saved-filters", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	// An empty list is [], never null.
	if !strings.Contains(w.Body.String(), `"saved_filters":[`) {
		t.Fatalf("list body %q has no saved_filters array", w.Body.String())
	}
	var b struct {
		SavedFilters []savedFilterJSON `json:"saved_filters"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	return b.SavedFilters
}

func TestSavedFilters_CreateListDelete(t *testing.T) {
	e := newSavedFiltersEnv(t)
	site := e.site.ID

	if got := e.list(t, site); len(got) != 0 {
		t.Fatalf("a new site has %d saved filters, want 0", len(got))
	}
	if w := e.do(t, e.reader, http.MethodGet, "/sites/"+site+"/saved-filters", ""); w.Body.String() != `{"saved_filters":[]}` {
		t.Fatalf("empty list body %q, want {\"saved_filters\":[]}", w.Body.String())
	}

	w := e.create(t, site, "  Phones in Norway  ", savedFiltersTestValue)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		SavedFilter savedFilterJSON `json:"saved_filter"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	sf := created.SavedFilter
	if sf.ID == "" || sf.Name != "Phones in Norway" || sf.Filters != savedFiltersTestValue || sf.CreatedAt == "" {
		t.Fatalf("created %+v: want the trimmed name, the filters as sent, an id and a created_at", sf)
	}
	if w := e.create(t, site, "Desktop", "country|is|DE"); w.Code != http.StatusCreated {
		t.Fatalf("create (legacy filters string): %d %s", w.Code, w.Body.String())
	}

	got := e.list(t, site)
	if len(got) != 2 || got[0].Name != "Desktop" || got[1].Name != "Phones in Norway" {
		t.Fatalf("list %+v: want newest first (Desktop, Phones in Norway)", got)
	}

	if w := e.do(t, e.editor, http.MethodDelete, "/sites/"+site+"/saved-filters/"+sf.ID, ""); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("delete: %d %q, want 204 and no body", w.Code, w.Body.String())
	}
	if got := e.list(t, site); len(got) != 1 || got[0].Name != "Desktop" {
		t.Fatalf("after delete: %+v", got)
	}
	if w := e.do(t, e.editor, http.MethodDelete, "/sites/"+site+"/saved-filters/"+sf.ID, ""); w.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d, want 404", w.Code)
	}

	// Audit rows carry the set's name.
	var n int
	if err := e.db.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND resource_type = 'saved_filter'
		AND action IN ('saved_filter_created','saved_filter_deleted') AND payload->>'name' = 'Phones in Norway'`, e.org).Scan(&n); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if n != 2 {
		t.Fatalf("%d audit rows for the Phones in Norway set, want 2 (created and deleted)", n)
	}
}

func TestSavedFilters_Validation(t *testing.T) {
	e := newSavedFiltersEnv(t)
	site := e.site.ID
	longName := strings.Repeat("a", 61)
	cases := []struct {
		label, name, filters, code string
	}{
		{"empty name", "", savedFiltersTestValue, "invalid_name"},
		{"blank name", "   ", savedFiltersTestValue, "invalid_name"},
		{"name over 60 runes", longName, savedFiltersTestValue, "invalid_name"},
		{"control character in name", "bad\nname", savedFiltersTestValue, "invalid_name"},
		{"tab in name", "bad\tname", savedFiltersTestValue, "invalid_name"},
		{"empty filters", "x", "", "invalid_filters"},
		{"v2 prefix only", "x", "v2:", "invalid_filters"},
		{"commas only", "x", "v2:,,", "invalid_filters"},
		{"malformed filter", "x", "v2:country|NO", "invalid_filters"},
		{"unknown dimension", "x", "v2:nonsense|is|NO", "invalid_filters"},
		{"unknown operator", "x", "v2:country|equals|NO", "invalid_filters"},
		{"empty value", "x", "v2:country|is|", "invalid_filters"},
		{"filters over 2000", "x", "v2:country|is|" + strings.Repeat("N", 2000), "invalid_filters"},
	}
	for _, tc := range cases {
		w := e.create(t, site, tc.name, tc.filters)
		if w.Code != http.StatusBadRequest || errCode(t, w) != tc.code {
			t.Errorf("%s: %d %s, want 400 %s", tc.label, w.Code, w.Body.String(), tc.code)
		}
	}
	if w := e.do(t, e.editor, http.MethodPost, "/sites/"+site+"/saved-filters", `{not json`); w.Code != http.StatusBadRequest {
		t.Errorf("bad JSON: %d, want 400", w.Code)
	}
	// 60 runes of multi-byte text is allowed: the limit counts characters, not bytes.
	if w := e.create(t, site, strings.Repeat("é", 60), savedFiltersTestValue); w.Code != http.StatusCreated {
		t.Errorf("60 multi-byte runes: %d %s, want 201", w.Code, w.Body.String())
	}
	if got := e.list(t, site); len(got) != 1 {
		t.Errorf("%d saved filters after the refusals, want only the one accepted", len(got))
	}
}

func TestSavedFilters_DuplicateNameIgnoringCase(t *testing.T) {
	e := newSavedFiltersEnv(t)
	site := e.site.ID
	if w := e.create(t, site, "Phones", savedFiltersTestValue); w.Code != http.StatusCreated {
		t.Fatalf("first: %d", w.Code)
	}
	w := e.create(t, site, "pHONES", "country|is|DE")
	if w.Code != http.StatusConflict || errCode(t, w) != "name_taken" {
		t.Fatalf("same name, other case: %d %s, want 409 name_taken", w.Code, w.Body.String())
	}
	// Another site may use the name.
	other := dbtesting.SeedSite(t, e.db, e.org)
	if w := e.create(t, other.ID, "Phones", savedFiltersTestValue); w.Code != http.StatusCreated {
		t.Fatalf("same name on another site: %d %s, want 201", w.Code, w.Body.String())
	}
}

func TestSavedFilters_LimitOfFifty(t *testing.T) {
	e := newSavedFiltersEnv(t)
	site := e.site.ID
	for i := 0; i < database.MaxSavedFiltersPerSite; i++ {
		if w := e.create(t, site, fmt.Sprintf("set %d", i), savedFiltersTestValue); w.Code != http.StatusCreated {
			t.Fatalf("create %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	w := e.create(t, site, "one too many", savedFiltersTestValue)
	if w.Code != http.StatusConflict || errCode(t, w) != "limit_reached" {
		t.Fatalf("51st: %d %s, want 409 limit_reached", w.Code, w.Body.String())
	}
	if got := e.list(t, site); len(got) != 50 {
		t.Fatalf("%d saved filters, want 50", len(got))
	}
	// Room again after a delete.
	got := e.list(t, site)
	if w := e.do(t, e.editor, http.MethodDelete, "/sites/"+site+"/saved-filters/"+got[0].ID, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := e.create(t, site, "one too many", savedFiltersTestValue); w.Code != http.StatusCreated {
		t.Fatalf("create after a delete: %d %s", w.Code, w.Body.String())
	}
}

// IDOR: an id of another site's row, sent down this site's path, is a 404 and the row survives; a listing never
// shows another site's rows; another team's site is refused.
func TestSavedFilters_CrossSiteAndCrossTeam(t *testing.T) {
	e := newSavedFiltersEnv(t)
	mine := e.site.ID
	sameTeam := dbtesting.SeedSite(t, e.db, e.org)

	w := e.create(t, sameTeam.ID, "theirs", savedFiltersTestValue)
	if w.Code != http.StatusCreated {
		t.Fatalf("seed: %d", w.Code)
	}
	var created struct {
		SavedFilter savedFilterJSON `json:"saved_filter"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	id := created.SavedFilter.ID

	if w := e.do(t, e.editor, http.MethodDelete, "/sites/"+mine+"/saved-filters/"+id, ""); w.Code != http.StatusNotFound {
		t.Fatalf("delete another site's row via this site's path: %d, want 404", w.Code)
	}
	var n int
	if err := e.db.DB().QueryRow(`SELECT count(*) FROM saved_filters WHERE id = $1`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the other site's row must survive: count %d, err %v", n, err)
	}
	if got := e.list(t, mine); len(got) != 0 {
		t.Fatalf("this site lists %d rows, want 0: another site's rows leaked", len(got))
	}

	// A site of another team: the same routes answer 403 and write nothing.
	otherOrg := dbtesting.SeedOrg(t, e.db)
	foreign := dbtesting.SeedSite(t, e.db, otherOrg)
	if w := e.create(t, foreign.ID, "x", savedFiltersTestValue); w.Code != http.StatusForbidden {
		t.Fatalf("create on another team's site: %d, want 403", w.Code)
	}
	if w := e.do(t, e.reader, http.MethodGet, "/sites/"+foreign.ID+"/saved-filters", ""); w.Code != http.StatusForbidden {
		t.Fatalf("list another team's site: %d, want 403", w.Code)
	}
	if w := e.do(t, e.editor, http.MethodDelete, "/sites/"+foreign.ID+"/saved-filters/"+id, ""); w.Code != http.StatusForbidden {
		t.Fatalf("delete via another team's site: %d, want 403", w.Code)
	}
}

func TestSavedFilters_PermissionsAndMalformedIDs(t *testing.T) {
	e := newSavedFiltersEnv(t)
	site := e.site.ID
	w := e.create(t, site, "kept", savedFiltersTestValue)
	var created struct {
		SavedFilter savedFilterJSON `json:"saved_filter"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	id := created.SavedFilter.ID

	body := `{"name":"nope","filters":"` + savedFiltersTestValue + `"}`
	if w := e.do(t, e.reader, http.MethodPost, "/sites/"+site+"/saved-filters", body); w.Code != http.StatusForbidden {
		t.Errorf("POST without sites.edit: %d, want 403", w.Code)
	}
	if w := e.do(t, e.reader, http.MethodDelete, "/sites/"+site+"/saved-filters/"+id, ""); w.Code != http.StatusForbidden {
		t.Errorf("DELETE without sites.edit: %d, want 403", w.Code)
	}
	if w := e.do(t, e.reader, http.MethodGet, "/sites/"+site+"/saved-filters", ""); w.Code != http.StatusOK {
		t.Errorf("GET without sites.edit: %d, want 200", w.Code)
	}
	if got := e.list(t, site); len(got) != 1 || got[0].ID != id {
		t.Errorf("refused writes changed the list: %+v", got)
	}
	if w := e.do(t, e.editor, http.MethodDelete, "/sites/"+site+"/saved-filters/not-a-uuid", ""); w.Code != http.StatusBadRequest {
		t.Errorf("DELETE with a malformed id: %d, want 400", w.Code)
	}
}

// ParseFilters and parseFilterString agree on every string. The saved-filters validation reads the dashboard's
// grammar (parsePageFilterString, event conditions included); TestSavedFiltersAcceptWhatTheDashboardReads pins it.
func TestSavedFilters_ValidationUsesTheStatsParser(t *testing.T) {
	for _, raw := range []string{savedFiltersTestValue, "country|is|NO", "v2:browser|is|Chrome;Firefox", "v2:country|is|a%2Cb", "v2:", "v2:country|NO", "v2:x|is|y", ""} {
		_, msg := parseFilterString(raw)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/?filters="+url.QueryEscape(raw), nil)
		markSiteMember(c, true) // a member read, as on the authenticated routes
		if _, ok := ParseFilters(c); ok != (msg == "") {
			t.Errorf("%q: ParseFilters ok=%v but parseFilterString message %q", raw, ok, msg)
		}
	}
}
