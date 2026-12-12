package database_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// * The imported-history read seam (PULSE-83 M3 / PULSE-101; design
// * an internal note §3.5–§3.7). Every rule here is SQL —
// * a FULL OUTER JOIN before a LIMIT, a clip computed in the site's zone, a month count chosen
// * over its days — so only a real Postgres can hold it. Imports are seeded through M1's own
// * functions (CreateDataImport → StoreDataImportPlan → ApplyDataImportStep → CompleteDataImport),
// * never by writing the tables by hand.

// seamValues is one visitor profile across every importable dimension.
type seamValues struct {
	path, referrer, country, region, city, browser, os, device, language, screen string
	utmSource, utmMedium, utmCampaign                                            string
}

var (
	// seamShared is on BOTH instruments: two native sessions, and an imported row per dimension.
	seamShared = seamValues{"/shared", "shared.example", "BE", "Flanders", "Ghent", "Firefox", "Linux", "desktop", "nl", "1920x1080", "news", "email", "launch"}
	// seamNative is native only: one session.
	seamNative = seamValues{"/native", "native.example", "NL", "Utrecht", "Utrecht", "Safari", "iOS", "mobile", "fr", "390x844", "native", "display", "nat"}
	// seamImported is imported only, and outweighs both native keys: it must rank FIRST, and a
	// merge after a native top-N would drop it.
	seamImported = seamValues{"/imported", "imported.example", "DE", "Bavaria", "Munich", "Chrome", "Windows", "tablet", "de", "1366x768", "imported", "cpc", "imp"}
)

// seamDay is the UTC calendar day n days before today.
func seamDay(n int) string {
	return time.Now().UTC().AddDate(0, 0, -n).Format("2006-01-02")
}

// dayRange is the product's own range over [from, through] in loc: the first day's midnight to
// the last day's final microsecond (internal/api/period.go).
func dayRange(t *testing.T, from, through string, loc *time.Location) (time.Time, time.Time) {
	t.Helper()
	s, err := time.ParseInLocation("2006-01-02", from, loc)
	if err != nil {
		t.Fatal(err)
	}
	e, err := time.ParseInLocation("2006-01-02", through, loc)
	if err != nil {
		t.Fatal(err)
	}
	return s, e.AddDate(0, 0, 1).Add(-time.Microsecond)
}

// seamSite seeds a site in tz keeping `retention` months, its team's plan's: 6, 12 or 24
// (dbtesting.SetSiteRetention). No site keeps everything since 06-11-2026; 24 is the longest.
func seamSite(t *testing.T, db *database.Client, tz string, retention int) *database.Site {
	t.Helper()
	org := dbtesting.SeedOrg(t, db)
	s := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, s.ID, tz); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	dbtesting.SetSiteRetention(t, db, s.ID, retention)
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, s.ID)
	})
	return loadSite(t, db, s.ID)
}

func loadSite(t *testing.T, db *database.Client, id string) *database.Site {
	t.Helper()
	s, err := db.GetSiteByID(context.Background(), id)
	if err != nil || s == nil {
		t.Fatalf("load site: %v", err)
	}
	return s
}

// seedImport creates a COMPLETED import of [from, through] on the source's calendar (sourceTZ),
// planned before the first native pageview at nativeStart, holding rows — through M1's own
// functions. It holds no credential (an upload's shape), so it queues nothing for revocation.
func seedImport(t *testing.T, db *database.Client, siteID, from, through, sourceTZ string, nativeStart *time.Time, rows database.ImportedRows) *database.DataImport {
	t.Helper()
	ctx := context.Background()
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: siteID, Source: sourceid.GA4})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: sourceTZ,
		RangeStart: from, RangeEnd: through, NativeStartAt: nativeStart,
		Steps: []json.RawMessage{step("all", from, through)},
	}); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{
		ImportID: imp.ID, Step: 0, Offset: 0, Returned: 1, Exhausted: true, Report: "all", Rows: rows,
	}); err != nil {
		t.Fatalf("apply rows: %v", err)
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete import: %v", err)
	}
	return imp
}

// seamRows is one profile's imported rows for a day: one row per importable dimension and one
// tagged acquisition tuple, all carrying (visitors, visits, pageviews).
func seamRows(date string, v seamValues, visitors, visits, pageviews int) database.ImportedRows {
	var out database.ImportedRows
	add := func(dim, parent, value string) {
		vi, pv := visits, pageviews
		out.Dimensions = append(out.Dimensions, database.ImportedDimension{
			Date: date, Dimension: dim, Parent: parent, Value: value, Visitors: visitors, Visits: &vi, Pageviews: &pv,
		})
	}
	add("page", "", v.path)
	add("entry_page", "", v.path)
	add("exit_page", "", v.path)
	add("country", "", v.country)
	add("region", v.country, v.region)
	add("city", v.country, v.city)
	add("browser", "", v.browser)
	add("os", "", v.os)
	add("device", "", v.device)
	add("language", "", v.language)
	add("screen_resolution", "", v.screen)
	src, med, camp := v.utmSource, v.utmMedium, v.utmCampaign
	out.Acquisition = append(out.Acquisition, database.ImportedAcquisition{
		Date: date, Referrer: v.referrer, UTMSource: &src, UTMMedium: &med, UTMCampaign: &camp,
		SrcSource: v.referrer, SrcMedium: med, SrcCampaign: camp, SrcChannelGroup: "(test)",
		Visitors: visitors, Visits: visits, Pageviews: pageviews,
	})
	return out
}

// provOf builds a provenance; "" is null (M4-a: nothing to say is null, never "").
func provOf(included bool, from, through, source, reason string) database.ImportedProvenance {
	opt := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	return database.ImportedProvenance{Included: included, From: opt(from), Through: opt(through), Source: opt(source), Reason: opt(reason)}
}

// strOf reads a nullable provenance string, "" for null.
func strOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// provJSON is a provenance as its wire JSON, for failure messages (%+v would print pointers).
func provJSON(p database.ImportedProvenance) string {
	b, _ := json.Marshal(p)
	return string(b)
}

func joinRows(parts ...database.ImportedRows) database.ImportedRows {
	var out database.ImportedRows
	for _, p := range parts {
		out.Daily = append(out.Daily, p.Daily...)
		out.Monthly = append(out.Monthly, p.Monthly...)
		out.Acquisition = append(out.Acquisition, p.Acquisition...)
		out.Dimensions = append(out.Dimensions, p.Dimensions...)
	}
	return out
}

// seamEvent writes one single-pageview native session carrying profile v.
func seamEvent(t *testing.T, db *database.Client, siteID string, at time.Time, v seamValues) {
	t.Helper()
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, region, city,
			browser, os, device_type, language, screen_resolution, utm_source, utm_medium, utm_campaign,
			timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, false)`,
		uuid.New().String(), siteID, uuid.New().String()[:32], v.path, v.referrer, v.country, v.region, v.city,
		v.browser, v.os, v.device, v.language, v.screen, v.utmSource, v.utmMedium, v.utmCampaign, at); err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

// seamFixture is one site holding both instruments, UTC throughout:
//
//	D-60 … D-11   the import (range_end D-11), planned with the first native pageview at D-10 12:00
//	D-50          imported rows OUTSIDE every range the tests ask for (they prove the range clip)
//	D-30, D-20    imported rows inside the "imported" and "mixed" ranges
//	D-5           three native single-pageview sessions: two seamShared, one seamNative
type seamFixture struct {
	db   *database.Client
	site *database.Site
	imp  *database.DataImport
}

func newSeamFixture(t *testing.T) *seamFixture {
	t.Helper()
	return newSeamFixtureWith(t, nil)
}

// newSeamFixtureWith is newSeamFixture whose imported rows edit reshapes before they are stored:
// the shape of a source that cannot supply some dimension (dropDimensions).
func newSeamFixtureWith(t *testing.T, edit func(rows *database.ImportedRows)) *seamFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, db, 2)
	site := seamSite(t, db, "UTC", 24)

	nativeStart := time.Now().UTC().AddDate(0, 0, -10).Truncate(24 * time.Hour).Add(12 * time.Hour)
	rows := joinRows(
		seamRows(seamDay(30), seamShared, 3, 4, 5),
		seamRows(seamDay(30), seamImported, 50, 55, 60),
		seamRows(seamDay(50), seamImported, 1000, 1000, 1000),
		database.ImportedRows{Daily: []database.ImportedDaily{
			{Date: seamDay(30), Visitors: 7, Visits: 9, Pageviews: 20},
			{Date: seamDay(20), Visitors: 5, Visits: 6, Pageviews: 11},
			{Date: seamDay(50), Visitors: 100, Visits: 100, Pageviews: 100},
		}},
	)
	if edit != nil {
		edit(&rows)
	}
	imp := seedImport(t, db, site.ID, seamDay(60), seamDay(11), "UTC", &nativeStart, rows)

	at := time.Now().UTC().AddDate(0, 0, -5).Truncate(24 * time.Hour).Add(12 * time.Hour)
	seamEvent(t, db, site.ID, at, seamShared)
	seamEvent(t, db, site.ID, at.Add(time.Minute), seamShared)
	seamEvent(t, db, site.ID, at.Add(2*time.Minute), seamNative)
	return &seamFixture{db: db, site: loadSite(t, db, site.ID), imp: imp}
}

// dropDimensions removes every imported_dimensions row of dims whose date keep does not accept (nil
// keeps none): what a source that cannot measure those dimensions stores.
func dropDimensions(keep func(date string) bool, dims ...string) func(rows *database.ImportedRows) {
	return func(rows *database.ImportedRows) {
		kept := rows.Dimensions[:0]
		for _, d := range rows.Dimensions {
			drop := false
			for _, dim := range dims {
				drop = drop || (d.Dimension == dim && (keep == nil || !keep(d.Date)))
			}
			if !drop {
				kept = append(kept, d)
			}
		}
		rows.Dimensions = kept
	}
}

// The fixture's three ranges, and a filter matching only the two native seamShared sessions.
func (f *seamFixture) rangeOf(t *testing.T, scenario string) (time.Time, time.Time) {
	switch scenario {
	case "imported":
		return dayRange(t, seamDay(35), seamDay(15), time.UTC)
	case "native":
		return dayRange(t, seamDay(7), seamDay(1), time.UTC)
	}
	return dayRange(t, seamDay(35), seamDay(1), time.UTC)
}

var seamFilter = []database.DimensionFilter{{Dimension: "browser", Operator: "is", Values: []string{"Firefox"}}}

// seamRow is a breakdown row reduced to what the seam changes: the ranking count (pageviews, or
// visits for entry and exit pages), the visitors, whether a rate is present, and its instrument.
type seamRow struct {
	Key      string
	N        int
	Visitors int
	Measured bool
	// Instrument is the row's RowSources as its wire value (M4-c): which instruments the final
	// grouped row adds.
	Instrument string
}

type seamLeaf struct {
	name   string
	dim    string // the leaf's dimension (database.ImportableDimensions)
	key    func(v seamValues) string
	visits bool // N counts visits (entry/exit pages)
	rates  bool // the leaf reports bounce/duration
	run    func(ctx context.Context, db *database.Client, siteID string, s, e time.Time, limit int, f []database.DimensionFilter) ([]seamRow, error)
}

func geoKey(a, b string) string { return a + "|" + b }

func seamChannel(v seamValues) string {
	return map[string]string{"email": "Email", "display": "Display", "cpc": "Paid Search"}[v.utmMedium]
}

// seamLeaves is every breakdown leaf the §3.5 table marks "yes", over an import that supplied every
// dimension (the fixture's does); TestImportSeamCardsMergeOnlyWhatTheImportSupplied covers imports
// that did not.
var seamLeaves = []seamLeaf{
	{name: "GetTopPages", dim: "page", key: func(v seamValues) string { return v.path }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetTopPages(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Path, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetTopPagesWithVisitors", dim: "page", key: func(v seamValues) string { return v.path },
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetTopPagesWithVisitors(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Path, r.Pageviews, r.Visitors, false, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetEntryPages", dim: "entry_page", key: func(v seamValues) string { return v.path }, visits: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetEntryPages(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Path, r.Pageviews, r.Visitors, false, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetExitPages", dim: "exit_page", key: func(v seamValues) string { return v.path }, visits: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetExitPages(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Path, r.Pageviews, r.Visitors, false, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetTopReferrers", dim: "referrer", key: func(v seamValues) string { return v.referrer }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetTopReferrers(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Referrer, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetChannelStats", dim: "channel", key: seamChannel, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetChannelStats(ctx, id, s, e, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Channel, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			if len(out) > l {
				out = out[:l] // * channels have no LIMIT; rank-then-cut here to share the table
			}
			return out, err
		}},
	{name: "GetCampaigns", dim: "campaign", key: func(v seamValues) string {
		return strings.Join([]string{v.utmSource, v.utmMedium, v.utmCampaign, "", ""}, "|")
	}, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetCampaigns(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{strings.Join([]string{r.Source, r.Medium, r.Campaign, r.Term, r.Content}, "|"), r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetCountryStats", dim: "country", key: func(v seamValues) string { return v.country }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetCountryStats(ctx, id, s, e, l, f, false)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Country, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetRegionStats", dim: "region", key: func(v seamValues) string { return geoKey(v.region, v.country) }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetRegionStats(ctx, id, s, e, l, f, false)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{geoKey(r.Region, r.Country), r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetCityStats", dim: "city", key: func(v seamValues) string { return geoKey(v.city, v.country) }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetCityStats(ctx, id, s, e, l, f, false)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{geoKey(r.City, r.Country), r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetLanguageStats", dim: "language", key: func(v seamValues) string { return v.language }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetLanguageStats(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Language, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetBrowserStats", dim: "browser", key: func(v seamValues) string { return v.browser }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetBrowserStats(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Browser, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetOSStats", dim: "os", key: func(v seamValues) string { return v.os }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetOSStats(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.OS, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetDeviceStats", dim: "device", key: func(v seamValues) string { return v.device }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetDeviceStats(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.Device, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
	{name: "GetScreenResolutionStats", dim: "screen_resolution", key: func(v seamValues) string { return v.screen }, rates: true,
		run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
			rows, err := db.GetScreenResolutionStats(ctx, id, s, e, l, f)
			var out []seamRow
			for _, r := range rows {
				out = append(out, seamRow{r.ScreenResolution, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
			}
			return out, err
		}},
}

func init() {
	// * The three single-UTM rankings (the public API's /breakdown for utm_*).
	for _, dim := range []string{"utm_source", "utm_medium", "utm_campaign"} {
		dim := dim
		pick := map[string]func(v seamValues) string{
			"utm_source":   func(v seamValues) string { return v.utmSource },
			"utm_medium":   func(v seamValues) string { return v.utmMedium },
			"utm_campaign": func(v seamValues) string { return v.utmCampaign },
		}[dim]
		seamLeaves = append(seamLeaves, seamLeaf{name: "GetUTMDimensionStats/" + dim, dim: dim, key: pick, rates: true,
			run: func(ctx context.Context, db *database.Client, id string, s, e time.Time, l int, f []database.DimensionFilter) ([]seamRow, error) {
				rows, err := db.GetUTMDimensionStats(ctx, id, s, e, l, f, dim)
				var out []seamRow
				for _, r := range rows {
					out = append(out, seamRow{r.Value, r.Pageviews, r.Visitors, r.BounceRate != nil, r.Sources.Instrument()})
				}
				return out, err
			}})
	}
}

// expected is what a leaf must return for a scenario over the fixture.
func (l seamLeaf) expected(scenario string) map[string]seamRow {
	impShared, impOnly := 5, 60
	if l.visits {
		impShared, impOnly = 4, 55
	}
	shared, native, imported := l.key(seamShared), l.key(seamNative), l.key(seamImported)
	const instMeasured, instImported, instMixed = database.InstrumentMeasured, database.InstrumentImported, database.InstrumentMixed
	switch scenario {
	case "imported":
		// * Imported only: no native visit, so no rate on any row (D2) — NULL, never 0. Every row
		// * came from the imported side alone.
		return map[string]seamRow{
			shared:   {shared, impShared, 3, false, instImported},
			imported: {imported, impOnly, 50, false, instImported},
		}
	case "native":
		return map[string]seamRow{
			shared: {shared, 2, 2, l.rates, instMeasured},
			native: {native, 1, 1, l.rates, instMeasured},
		}
	case "filtered":
		return map[string]seamRow{shared: {shared, 2, 2, l.rates, instMeasured}}
	}
	// * mixed: the shared key adds its counts; its rate is the NATIVE rate over native visits, and
	// * its instrument says both instruments counted it.
	return map[string]seamRow{
		shared:   {shared, 2 + impShared, 2 + 3, l.rates, instMixed},
		native:   {native, 1, 1, l.rates, instMeasured},
		imported: {imported, impOnly, 50, false, instImported},
	}
}

// TestImportSeamBreakdownsMergeEveryLeaf runs every merged breakdown leaf through the five cases
// the milestone names: imported only, native only, mixed, filtered, and a limit smaller than the
// number of keys, where the imported-only key must outrank both native ones.
//
// MUTATION CHECKS (each red here):
//   - apply the LIMIT before the merge (rank the native top-N, then join): the limit case loses
//     the imported key or ranks it last;
//   - merge when a filter is active: the filtered case gains the imported rows;
//   - COALESCE the rates to 0: the imported-only rows report a rate;
//   - drop the range bounds from the imported side: the D-50 rows (1,000 visitors) appear.
func TestImportSeamBreakdownsMergeEveryLeaf(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()
	for _, l := range seamLeaves {
		l := l
		t.Run(l.name, func(t *testing.T) {
			for _, scenario := range []string{"imported", "native", "mixed", "filtered"} {
				s, e := f.rangeOf(t, scenario)
				var filters []database.DimensionFilter
				if scenario == "filtered" {
					filters = seamFilter
				}
				got, err := l.run(ctx, f.db, f.site.ID, s, e, 50, filters)
				if err != nil {
					t.Fatalf("%s: %v", scenario, err)
				}
				want := l.expected(scenario)
				if len(got) != len(want) {
					t.Errorf("%s: %d rows %+v, want %d %+v", scenario, len(got), got, len(want), want)
					continue
				}
				for _, r := range got {
					if w, ok := want[r.Key]; !ok || w != r {
						t.Errorf("%s: row %+v, want %+v", scenario, r, w)
					}
				}
			}

			// * More keys than the limit: three keys on the mixed range, limit 2. The imported-only
			// * key outweighs both native ones and must come first; the smallest native key drops.
			s, e := f.rangeOf(t, "mixed")
			got, err := l.run(ctx, f.db, f.site.ID, s, e, 2, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 || got[0].Key != l.key(seamImported) || got[1].Key != l.key(seamShared) {
				t.Errorf("limit 2 over three keys: got %+v, want [%s, %s] — the merge must rank BEFORE the limit",
					got, l.key(seamImported), l.key(seamShared))
			}
		})
	}
}

// TestImportSeamEntryPagesAddImportedSessionsToVisits pins the entry-page rule of §3.4: the
// entry-page "pageviews" field holds VISITS (GetEntryPages counts visits into it), so the merge
// adds the source's SESSIONS — never its pageviews — into it.
func TestImportSeamEntryPagesAddImportedSessionsToVisits(t *testing.T) {
	f := newSeamFixture(t)
	s, e := f.rangeOf(t, "mixed")
	pages, err := f.db.GetEntryPages(context.Background(), f.site.ID, s, e, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pages {
		if p.Path == "/shared" && p.Pageviews != 2+4 {
			t.Errorf("/shared entry visits = %d, want 6 (2 native visits + 4 imported sessions, not the 5 imported pageviews)", p.Pageviews)
		}
	}
}

// checkSeamRows compares a leaf's rows with the rows it must return, keyed by the row key.
func checkSeamRows(t *testing.T, label string, got []seamRow, want map[string]seamRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d rows %+v, want %d %+v", label, len(got), got, len(want), want)
		return
	}
	for _, r := range got {
		if w, ok := want[r.Key]; !ok || w != r {
			t.Errorf("%s: row %+v, want %+v", label, r, w)
		}
	}
}

// TestImportSeamCardsMergeOnlyWhatTheImportSupplied pins §3.5's rule for every breakdown: a card
// merges imported history, and its provenance says `included`, only when the import holds that
// dimension's rows inside the clipped span. No source supplies every dimension — GA4 has no exit
// pages; Plausible's export and Fathom no language or screen size; Simple Analytics no region or
// city — and a card whose rows the import lacks runs its native query and says
// "surface_unsupported", filtered or not ("filtered" would suggest clearing the filter helps).
//
// Every leaf in seamLeaves runs over three imports of the same native traffic:
//   - everything: every dimension and the acquisition report — merged and included everywhere;
//   - no exit/language/region/screen: those four cards are native and unsupported, and every other
//     card on the SAME import still merges (the control: the import is visible);
//   - no acquisition report: referrer, channel, campaigns and the three UTM rankings are native and
//     unsupported, every imported_dimensions card still merges.
//
// Then two edges: an acquisition report with no tag in it still supplies the campaign and UTM
// cards (an untagged visit is data, not an unmeasured dimension), and "holds" is judged inside the
// clipped span (exit pages held only on D-50 do not supply a range that starts after it, and do
// supply one that reaches it).
//
// MUTATION CHECKS: force importSupplies to true and every unsupplied card claims `included`;
// take exit_page out of ImportableDimensions and its leaf errors; judge "holds" over the whole
// import instead of the span and the D-50 case claims `included` on the mixed range.
func TestImportSeamCardsMergeOnlyWhatTheImportSupplied(t *testing.T) {
	ctx := context.Background()
	provenance := func(f *seamFixture, dim string, s, e time.Time, filtered bool) database.ImportedProvenance {
		t.Helper()
		scope, err := f.db.LoadImportScope(ctx, f.site)
		if err != nil {
			t.Fatal(err)
		}
		p, err := f.db.DimensionProvenance(ctx, scope, dim, s, e, filtered)
		if err != nil {
			t.Fatalf("%s provenance: %v", dim, err)
		}
		return p
	}
	ms, me := utcRange(t, seamDay(35), seamDay(1))
	is, ie := utcRange(t, seamDay(35), seamDay(15))
	included := provOf(true, seamDay(35), seamDay(11), "ga4", "")
	unsupported := provOf(false, seamDay(35), seamDay(11), "ga4", database.ImportedReasonSurfaceUnsupported)
	filtered := provOf(false, seamDay(35), seamDay(11), "ga4", database.ImportedReasonFiltered)

	for _, tc := range []struct {
		name    string
		edit    func(rows *database.ImportedRows)
		missing []string
	}{
		{"everything", nil, nil},
		{"no exit, language, region or screen", dropDimensions(nil, "exit_page", "language", "region", "screen_resolution"),
			[]string{"exit_page", "language", "region", "screen_resolution"}},
		{"no acquisition", func(rows *database.ImportedRows) { rows.Acquisition = nil },
			[]string{"referrer", "channel", "campaign", "utm_source", "utm_medium", "utm_campaign"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeamFixtureWith(t, tc.edit)
			missing := map[string]bool{}
			for _, d := range tc.missing {
				missing[d] = true
			}
			for _, l := range seamLeaves {
				mixed, onlyImported, want, wantFiltered := l.expected("mixed"), l.expected("imported"), included, filtered
				if missing[l.dim] {
					mixed, onlyImported, want, wantFiltered = l.expected("native"), map[string]seamRow{}, unsupported, unsupported
				}
				got, err := l.run(ctx, f.db, f.site.ID, ms, me, 50, nil)
				if err != nil {
					t.Fatalf("%s: %v", l.name, err)
				}
				checkSeamRows(t, l.name+" mixed", got, mixed)
				if got, err = l.run(ctx, f.db, f.site.ID, is, ie, 50, nil); err != nil {
					t.Fatalf("%s: %v", l.name, err)
				}
				checkSeamRows(t, l.name+" imported only", got, onlyImported)
				if p := provenance(f, l.dim, ms, me, false); !reflect.DeepEqual(p, want) {
					t.Errorf("%s provenance %s, want %s", l.name, provJSON(p), provJSON(want))
				}
				if p := provenance(f, l.dim, ms, me, true); !reflect.DeepEqual(p, wantFiltered) {
					t.Errorf("%s filtered provenance %s, want %s", l.name, provJSON(p), provJSON(wantFiltered))
				}
				span, err := database.ImportedSpanForTest(f.db, ctx, f.site.ID, ms, me, nil, l.dim)
				if err != nil || (span == nil) != missing[l.dim] {
					t.Errorf("%s: the seam gave span %v (%v); want one only when the import holds %s rows", l.name, span, err, l.dim)
				}
			}
		})
	}

	t.Run("untagged acquisition", func(t *testing.T) {
		f := newSeamFixtureWith(t, func(rows *database.ImportedRows) {
			for i := range rows.Acquisition {
				rows.Acquisition[i].UTMSource, rows.Acquisition[i].UTMMedium, rows.Acquisition[i].UTMCampaign = nil, nil, nil
			}
		})
		for _, l := range seamLeaves {
			if l.dim != "campaign" && l.dim != "utm_source" {
				continue
			}
			got, err := l.run(ctx, f.db, f.site.ID, ms, me, 50, nil)
			if err != nil {
				t.Fatal(err)
			}
			// * No tagged imported row to add; the days are still the card's, and it says so.
			checkSeamRows(t, l.name, got, l.expected("native"))
			if p := provenance(f, l.dim, ms, me, false); !reflect.DeepEqual(p, included) {
				t.Errorf("%s provenance %s, want %s: untagged traffic is data, not an unmeasured dimension", l.name, provJSON(p), provJSON(included))
			}
		}
	})

	t.Run("held only outside the span", func(t *testing.T) {
		f := newSeamFixtureWith(t, dropDimensions(func(date string) bool { return date == seamDay(50) }, "exit_page"))
		exits := func(s, e time.Time) []string {
			t.Helper()
			pages, err := f.db.GetExitPages(ctx, f.site.ID, s, e, 50, nil)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, p := range pages {
				out = append(out, fmt.Sprintf("%s=%d/%d", p.Path, p.Pageviews, p.Visitors))
			}
			return out
		}
		if got := fmt.Sprint(exits(ms, me)); got != "[/shared=2/2 /native=1/1]" {
			t.Errorf("mixed exit pages %s, want the native exits only", got)
		}
		if p := provenance(f, "exit_page", ms, me, false); !reflect.DeepEqual(p, unsupported) {
			t.Errorf("mixed provenance %s, want %s", provJSON(p), provJSON(unsupported))
		}
		as, ae := utcRange(t, seamDay(60), seamDay(1))
		if got := fmt.Sprint(exits(as, ae)); got != "[/imported=1000/1000 /shared=2/2 /native=1/1]" {
			t.Errorf("all-time exit pages %s, want D-50's imported exits merged", got)
		}
		if p := provenance(f, "exit_page", as, ae, false); !p.Included || p.Reason != nil || strOf(p.From) != seamDay(60) {
			t.Errorf("all-time provenance %s, want included from %s", provJSON(p), seamDay(60))
		}
	})
}

// utcRange is dayRange in UTC, the fixture's zone.
func utcRange(t *testing.T, from, through string) (time.Time, time.Time) {
	t.Helper()
	return dayRange(t, from, through, time.UTC)
}

// TestImportSeamSeriesBucketsStraddleTheBoundary pins the one week or month bucket BOTH instruments
// fill: the native boundary falls mid-bucket, so the bucket holds imported days before it and
// native visits after it. Counts add — pageviews, visitors and visits; the bucket's native visit
// count is known (raw events), so the imported sessions add to it rather than replace it or drop —
// and the rate stays the native one. The month case also pins that a month the boundary cuts sums
// its imported DAYS: the source's monthly count describes the whole month, part of which Pulse
// measured itself.
//
// MUTATION CHECKS: drop mergeImportedSeries' known-visits branch and the straddling buckets report
// only their 2 native visits; take the monthly count without checking the month lies wholly inside
// the span and the month bucket reports 999 + 2 visitors.
func TestImportSeamSeriesBucketsStraddleTheBoundary(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, db, 2)
	ctx := context.Background()
	day := func(d time.Time, n int) string { return d.AddDate(0, 0, n).Format("2006-01-02") }
	noon := func(d time.Time, n int) time.Time { return d.AddDate(0, 0, n).Add(12 * time.Hour) }

	// * Native: a two-page visit at the boundary and a one-page visit after it — 3 pageviews,
	// * 2 visits, 2 visitors, bounce 50%.
	native := func(siteID string, first, second time.Time) {
		for i, at := range []time.Time{first, first.Add(time.Minute), second} {
			session := "straddle-a-" + siteID[:8]
			if i == 2 {
				session = "straddle-b-" + siteID[:8]
			}
			if _, err := db.DB().Exec(`
				INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
				VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, false)`, uuid.New().String(), siteID, session, at); err != nil {
				t.Fatalf("insert event: %v", err)
			}
		}
	}
	type want struct {
		day                  string
		visitors, pv, visits int
		native               bool // the bucket carries the native rate
	}
	check := func(label string, got []*database.DailyStat, wants []want) {
		t.Helper()
		if len(got) != len(wants) {
			t.Fatalf("%s: %d buckets, want %d", label, len(got), len(wants))
		}
		for i, w := range wants {
			b := got[i]
			visits := "NULL"
			if b.Visits != nil {
				visits = fmt.Sprint(*b.Visits)
			}
			if d := b.Date.Format("2006-01-02"); d != w.day || b.Visitors != w.visitors || b.Pageviews != w.pv || visits != fmt.Sprint(w.visits) {
				t.Errorf("%s bucket %s = %d visitors / %d pv / %s visits, want %s: %d / %d / %d",
					label, d, b.Visitors, b.Pageviews, visits, w.day, w.visitors, w.pv, w.visits)
			}
			if (b.BounceRate != nil) != w.native || (w.native && *b.BounceRate != 50) {
				t.Errorf("%s bucket %s: bounce %v, want the native 50%% only where native visits are (%v)", label, w.day, b.BounceRate, w.native)
			}
		}
	}

	// * WEEK. The native boundary is a Thursday; the import runs to the Wednesday before it.
	base := time.Now().UTC().AddDate(0, 0, -28).Truncate(24 * time.Hour)
	mon := base.AddDate(0, 0, -((int(base.Weekday()) + 6) % 7))
	site := seamSite(t, db, "UTC", 24)
	native(site.ID, noon(mon, 3), noon(mon, 4))
	first := noon(mon, 3)
	seedImport(t, db, site.ID, day(mon, -7), day(mon, 2), "UTC", &first, database.ImportedRows{Daily: []database.ImportedDaily{
		{Date: day(mon, -3), Visitors: 4, Visits: 5, Pageviews: 9},
		{Date: day(mon, 1), Visitors: 5, Visits: 6, Pageviews: 11},
		{Date: day(mon, 2), Visitors: 3, Visits: 4, Pageviews: 7},
	}})
	s, e := dayRange(t, day(mon, -7), day(mon, 6), time.UTC)
	weeks, err := db.GetTimeSeriesStats(ctx, site.ID, s, e, "week", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	check("week", weeks, []want{
		{day(mon, -7), 4, 9, 5, false},
		{day(mon, 0), 2 + 5 + 3, 3 + 11 + 7, 2 + 6 + 4, true},
	})

	// * MONTH. The boundary is the 15th of last month; the import runs from the 1st of the month
	// * before it to the 14th. The earlier month is wholly imported and takes its monthly count; the
	// * straddling one sums its imported days, although the source claims a full-month count of 999.
	now := time.Now().UTC()
	cur := time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, time.UTC)
	prev := cur.AddDate(0, -1, 0)
	site = seamSite(t, db, "UTC", 24)
	native(site.ID, noon(cur, 14), noon(cur, 20))
	first = noon(cur, 14)
	seedImport(t, db, site.ID, day(prev, 0), day(cur, 13), "UTC", &first, database.ImportedRows{
		Daily: []database.ImportedDaily{
			{Date: day(prev, 4), Visitors: 5, Visits: 6, Pageviews: 10},
			{Date: day(cur, 2), Visitors: 5, Visits: 6, Pageviews: 11},
			{Date: day(cur, 9), Visitors: 3, Visits: 4, Pageviews: 7},
		},
		Monthly: []database.ImportedMonthly{
			{Month: day(prev, 0), Visitors: 40, FullMonth: true},
			{Month: day(cur, 0), Visitors: 999, FullMonth: true},
		},
	})
	s, e = dayRange(t, day(prev, 0), day(cur.AddDate(0, 1, 0), -1), time.UTC)
	months, err := db.GetTimeSeriesStats(ctx, site.ID, s, e, "month", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	check("month", months, []want{
		{day(prev, 0), 40, 10, 6, false},
		{day(cur, 0), 2 + 5 + 3, 3 + 11 + 7, 2 + 6 + 4, true},
	})
}

// TestImportSeamChannelsRunTheOneClassifier: imported acquisition tuples are classified by the
// SAME channelCaseExpr the native rows are (filters.go), on their hostname-convention referrer and
// their normalised utm_medium — there is no second classifier to drift.
func TestImportSeamChannelsRunTheOneClassifier(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seamSite(t, db, "UTC", 24)
	day := seamDay(30)
	tagged := func(ref string, medium *string, visitors int) database.ImportedAcquisition {
		return database.ImportedAcquisition{Date: day, Referrer: ref, UTMMedium: medium,
			SrcSource: ref, SrcMedium: fmt.Sprint(medium != nil), SrcCampaign: "(not set)", SrcChannelGroup: "(test)",
			Visitors: visitors, Visits: visitors, Pageviews: visitors}
	}
	email, paid := "email", "paidsocial"
	seedImport(t, db, site.ID, seamDay(40), seamDay(20), "UTC", nil, database.ImportedRows{
		Acquisition: []database.ImportedAcquisition{
			tagged("google.com", nil, 9),     // Organic Search
			tagged("Direct", nil, 8),         // Direct
			tagged("Shared Link", nil, 7),    // Direct
			tagged("chatgpt.com", nil, 6),    // AI
			tagged("Chatgpt.com", nil, 1),    // AI: the classifier is case-insensitive
			tagged("youtube.com", nil, 5),    // Organic Video
			tagged("t.co", nil, 4),           // Organic Social
			tagged("example.org", nil, 3),    // Referral
			tagged("google.com", &email, 2),  // Email beats the search referrer
			tagged("facebook.com", &paid, 1), // Paid Social beats the social referrer
		},
	})
	s, e := dayRange(t, seamDay(40), seamDay(20), time.UTC)
	chans, err := db.GetChannelStats(context.Background(), site.ID, s, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, c := range chans {
		got[c.Channel] = c.Visitors
		if c.BounceRate != nil || c.AvgDuration != nil {
			t.Errorf("%s: an imported-only channel reports a rate (bounce %v, duration %v); D2 says NULL", c.Channel, c.BounceRate, c.AvgDuration)
		}
	}
	want := map[string]int{"Organic Search": 9, "Direct": 15, "AI": 7, "Organic Video": 5, "Organic Social": 4, "Referral": 3, "Email": 2, "Paid Social": 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("channels = %v, want %v", got, want)
	}
}

// TestImportSeamHeadlineAndSeries pins the headline and the day series across the three ranges,
// and the filtered headline, which never merges.
//
// MUTATION CHECKS: count imported visits into MeasuredVisits (the worked-example denominator)
// and the mixed case goes red; key the day series' rates on MERGED visitors and the imported
// day reports a rate.
func TestImportSeamHeadlineAndSeries(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		scenario                       string
		pv, visitors, visits, measured int
		bounce                         bool
	}{
		// * D-30 (20 pv, 7 visitors, 9 visits) + D-20 (11, 5, 6); D-50 is outside the range.
		{"imported", 31, 12, 15, 0, false},
		{"native", 3, 3, 3, 3, true},
		{"mixed", 34, 15, 18, 3, true},
	} {
		s, e := f.rangeOf(t, tc.scenario)
		st, err := f.db.GetStatsForDateRange(ctx, f.site.ID, s, e, "UTC")
		if err != nil {
			t.Fatal(err)
		}
		if st.Pageviews != tc.pv || st.Visitors != tc.visitors || st.Visits != tc.visits || st.MeasuredVisits != tc.measured {
			t.Errorf("%s: headline pv=%d visitors=%d visits=%d measured=%d, want %d/%d/%d/%d",
				tc.scenario, st.Pageviews, st.Visitors, st.Visits, st.MeasuredVisits, tc.pv, tc.visitors, tc.visits, tc.measured)
		}
		if (st.BounceRate != nil) != tc.bounce || (tc.bounce && *st.BounceRate != 100) {
			t.Errorf("%s: bounce = %v, want native-only (%v)", tc.scenario, st.BounceRate, tc.bounce)
		}
		if tc.bounce && st.BounceVisits != 3 {
			t.Errorf("%s: bounce_visits = %d, want the 3 native single-page visits", tc.scenario, st.BounceVisits)
		}
	}

	// * Filtered: native only, even over the mixed range.
	s, e := f.rangeOf(t, "mixed")
	st, err := f.db.GetFilteredStatsForDateRange(ctx, f.site.ID, s, e, seamFilter)
	if err != nil {
		t.Fatal(err)
	}
	if st.Pageviews != 2 || st.Visitors != 2 || st.Visits != 2 || st.MeasuredVisits != 2 {
		t.Errorf("filtered headline %+v, want the 2 native Firefox sessions only", st)
	}

	// * The day series over the mixed range: imported days carry imported counts and no rate.
	series, err := f.db.GetTimeSeriesStats(ctx, f.site.ID, s, e, "day", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	byDay := map[string]*database.DailyStat{}
	total := 0
	for _, d := range series {
		byDay[d.Date.Format("2006-01-02")] = d
		total += d.Pageviews
	}
	if total != 34 {
		t.Errorf("series pageviews sum to %d, want the headline's 34", total)
	}
	if d := byDay[seamDay(30)]; d == nil || d.Pageviews != 20 || d.Visitors != 7 || d.Visits == nil || *d.Visits != 9 || d.BounceRate != nil {
		t.Errorf("D-30 (imported, over a frozen zero row with NULL visits) = %+v, want 20 pv / 7 visitors / 9 visits / no rate", d)
	}
	if d := byDay[seamDay(20)]; d == nil || d.Pageviews != 11 || d.Visitors != 5 || d.Visits == nil || *d.Visits != 6 || d.BounceRate != nil {
		t.Errorf("D-20 (imported, no native row) = %+v, want 11 / 5 / 6 / no rate", d)
	}
	if d := byDay[seamDay(5)]; d == nil || d.Pageviews != 3 || d.BounceRate == nil {
		t.Errorf("D-5 (native) = %+v, want 3 pv with its native rate", d)
	}

	// * A filtered day series never merges: only the native Firefox sessions' day has pageviews.
	filtered, err := f.db.GetTimeSeriesStats(ctx, f.site.ID, s, e, "day", seamFilter, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	fpv := 0
	for _, d := range filtered {
		fpv += d.Pageviews
		if day := d.Date.Format("2006-01-02"); (day == seamDay(30) || day == seamDay(20)) && d.Pageviews != 0 {
			t.Errorf("filtered series: imported day %s holds %d pageviews", day, d.Pageviews)
		}
	}
	if fpv != 2 {
		t.Errorf("filtered series sums to %d pageviews, want the 2 native Firefox ones", fpv)
	}

	// * An hourly series cannot hold an imported day: none of it appears, and nothing errors.
	hs, he := dayRange(t, seamDay(30), seamDay(30), time.UTC)
	hours, err := f.db.GetTimeSeriesStats(ctx, f.site.ID, hs, he, "hour", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hours {
		if h.Pageviews != 0 {
			t.Errorf("hour %s holds %d pageviews: an imported day was split into hours", h.Date, h.Pageviews)
		}
	}
}

// TestImportSeamVisitorsFollowWholeMonths pins §3.6: over a range, imported visitors are the
// source's MONTHLY unique count for each month wholly inside it, plus the per-day counts of the
// partial months at either end; a month the source flagged partial falls back to its days. The
// same rule draws the month buckets; weeks sum days (the source has no weekly count).
//
// MUTATION CHECKS: sum the days everywhere and every case reads 10/day; take the monthly count for
// a partial month and the 15-Jan case reads 200 + 150; ignore full_month and March reads 90.
func TestImportSeamVisitorsFollowWholeMonths(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seamSite(t, db, "UTC", 24)
	var daily []database.ImportedDaily
	for d := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC); d.Before(time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)); d = d.AddDate(0, 0, 1) {
		daily = append(daily, database.ImportedDaily{Date: d.Format("2006-01-02"), Visitors: 10, Visits: 12, Pageviews: 20})
	}
	seedImport(t, db, site.ID, "2025-01-01", "2025-03-31", "UTC", nil, database.ImportedRows{
		Daily: daily,
		Monthly: []database.ImportedMonthly{
			{Month: "2025-01-01", Visitors: 200, FullMonth: true},
			{Month: "2025-02-01", Visitors: 150, FullMonth: true},
			// * The source says its March count does not cover the whole month.
			{Month: "2025-03-01", Visitors: 90, FullMonth: false},
		},
	})
	ctx := context.Background()
	for _, tc := range []struct {
		from, through string
		visitors      int
	}{
		{"2025-01-01", "2025-02-28", 200 + 150},   // two whole months
		{"2025-01-15", "2025-02-28", 17*10 + 150}, // partial January by its days, whole February
		{"2025-02-01", "2025-02-10", 10 * 10},     // inside one month: days
		{"2025-03-01", "2025-03-31", 31 * 10},     // whole, but the source flagged it partial
	} {
		s, e := dayRange(t, tc.from, tc.through, time.UTC)
		st, err := db.GetStatsForDateRange(ctx, site.ID, s, e, "UTC")
		if err != nil {
			t.Fatal(err)
		}
		if st.Visitors != tc.visitors {
			t.Errorf("%s..%s: visitors %d, want %d", tc.from, tc.through, st.Visitors, tc.visitors)
		}
	}

	s, e := dayRange(t, "2025-01-15", "2025-03-31", time.UTC)
	months, err := db.GetTimeSeriesStats(ctx, site.ID, s, e, "month", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"2025-01-01": 17 * 10, "2025-02-01": 150, "2025-03-01": 31 * 10}
	for _, m := range months {
		if w, ok := want[m.Date.Format("2006-01-02")]; !ok || m.Visitors != w {
			t.Errorf("month bucket %s: %d visitors, want %d", m.Date.Format("2006-01-02"), m.Visitors, w)
		}
		if m.BounceRate != nil {
			t.Errorf("month bucket %s reports a rate with no native visit", m.Date.Format("2006-01-02"))
		}
	}
	if len(months) != 3 {
		t.Errorf("%d month buckets, want 3", len(months))
	}

	s, e = dayRange(t, "2025-02-03", "2025-02-16", time.UTC) // two Monday-anchored weeks
	weeks, err := db.GetTimeSeriesStats(ctx, site.ID, s, e, "week", nil, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if len(weeks) != 2 {
		t.Fatalf("%d week buckets, want 2", len(weeks))
	}
	for _, w := range weeks {
		if w.Visitors != 70 || w.Pageviews != 140 || w.Visits == nil || *w.Visits != 84 {
			t.Errorf("week %s = %d visitors / %d pv / %v visits, want 70 / 140 / 84 (seven days summed)", w.Date.Format("2006-01-02"), w.Visitors, w.Pageviews, w.Visits)
		}
	}
}

// TestImportSeamComparisonPeriodIncludesImportedDays: the comparison is the previous range of the
// same length through the same leaf functions, so when the current range is native it still
// compares against imported history — nothing special-cased, which this pins.
func TestImportSeamComparisonPeriodIncludesImportedDays(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()
	cs, ce := dayRange(t, seamDay(10), seamDay(1), time.UTC)
	// * The frontend's previousDateRange: the same number of days, ending the day before.
	ps, pe := dayRange(t, seamDay(20), seamDay(11), time.UTC)
	if pe.Sub(ps) != ce.Sub(cs) {
		t.Fatalf("control: the previous range is not the current range's length")
	}
	cur, err := f.db.GetStatsForDateRange(ctx, f.site.ID, cs, ce, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	prev, err := f.db.GetStatsForDateRange(ctx, f.site.ID, ps, pe, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if cur.Pageviews != 3 || prev.Pageviews != 11 || prev.Visitors != 5 {
		t.Errorf("current %d pv; previous %d pv / %d visitors, want 3; 11 / 5 (the imported D-20)", cur.Pageviews, prev.Pageviews, prev.Visitors)
	}
	pages, err := f.db.GetTopPages(ctx, f.site.ID, ps, pe, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 0 {
		// * The fixture's imported pages sit on D-30 and D-50, outside the previous range.
		t.Errorf("previous-range pages = %+v, want none", pages)
	}
}

// TestImportSeamBoundaryFollowsTheStoredInstant pins §3.5 rule 2 and §3.7: the boundary between the
// instruments is the day of native_start_at in the site's CURRENT zone, computed at read time. The
// source's calendar runs 14 h ahead of UTC, so its last imported day (10 June) IS the site's first
// native day while the site is on UTC — the read path must clip it — and stops being so when the
// site moves to Tokyo, where the first pageview falls on 11 June.
//
// MUTATION CHECK: clip on import_through alone, or compute the native day in UTC, and the UTC case
// counts 10 June twice over (the imported day and the native one).
func TestImportSeamBoundaryFollowsTheStoredInstant(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seamSite(t, db, "UTC", 24)
	first := time.Date(2025, 6, 10, 23, 30, 0, 0, time.UTC) // 11 June in Kiritimati and in Tokyo
	seedImport(t, db, site.ID, "2025-06-01", "2025-06-10", "Pacific/Kiritimati", &first, database.ImportedRows{
		Daily: []database.ImportedDaily{
			{Date: "2025-06-09", Visitors: 1, Visits: 1, Pageviews: 1},
			{Date: "2025-06-10", Visitors: 10, Visits: 10, Pageviews: 10},
		},
	})
	ctx := context.Background()
	for _, tc := range []struct {
		tz       string
		visitors int
		through  string
	}{
		{"UTC", 1, "2025-06-09"},         // the first pageview's day is 10 June: clip it
		{"Asia/Tokyo", 11, "2025-06-10"}, // it is 11 June: 10 June is wholly imported
		{"UTC", 1, "2025-06-09"},         // and back
	} {
		if _, err := db.DB().Exec(`UPDATE sites SET timezone = $2 WHERE id = $1`, site.ID, tc.tz); err != nil {
			t.Fatal(err)
		}
		loc, _ := time.LoadLocation(tc.tz)
		s, e := dayRange(t, "2025-06-01", "2025-06-15", loc)
		st, err := db.GetStatsForDateRange(ctx, site.ID, s, e, tc.tz)
		if err != nil {
			t.Fatal(err)
		}
		if st.Visitors != tc.visitors {
			t.Errorf("%s: %d visitors, want %d", tc.tz, st.Visitors, tc.visitors)
		}
		scope, err := db.LoadImportScope(ctx, loadSite(t, db, site.ID))
		if err != nil {
			t.Fatal(err)
		}
		p := scope.Provenance(s, e, false)
		if !p.Included || strOf(p.Through) != tc.through || strOf(p.From) != "2025-06-01" || strOf(p.Source) != "ga4" {
			t.Errorf("%s: provenance %+v, want included 2025-06-01..%s from ga4", tc.tz, p, tc.through)
		}
		if native := first.In(loc).Format("2006-01-02"); strOf(p.Through) >= native {
			t.Errorf("%s: imported days run through %s, reaching the first native day %s", tc.tz, strOf(p.Through), native)
		}
	}
}

// TestImportSeamBoundaryFollowsARestoredSession: native_start_at is recorded when the import is
// planned, from the COUNTED pageviews, and a convicted session is not counted. Cerberus can give
// that session back afterwards — a withdrawn rule, a rebuttal — with no age limit, which moves
// Pulse's own first day EARLIER than the recorded boundary. The clip takes the earlier of the two
// instants (importCoverage), so the restored native day and an imported day never describe the
// same date. The conviction and the release write the previous filter's marks and hold as its code did
// (previous_filter_fixtures_test.go).
//
// MUTATION CHECK: clip on the stored native_start_at alone and, after the release, D-12 is counted
// by both instruments: 13 pageviews instead of 3, and the provenance still runs through D-11.
func TestImportSeamBoundaryFollowsARestoredSession(t *testing.T) {
	c, siteID := pgEventsFixture(t)
	ensureEventPartitionsBack(t, c, 2)
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, siteID); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	noon := func(n int) time.Time {
		return time.Now().UTC().AddDate(0, 0, -n).Truncate(24 * time.Hour).Add(12 * time.Hour)
	}

	// * A pre-launch session on D-12, convicted before the import is planned; the first COUNTED
	// * pageview is on D-10, so that is the instant the plan records.
	early := "early-" + uuid.New().String()[:8]
	seedSessionPageview(t, c, siteID, early, noon(12))
	convictPreviousSession(t, c, siteID, early)
	seamEvent(t, c, siteID, noon(10), seamNative)
	first := noon(10)
	seedImport(t, c, siteID, seamDay(20), seamDay(11), "UTC", &first, database.ImportedRows{Daily: []database.ImportedDaily{
		{Date: seamDay(13), Visitors: 1, Visits: 1, Pageviews: 1},
		{Date: seamDay(12), Visitors: 10, Visits: 10, Pageviews: 10},
	}})

	s, e := dayRange(t, seamDay(20), seamDay(1), time.UTC)
	read := func(when string, pageviews int, through string) {
		t.Helper()
		st, err := c.GetStatsForDateRange(ctx, siteID, s, e, "UTC")
		if err != nil {
			t.Fatal(err)
		}
		if st.Pageviews != pageviews {
			t.Errorf("%s: %d pageviews, want %d", when, st.Pageviews, pageviews)
		}
		scope, err := c.LoadImportScope(ctx, loadSite(t, c, siteID))
		if err != nil {
			t.Fatal(err)
		}
		if p := scope.Provenance(s, e, false); !p.Included || strOf(p.Through) != through {
			t.Errorf("%s: provenance %+v, want imported days through %s", when, p, through)
		}
	}
	// * Convicted, D-12 is not Pulse's: the import fills it. 1 + 10 imported, 1 native (D-10).
	read("while convicted", 12, seamDay(11))

	releasePreviousSession(t, c, siteID, early)
	// * Released, D-12 is native again: the imported D-12 leaves. 1 imported (D-13), 1 + 1 native.
	read("after the release", 3, seamDay(13))
}

// TestImportSeamProvenanceComesFromTheSameClip: the provenance a handler reports is the Span the
// leaf reads merged — whole days only, inside the history window, "filtered" when a filter left
// imported days out, and empty when the range touches none.
func TestImportSeamProvenanceComesFromTheSameClip(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()
	scope, err := f.db.LoadImportScope(ctx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	s, e := f.rangeOf(t, "mixed")
	if p := scope.Provenance(s, e, false); !reflect.DeepEqual(p, provOf(true, seamDay(35), seamDay(11), "ga4", "")) {
		t.Errorf("mixed: %s", provJSON(p))
	}
	if p := scope.Provenance(s, e, true); p.Included || strOf(p.Reason) != database.ImportedReasonFiltered || strOf(p.From) != seamDay(35) {
		t.Errorf("filtered: %s, want the days named and left out", provJSON(p))
	}
	if p := scope.SeriesProvenance(s, e, "hour", false); p.Included || strOf(p.Reason) != database.ImportedReasonGranularity {
		t.Errorf("hourly series: %s, want granularity", provJSON(p))
	}
	ns, ne := f.rangeOf(t, "native")
	// * Nothing to say is null, never "" (M4-a): the zero value, every string nil.
	if p := scope.Provenance(ns, ne, true); !reflect.DeepEqual(p, database.ImportedProvenance{}) || provJSON(p) != `{"included":false,"from":null,"through":null,"source":null,"reason":null}` {
		t.Errorf("a range with no imported day: %s, want included false and every string null", provJSON(p))
	}
	// * A window that is not whole days (the rolling 24 h, a live window) cannot hold an imported
	// * day: the partial first and last days are left out.
	d30, _ := time.Parse("2006-01-02", seamDay(30))
	if p := scope.Provenance(d30.Add(time.Hour), d30.Add(23*time.Hour), false); p.Included {
		t.Errorf("a sub-day window counted an imported day: %s", provJSON(p))
	}
	// * The history window (D3): six months reach past the import's first day, so nothing moves
	// * (TestImportSeamRetentionClampsImportedDays is the window that cuts).
	scope.RetentionMonths = 6
	if p := scope.Provenance(s, e, false); strOf(p.From) != seamDay(35) {
		t.Errorf("six-month window moved an in-window import: %s", provJSON(p))
	}

	// * The allowlist: a native-only card cannot reach the imported side through the helper.
	for _, dim := range []string{"timezone", "goal", "funnel", "journey", "visitor", "pages_table"} {
		if database.IsImportableDimension(dim) {
			t.Errorf("%s is importable; it must stay native", dim)
		}
		if _, err := database.ImportedSpanForTest(f.db, ctx, f.site.ID, s, e, nil, dim); err == nil {
			t.Errorf("the seam served dimension %q", dim)
		}
	}
	for _, dim := range database.ImportableDimensions {
		span, err := database.ImportedSpanForTest(f.db, ctx, f.site.ID, s, e, nil, dim)
		if err != nil || span == nil {
			t.Errorf("importable %s: span %v, err %v", dim, span, err)
		}
	}
}

// TestImportSeamRetentionClampsImportedDays: an import older than the site's history window shows
// only what the window keeps (ruling D3) — the same floor native history obeys.
func TestImportSeamRetentionClampsImportedDays(t *testing.T) {
	db := dbtesting.OpenDB(t)
	site := seamSite(t, db, "UTC", 24)
	seedImport(t, db, site.ID, seamDay(300), seamDay(20), "UTC", nil, database.ImportedRows{
		Daily: []database.ImportedDaily{
			{Date: seamDay(250), Visitors: 100, Visits: 100, Pageviews: 100},
			{Date: seamDay(30), Visitors: 1, Visits: 1, Pageviews: 1},
		},
	})
	// * The free tier's 6 months, the shortest any plan keeps.
	dbtesting.SetSiteRetention(t, db, site.ID, 6)
	s, e := dayRange(t, seamDay(300), seamDay(1), time.UTC)
	st, err := db.GetStatsForDateRange(context.Background(), site.ID, s, e, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if st.Pageviews != 1 {
		t.Errorf("6-month window: %d pageviews, want 1 (the D-250 day is past the window)", st.Pageviews)
	}
	floor := database.RetentionFloorDay(loadSite(t, db, site.ID), time.Now())
	scope, err := db.LoadImportScope(context.Background(), loadSite(t, db, site.ID))
	if err != nil {
		t.Fatal(err)
	}
	if p := scope.Provenance(s, e, false); strOf(p.From) != floor {
		t.Errorf("provenance from %s, want the window's floor %s", strOf(p.From), floor)
	}
}

// TestImportSeamDataWindow pins the dashboard's third source: the earlier of the first native
// pageview and the import's first day, raised by the retention floor, reason from_import — and a
// window from the import ALONE for a site with no pageview yet, which the old `if eventsMin.Valid`
// nesting turned into "no data". Pages, funnels and visitors keep their native floors.
func TestImportSeamDataWindow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensureEventPartitionsBack(t, db, 2)
	now := time.Now()
	today := now.UTC().Format("2006-01-02")

	// Mixed: native from D-5, import from D-60.
	mixed := seamSite(t, db, "UTC", 24)
	seamEvent(t, db, mixed.ID, now.UTC().AddDate(0, 0, -5), seamShared)
	seedImport(t, db, mixed.ID, seamDay(60), seamDay(11), "UTC", nil, database.ImportedRows{
		Daily: []database.ImportedDaily{{Date: seamDay(30), Visitors: 1, Visits: 1, Pageviews: 1}}})
	w, err := db.GetSiteDataWindows(context.Background(), loadSite(t, db, mixed.ID), now)
	if err != nil {
		t.Fatal(err)
	}
	wantWindow(t, w, database.SurfaceDashboard, seamDay(60), today)
	wantReason(t, w, database.SurfaceDashboard, database.FromImport)
	wantWindow(t, w, database.SurfacePages, seamDay(5), today)
	wantReason(t, w, database.SurfacePages, database.FromFirstData)
	wantWindow(t, w, database.SurfaceFunnels, seamDay(5), today)
	if v := w[database.SurfaceVisitors]; v == nil || v.From < seamDay(5) {
		t.Errorf("visitors window %+v reaches into imported history", v)
	}
	if database.FromImport != "from_import" {
		t.Errorf("FromImport = %q: the wire value is fixed", database.FromImport)
	}

	// Import-only: no pageview at all.
	only := seamSite(t, db, "UTC", 24)
	seedImport(t, db, only.ID, seamDay(300), seamDay(3), "UTC", nil, database.ImportedRows{
		Daily: []database.ImportedDaily{{Date: seamDay(30), Visitors: 1, Visits: 1, Pageviews: 1}}})
	w, err = db.GetSiteDataWindows(context.Background(), loadSite(t, db, only.ID), now)
	if err != nil {
		t.Fatal(err)
	}
	wantWindow(t, w, database.SurfaceDashboard, seamDay(300), today)
	wantReason(t, w, database.SurfaceDashboard, database.FromImport)
	for _, s := range []database.Surface{database.SurfacePages, database.SurfaceFunnels, database.SurfaceVisitors} {
		wantWindow(t, w, s, "", "")
	}

	// Retention: the free tier's 6-month window raises the import-only floor to the cutoff…
	dbtesting.SetSiteRetention(t, db, only.ID, 6)
	site := loadSite(t, db, only.ID)
	w, err = db.GetSiteDataWindows(context.Background(), site, now)
	if err != nil {
		t.Fatal(err)
	}
	wantWindow(t, w, database.SurfaceDashboard, database.RetentionFloorDay(site, now), today)
	wantReason(t, w, database.SurfaceDashboard, database.FromRetention)

	// …and an import the window has wholly passed opens no window at all.
	gone := seamSite(t, db, "UTC", 6)
	seedImport(t, db, gone.ID, seamDay(400), seamDay(200), "UTC", nil, database.ImportedRows{
		Daily: []database.ImportedDaily{{Date: seamDay(300), Visitors: 1, Visits: 1, Pageviews: 1}}})
	w, err = db.GetSiteDataWindows(context.Background(), loadSite(t, db, gone.ID), now)
	if err != nil {
		t.Fatal(err)
	}
	wantWindow(t, w, database.SurfaceDashboard, "", "")
}

// TestImportSeamResetCancelsTheImport: resetting analytics cancels the site's import in the same
// transaction — cancelled, import_through cleared — so imported history leaves every read at once;
// resetting any other module leaves it alone.
func TestImportSeamResetCancelsTheImport(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()
	s, e := f.rangeOf(t, "imported")

	got, err := f.db.ResetSiteData(ctx, f.site.ID, []database.ResetModule{database.ResetModuleUptime})
	if err != nil || got != nil {
		t.Fatalf("uptime reset: cancelled %+v, err %v; want the import untouched", got, err)
	}
	if st, _ := f.db.GetStatsForDateRange(ctx, f.site.ID, s, e, "UTC"); st == nil || st.Pageviews != 31 {
		t.Fatalf("after an uptime reset the imported history is gone: %+v", st)
	}

	got, err = f.db.ResetSiteData(ctx, f.site.ID, []database.ResetModule{database.ResetModuleAnalytics})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ImportID != f.imp.ID || got.Source != "ga4" {
		t.Fatalf("analytics reset cancelled %+v, want import %s", got, f.imp.ID)
	}
	if imp := mustGetImport(t, f.db, f.imp.ID); imp.Status != database.DataImportCancelled {
		t.Errorf("import status %s, want cancelled", imp.Status)
	}
	if th := importThrough(t, f.db, f.site.ID); th != nil {
		t.Errorf("import_through = %s after the reset, want NULL", *th)
	}
	if cov, err := f.db.ImportCoverage(ctx, f.site.ID); err != nil || cov != nil {
		t.Errorf("coverage after the reset: %+v, %v", cov, err)
	}
	st, err := f.db.GetStatsForDateRange(ctx, f.site.ID, s, e, "UTC")
	if err != nil || st.Pageviews != 0 {
		t.Errorf("imported range after the reset: %+v, %v; want nothing", st, err)
	}
	// * A second reset finds no import to cancel and still succeeds.
	if got, err := f.db.ResetSiteData(ctx, f.site.ID, []database.ResetModule{database.ResetModuleAnalytics}); err != nil || got != nil {
		t.Errorf("second reset: %+v, %v", got, err)
	}
}

// ─── The zero-cost skip, proven by the statements that reach the driver ─────

// stmtLog records every statement a pool sends, with its arguments.
type stmtLog struct {
	mu    sync.Mutex
	stmts []loggedStmt
}

type loggedStmt struct {
	query string
	args  []driver.NamedValue
}

func (l *stmtLog) add(q string, args []driver.NamedValue) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stmts = append(l.stmts, loggedStmt{q, append([]driver.NamedValue(nil), args...)})
}

func (l *stmtLog) reset() []loggedStmt {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.stmts
	l.stmts = nil
	return out
}

type logConnector struct {
	inner driver.Connector
	log   *stmtLog
}

func (c logConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return logConn{Conn: conn, log: c.log}, nil
}

func (c logConnector) Driver() driver.Driver { return c.inner.Driver() }

type logConn struct {
	driver.Conn
	log *stmtLog
}

func (c logConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.log.add(q, args)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c logConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.log.add(q, args)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c logConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	c.log.add(q, nil)
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
}

func (c logConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

// loggingClient is a Client whose every statement is recorded.
func loggingClient(t *testing.T) (*database.Client, *stmtLog) {
	t.Helper()
	conn, err := pq.NewConnector(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	log := &stmtLog{}
	pool := sql.OpenDB(logConnector{inner: conn, log: log})
	t.Cleanup(func() { _ = pool.Close() })
	return database.NewClientFromDB(pool), log
}

// allSeamReads runs every leaf the seam touches, unfiltered, over [s, e].
func allSeamReads(t *testing.T, ctx context.Context, db *database.Client, siteID string, s, e time.Time) {
	t.Helper()
	if _, err := db.GetStatsForDateRange(ctx, siteID, s, e, "UTC"); err != nil {
		t.Fatal(err)
	}
	for _, iv := range []string{"day", "week", "month"} {
		if _, err := db.GetTimeSeriesStats(ctx, siteID, s, e, iv, nil, "UTC"); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range seamLeaves {
		if _, err := l.run(ctx, db, siteID, s, e, 10, nil); err != nil {
			t.Fatalf("%s: %v", l.name, err)
		}
	}
	// * The goals card (PULSE-120 M12-f) merges imported_events through the same seam.
	if _, err := db.GetGoalCounts(ctx, siteID, s, e, 10, nil); err != nil {
		t.Fatalf("goals: %v", err)
	}
}

func touchesImports(stmts []loggedStmt) []string {
	var hits []string
	for _, s := range stmts {
		if strings.Contains(s.query, "imported_") || strings.Contains(s.query, "data_imports") {
			q := strings.Join(strings.Fields(s.query), " ")
			if len(q) > 100 {
				q = q[:100] + "…"
			}
			hits = append(hits, q)
		}
	}
	return hits
}

// TestImportSeamZeroCostSkip proves rule 2 from the statements themselves: for a site whose
// import_through is NULL, no leaf read sends one statement naming data_imports or an imported_*
// table — each pays one primary-key read of `sites` — and with a request scope from the loaded row
// (what the dashboard handlers do) not even that. The control: the same reads for the fixture's
// importing site do reach the imported tables, so the recorder can see them.
func TestImportSeamZeroCostSkip(t *testing.T) {
	f := newSeamFixture(t)
	db, log := loggingClient(t)
	ctx := context.Background()
	plain := seamSite(t, f.db, "UTC", 24)
	s, e := f.rangeOf(t, "mixed")

	allSeamReads(t, ctx, db, plain.ID, s, e)
	stmts := log.reset()
	if hits := touchesImports(stmts); len(hits) > 0 {
		t.Errorf("a site with no import sent %d statement(s) naming the import tables: %v", len(hits), hits)
	}
	siteReads := 0
	for _, st := range stmts {
		if strings.Contains(st.query, "import_through IS NOT NULL FROM sites") {
			siteReads++
		}
	}
	if siteReads == 0 {
		t.Errorf("control: the skip test's sites read was never seen; the recorder is not recording")
	}

	// * With the handler's request scope (from the loaded row: zero queries), the skip costs nothing.
	scope, err := db.LoadImportScope(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(log.reset()); n != 0 {
		t.Errorf("LoadImportScope for a site with no import sent %d statement(s), want 0", n)
	}
	allSeamReads(t, database.WithImportScope(ctx, scope), db, plain.ID, s, e)
	for _, st := range log.reset() {
		if strings.Contains(st.query, "FROM sites") || strings.Contains(st.query, "imported_") || strings.Contains(st.query, "data_imports") {
			t.Errorf("with a request scope a read still consulted the site or the imports: %s", strings.Join(strings.Fields(st.query), " "))
		}
	}

	// * Control: the importing site's reads DO reach the imported tables.
	allSeamReads(t, ctx, db, f.site.ID, s, e)
	if hits := touchesImports(log.reset()); len(hits) == 0 {
		t.Fatalf("control: the importing site's reads never named an imported table — the recorder proves nothing")
	}

	// * A filtered read of the importing site never looks at the imports either (rule 1).
	if _, err := db.GetTopPages(ctx, f.site.ID, s, e, 10, seamFilter); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetFilteredStatsForDateRange(ctx, f.site.ID, s, e, seamFilter); err != nil {
		t.Fatal(err)
	}
	if hits := touchesImports(log.reset()); len(hits) > 0 {
		t.Errorf("a filtered read consulted the imports: %v", hits)
	}
}

// TestImportSeamMergedQueriesUseIndexes EXPLAINs the exact statements the merged reads send — the
// recorder captures them with their arguments — over two years of imported history for the site and
// for twelve others, seeded in a transaction that is rolled back. No plan may read an imported_*
// table by sequential scan: each is served by its primary key (import_id first) or its read index.
func TestImportSeamMergedQueriesUseIndexes(t *testing.T) {
	f := newSeamFixture(t)
	db, log := loggingClient(t)
	ctx := context.Background()
	// * "All time" over the whole import, and a month inside it.
	for _, r := range [][2]string{{seamDay(60), seamDay(1)}, {seamDay(40), seamDay(11)}} {
		s, e := dayRange(t, r[0], r[1], time.UTC)
		allSeamReads(t, ctx, db, f.site.ID, s, e)
	}
	var merged []loggedStmt
	for _, st := range log.reset() {
		if strings.Contains(st.query, "imported_") {
			merged = append(merged, st)
		}
	}
	if len(merged) < len(seamLeaves) {
		t.Fatalf("captured %d merged statements, want at least one per leaf (%d)", len(merged), len(seamLeaves))
	}

	tx, err := f.db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	tag := uuid.NewString()[:8]
	for _, stmt := range []string{
		// * An index the planner can use is what this proves, not a plan choice at one table size:
		// * with sequential scans priced out, a Seq Scan survives only where NO index serves the
		// * predicate. The history (two years for this site and twelve others) keeps the costs sane.
		`SET LOCAL enable_seqscan = off`,
		`CREATE TEMP TABLE hist_sites ON COMMIT DROP AS
		   SELECT gen_random_uuid() AS id, gen_random_uuid() AS import_id, g FROM generate_series(1, 12) g`,
		`INSERT INTO hist_sites (id, import_id, g) VALUES ('` + f.site.ID + `', '` + f.imp.ID + `', 0)`,
		`INSERT INTO sites (id, user_id, organization_id, domain, name, slug)
		   SELECT id, gen_random_uuid(), NULL, 'i-` + tag + `-' || g || '.example.com', 'History', 'i-` + tag + `-' || g
		   FROM hist_sites WHERE g > 0`,
		`INSERT INTO data_imports (id, site_id, source, kind, status, range_start, range_end, finished_at)
		   SELECT import_id, id, 'history', 'oauth', 'completed', current_date - 800, current_date - 70, now() FROM hist_sites WHERE g > 0`,
		`CREATE TEMP TABLE hist_days ON COMMIT DROP AS
		   SELECT (current_date - d)::date AS date FROM generate_series(70, 800) d`,
		`INSERT INTO imported_daily (import_id, site_id, date, visitors, visits, pageviews)
		   SELECT h.import_id, h.id, d.date, 10, 12, 30 FROM hist_sites h CROSS JOIN hist_days d
		   ON CONFLICT DO NOTHING`,
		`INSERT INTO imported_monthly (import_id, site_id, month, visitors, full_month)
		   SELECT DISTINCT h.import_id, h.id, date_trunc('month', d.date)::date, 100, true
		   FROM hist_sites h CROSS JOIN hist_days d ON CONFLICT DO NOTHING`,
		`INSERT INTO imported_dimensions (import_id, site_id, date, dimension, parent, value, visitors, visits, pageviews)
		   SELECT h.import_id, h.id, d.date, dim, CASE WHEN dim IN ('region', 'city') THEN 'BE' ELSE '' END,
		          dim || '-' || v, 3, 4, 5
		   FROM hist_sites h CROSS JOIN hist_days d
		   CROSS JOIN unnest(ARRAY['page', 'entry_page', 'exit_page', 'country', 'region', 'city', 'device',
		                           'browser', 'os', 'language', 'screen_resolution']) dim
		   CROSS JOIN generate_series(1, 2) v
		   ON CONFLICT DO NOTHING`,
		`INSERT INTO imported_acquisition (import_id, site_id, date, referrer, utm_source, utm_medium, utm_campaign,
		                                   src_source, src_medium, src_campaign, src_channel_group, visitors, visits, pageviews)
		   SELECT h.import_id, h.id, d.date, 'ref-' || v || '.example', 'src' || v, 'email', 'c' || v,
		          'ref-' || v, 'email', 'c' || v, '(test)', 3, 4, 5
		   FROM hist_sites h CROSS JOIN hist_days d CROSS JOIN generate_series(1, 3) v
		   ON CONFLICT DO NOTHING`,
		`INSERT INTO imported_events (import_id, site_id, date, name, source_name, visitors, count)
		   SELECT h.import_id, h.id, d.date, 'event_' || v, 'Event ' || v, 3, 5
		   FROM hist_sites h CROSS JOIN hist_days d CROSS JOIN generate_series(1, 3) v
		   ON CONFLICT DO NOTHING`,
		`ANALYZE imported_events`,
		`ANALYZE imported_daily`,
		`ANALYZE imported_monthly`,
		`ANALYZE imported_dimensions`,
		`ANALYZE imported_acquisition`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed history: %v\n%s", err, stmt)
		}
	}

	for _, st := range merged {
		args := make([]any, len(st.args))
		for i, a := range st.args {
			args[i] = a.Value
		}
		rows, err := tx.QueryContext(ctx, `EXPLAIN `+st.query, args...)
		if err != nil {
			t.Fatalf("explain: %v\n%s", err, st.query)
		}
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		_ = rows.Close()
		if strings.Contains(plan.String(), "Seq Scan on imported_") {
			t.Errorf("a merged read scans an imported table sequentially:\n%s\n%s",
				strings.Join(strings.Fields(st.query), " "), plan.String())
		}
	}
}

// TestImportSeamClipIsWholeDaysAcrossDST pins the clip's day arithmetic without a database: a
// member range over Brussels' 25-hour fall-back day (27 October 2024) ends at midnight + 24 h − 1 µs
// — an hour before the day does — and must still count that imported day; a range that stops at
// 21:00, or a window that starts mid-day, must not.
func TestImportSeamClipIsWholeDaysAcrossDST(t *testing.T) {
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	scope := &database.ImportScope{SiteID: "s", Timezone: "Europe/Brussels", Coverage: &database.ImportCoverage{
		ImportID: "i", Source: "ga4", RangeStart: "2024-10-01", Through: "2024-10-31"}}
	day := time.Date(2024, 10, 27, 0, 0, 0, 0, brussels)
	if next := time.Date(2024, 10, 28, 0, 0, 0, 0, brussels); next.Sub(day) != 25*time.Hour {
		t.Fatalf("control: 27 October 2024 is %s long in Brussels, want 25h", next.Sub(day))
	}
	for _, tc := range []struct {
		name       string
		start, end time.Time
		want       string // the span's last day, "" for none
	}{
		{"the parser's end on a 25-hour day", day, day.Add(24*time.Hour - time.Microsecond), "2024-10-27"},
		{"a range stopping at 21:00", day, day.Add(22 * time.Hour), ""},
		{"a window starting at noon", day.Add(12 * time.Hour), day.AddDate(0, 0, 1).Add(-time.Microsecond), ""},
		{"a whole day", day.AddDate(0, 0, -1), day.Add(-time.Microsecond), "2024-10-26"},
	} {
		span := scope.Span(tc.start, tc.end)
		got := ""
		if span != nil {
			got = span.Through
		}
		if got != tc.want {
			t.Errorf("%s: span through %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestImportSeamMCPExcludedSourceHoldsOnEveryPath pins the §2.3a hedge (design §3.5a, M4-h): with
// the import's source in MCP_EXCLUDED_IMPORT_SOURCES, a read marked for the MCP surface merges
// nothing and its provenance says "surface_excluded" (still naming the days), on EVERY path a
// number can take — a scope the handler loaded, no scope at all (the leaf's own fallback load), and
// a scope loaded for another surface handed to an MCP read. The other surfaces keep merging, and a
// source the setting does not name is served on MCP too.
//
// MUTATION CHECKS: enforce the exclusion only in Provenance (not importedSpan) and the numbers
// merge; decide it only when a handler loads the scope and the fallback cases merge; reuse a
// context's scope whatever surface it was loaded for and the cross-surface case merges.
func TestImportSeamMCPExcludedSourceHoldsOnEveryPath(t *testing.T) {
	f := newSeamFixture(t)
	f.db.SetMCPExcludedImportSources([]string{sourceid.GA4})
	s, e := f.rangeOf(t, "mixed")
	bg := context.Background()
	mcpCtx := database.WithReadSurface(bg, database.ReadSurfaceMCP)
	const native, merged = 3, 34 // pageviews on the mixed range (TestImportSeamHeadlineAndSeries)

	pageviews := func(label string, ctx context.Context) int {
		t.Helper()
		st, err := f.db.GetStatsForDateRange(ctx, f.site.ID, s, e, "UTC")
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		return st.Pageviews
	}
	pageKeys := func(label string, ctx context.Context) map[string]string {
		t.Helper()
		pages, err := f.db.GetTopPages(ctx, f.site.ID, s, e, 10, nil)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		out := map[string]string{}
		for _, p := range pages {
			out[p.Path] = p.Sources.Instrument()
		}
		return out
	}

	// * The fallback: no scope on the context at all.
	if got := pageviews("mcp fallback", mcpCtx); got != native {
		t.Errorf("MCP read with no scope: %d pageviews, want the native %d", got, native)
	}
	if got := pageKeys("mcp fallback", mcpCtx); len(got) != 2 || got["/imported"] != "" || got["/shared"] != database.InstrumentMeasured {
		t.Errorf("MCP pages with no scope: %v, want the two native pages, measured", got)
	}
	if span, err := database.ImportedSpanForTest(f.db, mcpCtx, f.site.ID, s, e, nil, "page"); err != nil || span != nil {
		t.Errorf("the seam handed an MCP read span %+v (%v)", span, err)
	}
	if got := pageviews("rest fallback", bg); got != merged {
		t.Errorf("default surface: %d pageviews, want the merged %d — the setting is for MCP only", got, merged)
	}

	// * A scope the handler loaded under the MCP mark: numbers native, provenance says why.
	scope, err := f.db.LoadImportScope(mcpCtx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	if got := pageviews("mcp scope", database.WithImportScope(mcpCtx, scope)); got != native {
		t.Errorf("MCP read with its scope: %d pageviews, want %d", got, native)
	}
	excluded := provOf(false, seamDay(35), seamDay(11), sourceid.GA4, database.ImportedReasonSurfaceExcluded)
	if p := scope.Provenance(s, e, false); !reflect.DeepEqual(p, excluded) {
		t.Errorf("MCP provenance %s, want %s", provJSON(p), provJSON(excluded))
	}
	if p := scope.Provenance(s, e, true); !reflect.DeepEqual(p, excluded) {
		t.Errorf("MCP filtered provenance %s, want %s (surface_excluded wins: clearing the filter brings nothing in here)", provJSON(p), provJSON(excluded))
	}
	if p, err := f.db.DimensionProvenance(mcpCtx, scope, "exit_page", s, e, false); err != nil || !reflect.DeepEqual(p, excluded) {
		t.Errorf("MCP card provenance %s (%v), want %s", provJSON(p), err, provJSON(excluded))
	}
	if span := scope.SeriesSpan(s, e, "day", false); span != nil {
		t.Errorf("MCP series span %+v, want none", span)
	}

	// * A scope loaded for the default surface, handed to an MCP read, is not reused.
	restScope, err := f.db.LoadImportScope(bg, f.site)
	if err != nil {
		t.Fatal(err)
	}
	if p := restScope.Provenance(s, e, false); !p.Included {
		t.Errorf("default-surface provenance %s, want included", provJSON(p))
	}
	if got := pageviews("cross-surface", database.WithImportScope(mcpCtx, restScope)); got != native {
		t.Errorf("an MCP read given another surface's scope: %d pageviews, want %d", got, native)
	}

	// * A source the setting does not name is served on MCP as everywhere else.
	f.db.SetMCPExcludedImportSources([]string{sourceid.Plausible})
	if got := pageviews("other source", mcpCtx); got != merged {
		t.Errorf("MCP with only another source excluded: %d pageviews, want %d", got, merged)
	}
	scope, err = f.db.LoadImportScope(mcpCtx, f.site)
	if err != nil {
		t.Fatal(err)
	}
	if p := scope.Provenance(s, e, false); !p.Included || p.Reason != nil {
		t.Errorf("MCP provenance with another source excluded: %s, want included", provJSON(p))
	}
}

// TestImportSeamLanguageGroupsDeclineAnImportedRange pins the grouped Languages view's honesty
// rule (PULSE-173): it reads native events only, so on a range whose import holds language rows it
// returns nil ("grouping is not available here") and the dashboard falls back to the per-locale
// list, which merges the import. Every other range returns a non-nil slice, empty when there is
// nothing to group, so nil and empty never mean the same thing on the wire.
//
// MUTATION CHECKS (each red here): drop the importedSpan gate, and the imported and mixed ranges
// return native-only groups instead of nil; return nil for an empty result, and the empty range
// reads as "not available".
func TestImportSeamLanguageGroupsDeclineAnImportedRange(t *testing.T) {
	f := newSeamFixture(t)
	ctx := context.Background()

	for _, scenario := range []string{"imported", "mixed"} {
		s, e := f.rangeOf(t, scenario)
		got, err := f.db.GetLanguageGroupStats(ctx, f.site.ID, s, e, 50, nil)
		if err != nil {
			t.Fatalf("%s: %v", scenario, err)
		}
		if got != nil {
			t.Errorf("%s: got %d groups %+v, want nil: the range holds imported language rows the grouped view cannot merge", scenario, len(got), got)
		}
		flat, err := f.db.GetLanguageStats(ctx, f.site.ID, s, e, 50, nil)
		if err != nil {
			t.Fatalf("%s flat: %v", scenario, err)
		}
		merged := false
		for _, r := range flat {
			merged = merged || r.Language == seamImported.language
		}
		if !merged {
			t.Errorf("%s: the per-locale list the card falls back to lacks the imported %q row: %+v", scenario, seamImported.language, flat)
		}
	}

	s, e := f.rangeOf(t, "native")
	got, err := f.db.GetLanguageGroupStats(ctx, f.site.ID, s, e, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, g := range got {
		keys[g.Language] = true
	}
	if got == nil || len(got) != 2 || !keys[seamShared.language] || !keys[seamNative.language] {
		t.Errorf("native-only range: got %+v, want the %q and %q groups", got, seamShared.language, seamNative.language)
	}

	// * A filter never merges imported rows (importedSpan returns no span), so the grouped view
	// * serves the native groups on the mixed range when filtered.
	s, e = f.rangeOf(t, "mixed")
	got, err = f.db.GetLanguageGroupStats(ctx, f.site.ID, s, e, 50, seamFilter)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 1 || got[0].Language != seamShared.language {
		t.Errorf("filtered mixed range: got %+v, want only the %q group", got, seamShared.language)
	}

	// * After native start and before the first native event: nothing to group, and nothing
	// * imported. Available and empty: [], never nil.
	s, e = dayRange(t, seamDay(9), seamDay(8), time.UTC)
	got, err = f.db.GetLanguageGroupStats(ctx, f.site.ID, s, e, 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("empty native range: got %#v, want a non-nil empty slice", got)
	}
}
