package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// testJourneyOrg is the owning org for the mock site; journeys reads are member-strict.
const testJourneyOrg = "00000000-0000-0000-0000-0000000000aa"

// * mockJourneyStore mocks JourneyQueryStore for handler tests, and the Journeys reads
// * (journeysReader) the handlers are built with in these tests (journeyFlowHandler /
// * journeyEntryPointsHandler), standing in for the read router's ClickHouse arms.
type mockJourneyStore struct {
	getSiteByID func(ctx context.Context, siteID string) (*database.Site, error)
	entryPoints func(ctx context.Context, siteID string, startDate, endDate time.Time, filters []database.DimensionFilter) ([]*database.EntryPoint, error)
	flow        func(ctx context.Context, siteID string, startDate, endDate time.Time, depth int, entryPath string, filters []database.DimensionFilter) (database.JourneyFlow, error)
	dataWindows func(ctx context.Context, site *database.Site, now time.Time) (database.SiteDataWindows, error)
}

// GetSiteDataWindows serves period=all. Default: every surface has 1 Mar–today.
func (m *mockJourneyStore) GetSiteDataWindows(ctx context.Context, site *database.Site, now time.Time) (database.SiteDataWindows, error) {
	if m.dataWindows != nil {
		return m.dataWindows(ctx, site, now)
	}
	w := database.SiteDataWindows{}
	for _, s := range database.AllSurfaces {
		w[s] = &database.DayWindow{From: "2026-03-01", Through: now.UTC().Format("2006-01-02")}
	}
	return w, nil
}

func (m *mockJourneyStore) GetSiteByID(ctx context.Context, siteID string) (*database.Site, error) {
	if m.getSiteByID != nil {
		return m.getSiteByID(ctx, siteID)
	}
	// * Default: a public site so handlers pass access checks without auth.
	org := testJourneyOrg
	return &database.Site{ID: testSiteIDUUID, Domain: "example.com", UserID: "u1", OrganizationID: &org, IsPublic: true, Timezone: "UTC"}, nil
}

func (m *mockJourneyStore) EntryPoints(ctx context.Context, siteID string, startDate, endDate time.Time, pf database.PageFilters) ([]*database.EntryPoint, error) {
	if m.entryPoints != nil {
		return m.entryPoints(ctx, siteID, startDate, endDate, pf.Dimensions)
	}
	return nil, nil
}

func (m *mockJourneyStore) Flow(ctx context.Context, siteID string, startDate, endDate time.Time, depth int, entryPath string, pf database.PageFilters) (database.JourneyFlow, error) {
	if m.flow != nil {
		return m.flow(ctx, siteID, startDate, endDate, depth, entryPath, pf.Dimensions)
	}
	return database.NewJourneyFlow(depth), nil
}

func TestJourneyEntryPoints_ThreadsFilters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var gotFilters []database.DimensionFilter
	db := &mockJourneyStore{
		entryPoints: func(ctx context.Context, siteID string, s, e time.Time, filters []database.DimensionFilter) ([]*database.EntryPoint, error) {
			gotFilters = filters
			return []*database.EntryPoint{{Path: "/", SessionCount: 5}}, nil
		},
	}
	router := gin.New()
	router.Use(setOrg(testJourneyOrg))
	router.GET("/sites/:id/journeys/entry-points", journeyEntryPointsHandler(db, db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/journeys/entry-points?filters=device%7Cis%7Cmobile", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", w.Code, w.Body.String())
	}
	if len(gotFilters) != 1 || gotFilters[0].Dimension != "device" {
		t.Errorf("filter not threaded into entry points: %+v", gotFilters)
	}
}

func TestJourneyEntryPoints_UnsupportedDimension_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockJourneyStore{}
	router := gin.New()
	router.Use(setOrg(testJourneyOrg))
	router.GET("/sites/:id/journeys/entry-points", journeyEntryPointsHandler(db, db))

	req := httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/journeys/entry-points?filters=os%7Cis%7CmacOS", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for unsupported dimension, got %d", w.Code)
	}
}

// ─── /journeys/flow (an internal note §12.9) ──────────────

func flowRouter(db *mockJourneyStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(setOrg(testJourneyOrg))
	r.GET("/sites/:id/journeys/flow", journeyFlowHandler(db, db))
	return r
}

// The production handlers read through the read router, and Journeys have no Postgres
// implementation: with no router installed (or journeys_read not on) both routes answer the
// classified 500 — never a 200 with rows, and never an empty 200 that would read as "no journeys".
//
// MUTATION CHECK: a Postgres leaf returning an empty value instead of ErrJourneysNotOnPostgres
// turns both answers into 200s.
func TestJourneysRoutesWithNoClickHouseAnswerAnErrorNeverAnEmptyChart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	database.SetCHReadModeResolver(nil)
	db := &mockJourneyStore{}
	r := gin.New()
	r.Use(setOrg(testJourneyOrg))
	r.GET("/sites/:id/journeys/flow", GetJourneyFlowHandler(db))
	r.GET("/sites/:id/journeys/entry-points", GetJourneyEntryPointsHandler(db))
	for _, path := range []string{"/journeys/flow", "/journeys/entry-points"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+path, nil))
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s with no ClickHouse: %d %s — want the classified 500", path, w.Code, w.Body.String())
		}
	}
}

// Depth is clamped to the UI's 2–6, never refused, and a value that is not a number reads as the
// default — the deleted /transitions' parseIntParam rule, with 6 where it allowed 10.
//
// MUTATION CHECK: GetJourneyFlowHandler's max back to 10 fails the 7/10/99 rows; its min to 1 fails
// "1"/"0"/"-3"; a 400 on garbage fails "abc"/"4.5"/"".
func TestJourneyFlow_DepthIsClampedToTheUILadderNeverRefused(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", 5}, {"2", 2}, {"4", 4}, {"6", 6}, {"7", 6}, {"10", 6}, {"99", 6},
		{"1", 2}, {"0", 2}, {"-3", 2}, {"abc", 5}, {"4.5", 5},
	} {
		got := -1
		db := &mockJourneyStore{flow: func(_ context.Context, _ string, _, _ time.Time, depth int, _ string, _ []database.DimensionFilter) (database.JourneyFlow, error) {
			got = depth
			return database.NewJourneyFlow(depth), nil
		}}
		path := "/sites/" + testSiteIDUUID + "/journeys/flow"
		if tc.raw != "" {
			path += "?depth=" + tc.raw
		}
		w := httptest.NewRecorder()
		flowRouter(db).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || got != tc.want {
			t.Errorf("depth=%q: %d, read depth %d — want 200 and %d", tc.raw, w.Code, got, tc.want)
			continue
		}
		var body database.JourneyFlow
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Depth != tc.want || len(body.Columns) != tc.want {
			t.Errorf("depth=%q: body depth %d with %d columns (%v) — want %d and %d", tc.raw, body.Depth, len(body.Columns), err, tc.want, tc.want)
		}
	}
}

// The entry page and the filters reach the reader exactly as the deleted /transitions threaded
// them; min_sessions is not read (every total is exact; a floor would only hide sessions).
func TestJourneyFlow_ThreadsTheEntryPageAndFiltersAndIgnoresMinSessions(t *testing.T) {
	var gotEntry string
	var gotFilters []database.DimensionFilter
	db := &mockJourneyStore{flow: func(_ context.Context, _ string, _, _ time.Time, depth int, entry string, filters []database.DimensionFilter) (database.JourneyFlow, error) {
		gotEntry, gotFilters = entry, filters
		return database.NewJourneyFlow(depth), nil
	}}
	w := httptest.NewRecorder()
	flowRouter(db).ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/sites/"+testSiteIDUUID+"/journeys/flow?depth=4&min_sessions=7&entry_path=%2Fpricing&filters=country%7Cis%7CBE", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d (%s)", w.Code, w.Body.String())
	}
	if gotEntry != "/pricing" || len(gotFilters) != 1 || gotFilters[0].Dimension != "country" || gotFilters[0].Values[0] != "BE" {
		t.Errorf("entry %q, filters %+v — want /pricing and country is BE", gotEntry, gotFilters)
	}
}

// browser is a valid stats dimension but not a journeys one: a 400 whose hint names the three the
// Journeys tables carry (the check the deleted /transitions test made, kept here).
func TestJourneyFlow_UnsupportedDimension_Returns400WithHint(t *testing.T) {
	db := &mockJourneyStore{flow: func(context.Context, string, time.Time, time.Time, int, string, []database.DimensionFilter) (database.JourneyFlow, error) {
		t.Error("the reader ran for a dimension journeys cannot serve")
		return database.JourneyFlow{}, nil
	}}
	w := httptest.NewRecorder()
	flowRouter(db).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/journeys/flow?filters=browser%7Cis%7CFirefox", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d %s — want 400 with the supported dimensions", w.Code, w.Body.String())
	}
	var body struct {
		Error               string   `json:"error"`
		SupportedDimensions []string `json:"supported_dimensions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if !reflect.DeepEqual(body.SupportedDimensions, database.JourneyFilterDimensions) || len(body.SupportedDimensions) != 3 {
		t.Errorf("supported_dimensions %v — want the three journeys dimensions %v", body.SupportedDimensions, database.JourneyFilterDimensions)
	}
}

// The wire shape, byte for byte: pages as [path, sessions], links as [hop, from, to, sessions]
// with −1 for (other), every column present. This is the contract the frontend is built against.
func TestJourneyFlow_WireShape(t *testing.T) {
	db := &mockJourneyStore{flow: func(context.Context, string, time.Time, time.Time, int, string, []database.DimensionFilter) (database.JourneyFlow, error) {
		f := database.NewJourneyFlow(3)
		for _, c := range []struct {
			col, total, pages int
			top               []database.JourneyFlowPage
		}{
			{0, 9, 3, []database.JourneyFlowPage{{Path: "/", Sessions: 6}, {Path: "/blog/\"a\"", Sessions: 2}}},
			{1, 9, 2, []database.JourneyFlowPage{{Path: "/pricing", Sessions: 5}, {Path: "/docs", Sessions: 4}}},
		} {
			if err := f.SetColumn(c.col, c.total, c.pages, c.top); err != nil {
				t.Fatal(err)
			}
		}
		for _, l := range []database.JourneyFlowLink{{Hop: 0, From: 0, To: 0, Sessions: 5}, {Hop: 0, From: 1, To: 1, Sessions: 2}, {Hop: 0, From: -1, To: 1, Sessions: 1}, {Hop: 0, From: 0, To: 1, Sessions: 1}} {
			if err := f.AddLink(l); err != nil {
				t.Fatal(err)
			}
		}
		// The visits that saw one page only (PUL-85): 3 on "/", 2 on pages outside column 0's top.
		for _, o := range [][2]int{{0, 3}, {database.JourneyFlowOther, 2}} {
			if err := f.AddEntryOnly(o[0], o[1]); err != nil {
				t.Fatal(err)
			}
		}
		return f, nil
	}}
	w := httptest.NewRecorder()
	flowRouter(db).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+testSiteIDUUID+"/journeys/flow?depth=3", nil))
	want := `{"depth":3,"total_sessions":9,"columns":[` +
		`{"total_sessions":9,"pages":3,"top":[["/",6],["/blog/\"a\"",2]],"other_sessions":1,"other_pages":1},` +
		`{"total_sessions":9,"pages":2,"top":[["/pricing",5],["/docs",4]],"other_sessions":0,"other_pages":0},` +
		`{"total_sessions":0,"pages":0,"top":[],"other_sessions":0,"other_pages":0}],` +
		`"links":[[0,0,0,5],[0,1,1,2],[0,-1,1,1],[0,0,1,1]],"entry_only":[3,0],"entry_only_other":2}`
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("got %d\n%s\nwant\n%s", w.Code, w.Body.String(), want)
	}
	var back database.JourneyFlow
	if err := json.Unmarshal(w.Body.Bytes(), &back); err != nil {
		t.Fatal(err)
	}
	again, _ := json.Marshal(back)
	if string(again) != want {
		t.Fatalf("round trip changed the body:\n%s", again)
	}
}
