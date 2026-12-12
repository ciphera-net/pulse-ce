package api

// Umami-specific route-level tests (PULSE-115, M8; design §3.12m8). Kept in their own file, never
// inside data_import_uploads_test.go, so a rebase onto another milestone's own additions to that file
// never has to merge this milestone's content into it.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// createUmamiUpload seeds an upload_raw import for f.site directly at the database layer (the same
// shortcut TestDataImportUploadRoutesAreSiteScoped uses): this test is about the batch route's
// interaction with the server-side cardinality cap and the place-name-miss counter, not about the
// create route's own validation, which TestDataImportUploadCreateRefusals already covers.
func createUmamiUpload(t *testing.T, f *uploadFixture, day string) string {
	t.Helper()
	imp, err := f.db.CreateUploadDataImport(t.Context(), database.NewUploadDataImport{
		SiteID: f.site.ID, Source: "umami", SourceTimezone: "UTC", RangeStart: day, RangeEnd: day,
		Steps:  []database.UploadStep{{Start: day, End: day, Parts: 1}},
		Upload: json.RawMessage(`{"fingerprint":"` + testPrint + `","totals":{},"skipped":{},"visits_are_visitors":false}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return imp.ID
}

// 🔑 M8-m (design §3.12m8 §5, verification #2, §0.2): a day with more than the 1,000-value
// cardinality cap's worth of distinct cities — city is Umami's highest-cardinality dimension by a
// wide margin, and exactly the shape of site the cap-fold bug first surfaced on. The excess row must
// fold into (other) VERBATIM, counted under folded_into_other, and the fold must never look like a
// place-name miss: Umami's cityFn is nil-safe and unconditionally ok (§4 M8-l), so if the cap's own
// (other) row were ever run back through cityFn (a regression pipeline.go's shared guard exists to
// prevent, PULSE-113 M6), it would silently "resolve" without erroring — the miss counter, not the
// stored value, is what would betray that mistake, which is why this test watches the metric
// directly rather than only the stored rows. A genuine region miss in the SAME batch is the control:
// it proves the miss counter still moves when a value truly does not resolve, so "untouched" above
// means something.
//
// MUTATION CHECK: make capUploadDimensions re-run a folded row's ORIGINAL value through
// s.Vocab.City before writing the (other) row, and this goes red on the miss-counter assertion (the
// stored value would still read "(other)" — CleanCityName is nil-safe on any input — so only the
// counter catches it).
func TestDataImportUploadUmamiCityCapNeverCountsAPlaceNameMiss(t *testing.T) {
	f := newUploadFixture(t)
	d := ago(60)
	id := createUmamiUpload(t, f, d)

	const namedCities = 1000 // database.DataImportMaxValuesPerDimensionDay
	dims := make([]map[string]any, 0, namedCities+1+2)
	for i := 0; i < namedCities; i++ {
		dims = append(dims, map[string]any{
			"date": d, "dimension": "city", "value": fmt.Sprintf("City%04d", i), "parent": "US",
			"visitors": 100, "visits": 100, "pageviews": 100,
		})
	}
	// * The 1,001st distinct city, given the fewest visitors of the lot, so it is the one the cap's
	// * ranking (visitors desc, then pageviews, then value, then parent) folds into (other) — never
	// * ambiguous which row this test is asserting on.
	dims = append(dims, map[string]any{
		"date": d, "dimension": "city", "value": "City-the-long-tail-one", "parent": "US",
		"visitors": 1, "visits": 1, "pageviews": 1,
	})
	// * The region control: one value the fixture's place-name index resolves, one it genuinely does
	// * not (BE-ZZZ, the same code TestDataImportPlaceNamesResolveOrStoreUnknown uses) — two distinct
	// * values only, nowhere near the cap, so region is never folded in this batch.
	dims = append(dims,
		map[string]any{"date": d, "dimension": "region", "value": "BE-VOV", "parent": "BE", "visitors": 5, "visits": 5, "pageviews": 5},
		map[string]any{"date": d, "dimension": "region", "value": "BE-ZZZ", "parent": "BE", "visitors": 3, "visits": 3, "pageviews": 3},
	)

	cityMisses := func() float64 { return testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("city")) }
	regionMisses := func() float64 { return testutil.ToFloat64(metrics.DataImportPlaceNameMiss.WithLabelValues("region")) }
	cityBefore, regionBefore := cityMisses(), regionMisses()

	w := send(f.router, http.MethodPost, f.path("/"+id+"/batches"), batchBody(0, 0, map[string]any{"dimensions": dims}))
	if w.Code != http.StatusOK {
		t.Fatalf("batch = %d %s", w.Code, w.Body.String())
	}
	body := uploadBody(t, w)

	// * The genuine miss still counts: the control proves the counter is live, so its silence for
	// * city below is a real result and not a metric nobody is incrementing.
	if got := regionMisses() - regionBefore; got != 1 {
		t.Fatalf("BE-ZZZ (a real, unresolvable region code) moved the region miss counter by %v, want 1", got)
	}
	// * The fold: the cap's (other) row must never have reached cityFn.
	if got := cityMisses() - cityBefore; got != 0 {
		t.Fatalf("the cardinality cap's city fold moved the place-name-miss counter by %v, want 0 — "+
			"the (other) bucket reached a resolver", got)
	}

	applied, ok := body["applied"].(map[string]any)
	if !ok {
		t.Fatalf("no applied in %v", body)
	}
	// * 1,000 named cities + 2 named regions kept; the 1,001st city is folded, not applied.
	if got := applied["dimensions"]; got != float64(namedCities+2) {
		t.Fatalf("applied.dimensions = %v, want %d", got, namedCities+2)
	}
	skipped, _ := body["skipped"].(map[string]any)
	if got := skipped[database.SkipFoldedIntoOther]; got != float64(1) {
		t.Fatalf("skipped.%s = %v, want 1", database.SkipFoldedIntoOther, got)
	}

	var cityRows, cityVisitors int
	if err := f.db.DB().QueryRow(`SELECT count(*), COALESCE(sum(visitors), 0) FROM imported_dimensions
		WHERE import_id = $1 AND dimension = 'city'`, id).Scan(&cityRows, &cityVisitors); err != nil {
		t.Fatal(err)
	}
	// * 1,000 named rows + one (other) row; every visitor the 1,001 source rows carried is still here
	// * (100*1000 named + the folded row's own 1), whichever row it landed on.
	if cityRows != namedCities+1 || cityVisitors != namedCities*100+1 {
		t.Fatalf("stored %d city rows with %d visitors, want %d rows and %d visitors",
			cityRows, cityVisitors, namedCities+1, namedCities*100+1)
	}
	var otherValue string
	var otherVisitors, otherParentEmpty int
	if err := f.db.DB().QueryRow(`SELECT value, visitors, (parent = '')::int FROM imported_dimensions
		WHERE import_id = $1 AND dimension = 'city' AND value = $2`, id, database.DataImportOtherValue).
		Scan(&otherValue, &otherVisitors, &otherParentEmpty); err != nil {
		t.Fatalf("no (other) city row was written: %v", err)
	}
	if otherValue != database.DataImportOtherValue || otherVisitors != 1 || otherParentEmpty != 1 {
		t.Fatalf("(other) row = value %q, visitors %d, empty parent %d; want %q, 1, 1",
			otherValue, otherVisitors, otherParentEmpty, database.DataImportOtherValue)
	}

	var regionRows int
	if err := f.db.DB().QueryRow(`SELECT count(*) FROM imported_dimensions WHERE import_id = $1 AND dimension = 'region'`,
		id).Scan(&regionRows); err != nil {
		t.Fatal(err)
	}
	if regionRows != 2 {
		t.Fatalf("stored %d region rows, want 2 — the cap must not have touched a dimension nowhere near it", regionRows)
	}
}
