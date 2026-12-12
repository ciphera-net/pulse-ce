package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// mockPagesStore returns constructed rows so the export can be tested against
// exact visitor counts rather than against whatever a live database holds.
type mockPagesStore struct {
	noImports
	site       *database.Site
	pages      []*database.TopPageWithVisitors
	err        error
	gotFilters []database.DimensionFilter
	queried    bool
}

func (m *mockPagesStore) GetSiteByID(context.Context, string) (*database.Site, error) {
	return m.site, nil
}

func (m *mockPagesStore) GetTopPagesWithVisitors(_ context.Context, _ string, _, _ time.Time, _ int, filters []database.DimensionFilter) ([]*database.TopPageWithVisitors, error) {
	m.queried = true
	m.gotFilters = filters
	return m.pages, m.err
}

// * The shipped top-pages export took filters through the INTERNAL v2: DSL —
// * all seventeen dimensions, uncapped, and with no minimum cell size. Top
// * pages is a breakdown, one row per path, so a filtered query returns exactly
// * the shape the floor (removed on 21-10-2026, D8) existed to prevent.
// *
// * Measured against production 07-08-2026 with a real key: six filter
// * dimensions were accepted with a 200, and a two-dimension filter returned a
// * path with two pageviews. That is a description of a person.
// *
// * These tests run against the handler's own parsing rather than a live
// * database, because what has to hold is the refusal — a request that gets as
// * far as a query has already lost.
func pagesExportRouter(t *testing.T, store *mockPagesStore) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: liveKey()}))
	g.GET("/sites/:id/export/pages", APIKeyExportPagesHandler(store))
	return r
}

func pagesStore(pages ...*database.TopPageWithVisitors) *mockPagesStore {
	org := testOrgA
	return &mockPagesStore{
		site:  &database.Site{ID: testSiteA, OrganizationID: &org, Timezone: "Europe/Brussels"},
		pages: pages,
	}
}

func callPagesExportWith(t *testing.T, store *mockPagesStore, query string) *httptest.ResponseRecorder {
	t.Helper()
	return callAuthed(t, pagesExportRouter(t, store),
		"/api/public/v1/sites/"+testSiteA+"/export/pages?from=2026-08-01&to=2026-08-07&"+query)
}

func callPagesExport(t *testing.T, query string) *httptest.ResponseRecorder {
	t.Helper()
	return callPagesExportWith(t, pagesStore(), query)
}

func page(path string, pageviews, visitors int) *database.TopPageWithVisitors {
	return &database.TopPageWithVisitors{Path: path, Pageviews: pageviews, Visitors: visitors}
}

// * The legacy syntax is refused, not translated and not ignored.
// *
// * Ignoring it would be the dangerous option: the query would run UNFILTERED
// * and return the whole site's pages to a caller who asked for a slice, with a
// * 200 and no indication that the filter had been dropped.
func TestAPIKeyPagesExportRefusesTheLegacyFilterSyntax(t *testing.T) {
	rec := callPagesExport(t, "filters=v2:country%7Cis%7CBE")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "legacy_filter_syntax") {
		t.Errorf("body %s does not carry the documented code", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "filter=") {
		t.Errorf("the refusal should name the replacement syntax: %s", rec.Body.String())
	}
}

// * An empty filters= is still the legacy parameter and still refused. Treating
// * it as absent would leave a way to probe whether the refusal is present.
func TestAPIKeyPagesExportRefusesAnEmptyLegacyFilter(t *testing.T) {
	if rec := callPagesExport(t, "filters="); rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 for a present-but-empty filters=", rec.Code)
	}
}

// * The dimension cap now applies here too. This is the exact request that
// * production accepted with a 200 on 07-08-2026.
func TestAPIKeyPagesExportCapsFilterDimensions(t *testing.T) {
	rec := callPagesExport(t,
		"filter=country==BE&filter=browser==Chrome&filter=device==desktop")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "too_many_filter_dimensions") {
		t.Errorf("body %s does not carry the documented code", rec.Body.String())
	}
}

// * Six dimensions, the other shape production accepted.
func TestAPIKeyPagesExportRefusesSixDimensions(t *testing.T) {
	rec := callPagesExport(t,
		"filter=country==BE&filter=browser==Chrome&filter=device==desktop"+
			"&filter=os==macOS&filter=language==en-GB&filter=timezone==Europe/Brussels")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
}

// * Two dimensions is the documented maximum and must still be allowed —
// * a cap that refuses the legitimate case is a cap nobody keeps.
func TestAPIKeyPagesExportAllowsTwoDimensions(t *testing.T) {
	store := pagesStore(page("/", 40, 30))
	rec := callPagesExportWith(t, store, "filter=country==BE&filter=browser==Chrome")

	if rec.Code != http.StatusOK {
		t.Fatalf("two dimensions were refused with %d: %s", rec.Code, rec.Body.String())
	}
	if !store.queried {
		t.Error("a permitted request never reached the query")
	}
	if len(store.gotFilters) != 2 {
		t.Errorf("handler passed %d filters to the query, want 2", len(store.gotFilters))
	}
}

// * Under a filter every row is exported, the small ones too (D8, 21-10-2026: the five-visitor
// * floor that withheld a filtered row under five is gone), in CSV and in JSON. The three headers
// * a filtered export always sent stay, saying what is now always true: no minimum cell size,
// * nothing withheld.
// *
// * MUTATION CHECK: drop filtered rows under five again and the 1- and 3-visitor paths go
// * missing from both formats.
func TestAPIKeyPagesExportKeepsSmallFilteredRows(t *testing.T) {
	rows := func() *mockPagesStore {
		return pagesStore(
			page("/", 120, 44),
			page("/pricing", 30, 12),
			page("/checkout/confirm", 9, 1),
			page("/account/settings", 6, 3),
		)
	}

	rec := callPagesExportWith(t, rows(), "filter=country==BE&filter=browser==Chrome")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"/,120", "/pricing,30", "/checkout/confirm,9", "/account/settings,6"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("row %s missing from the CSV:\n%s", want, rec.Body.String())
		}
	}
	for header, want := range map[string]string{"X-Pulse-Min-Cell-Size": "0", "X-Pulse-Suppressed-Rows": "0", "X-Pulse-Suppressed-Pageviews": "0"} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}

	rec = callPagesExportWith(t, rows(), "filter=country==BE&format=json")
	for _, want := range []string{`"path":"/checkout/confirm"`, `"path":"/account/settings"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s missing from the JSON:\n%s", want, rec.Body.String())
		}
	}
}

// * Unfiltered, the export sends none of those headers, as it never has, and every row.
func TestAPIKeyPagesExportUnfilteredSendsNoSuppressionHeaders(t *testing.T) {
	store := pagesStore(page("/", 120, 44), page("/about", 1, 1))

	rec := callPagesExportWith(t, store, "")
	if !strings.Contains(rec.Body.String(), "/about,1") {
		t.Errorf("an unfiltered single-visitor row is missing:\n%s", rec.Body.String())
	}
	for _, h := range []string{"X-Pulse-Suppressed-Rows", "X-Pulse-Suppressed-Pageviews", "X-Pulse-Min-Cell-Size"} {
		if rec.Header().Get(h) != "" {
			t.Errorf("%s was sent on an unfiltered export", h)
		}
	}
}

// * The date-range guardrails still hold on this path, in the documented error
// * shape rather than the dashboard's flat one.
func TestAPIKeyPagesExportRangeErrorsUseTheDocumentedShape(t *testing.T) {
	tests := map[string]string{
		"inverted range":  "from=2026-08-07&to=2026-08-01",
		"over the cap":    "from=2024-01-01&to=2026-08-07",
		"missing dates":   "",
		"malformed dates": "from=01-08-2026&to=07-08-2026",
	}

	for name, query := range tests {
		t.Run(name, func(t *testing.T) {
			rec := callAuthed(t, pagesExportRouter(t, pagesStore()),
				"/api/public/v1/sites/"+testSiteA+"/export/pages?"+query)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"type":"invalid_request"`) {
				t.Errorf("body %s is not the documented error shape", rec.Body.String())
			}
		})
	}
}
