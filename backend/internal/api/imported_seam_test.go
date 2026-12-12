package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
)

// * The imported-history seam as the member dashboard serves it (PULSE-83 M3, design §3.5). The
// * merge lives in the leaf database functions; these pin what the handlers add — the `imported`
// * provenance — and that the combined dashboard and the per-card endpoints, which reach the same
// * leaves by different routes, serve the same numbers byte for byte.

func seamAPIDay(n int) string { return time.Now().UTC().AddDate(0, 0, -n).Format("2006-01-02") }

// seedSeamAPISite seeds a UTC site with three native single-page sessions on D-5 (two on /shared
// in Firefox, one on /native in Safari) and a completed import of D-60..D-11 — planned before a
// first native pageview on D-10 — carrying every importable dimension on D-30. The import is
// seeded through M1's own functions and holds no credential.
func seedSeamAPISite(t *testing.T, db *database.Client) (org string, site *database.Site, importID string) {
	t.Helper()
	return seedSeamAPISiteWithout(t, db)
}

// seedSeamAPISiteWithout is seedSeamAPISite whose import holds no row of the dimensions in drop:
// the shape of a source that cannot measure them (GA4 has no exit pages, Plausible's export no
// language or screen size, Simple Analytics no region).
func seedSeamAPISiteWithout(t *testing.T, db *database.Client, drop ...string) (org string, site *database.Site, importID string) {
	t.Helper()
	dropped := map[string]bool{}
	for _, d := range drop {
		dropped[d] = true
	}
	ensurePartitionsBack(t, db, 2)
	org = dbtesting.SeedOrg(t, db)
	s := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, s.ID); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, s.ID)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
	})

	at := time.Now().UTC().AddDate(0, 0, -5).Truncate(24 * time.Hour).Add(12 * time.Hour)
	for i, p := range []struct{ path, browser, country string }{
		{"/shared", "Firefox", "BE"}, {"/shared", "Firefox", "BE"}, {"/native", "Safari", "NL"},
	} {
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, region, city, browser,
				os, device_type, language, screen_resolution, utm_source, utm_medium, utm_campaign, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', $4, 'shared.example', $5, 'R', 'C', $6, 'Linux', 'desktop', 'nl',
				'1920x1080', 'news', 'email', 'launch', $7, false)`,
			uuid.New().String(), s.ID, uuid.New().String()[:32], p.path, p.country, p.browser, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}

	ctx := context.Background()
	imp, err := db.CreateDataImport(ctx, database.NewDataImport{SiteID: s.ID, Source: sourceid.GA4})
	if err != nil {
		t.Fatalf("create import: %v", err)
	}
	nativeStart := time.Now().UTC().AddDate(0, 0, -10).Truncate(24 * time.Hour).Add(12 * time.Hour)
	if err := db.StoreDataImportPlan(ctx, imp.ID, database.DataImportPlan{
		PropertyID: "properties/1", PropertyName: "Example", SourceTimezone: "UTC",
		RangeStart: seamAPIDay(60), RangeEnd: seamAPIDay(11), NativeStartAt: &nativeStart,
		Steps: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"report":"all","start":%q,"end":%q}`, seamAPIDay(60), seamAPIDay(11)))},
	}); err != nil {
		t.Fatalf("store plan: %v", err)
	}
	day := seamAPIDay(30)
	rows := database.ImportedRows{Daily: []database.ImportedDaily{{Date: day, Visitors: 7, Visits: 9, Pageviews: 20}}}
	for _, v := range []struct{ page, country, browser string }{{"/shared", "BE", "Firefox"}, {"/imported", "DE", "Chrome"}} {
		for dim, value := range map[string]string{
			"page": v.page, "entry_page": v.page, "exit_page": v.page, "country": v.country, "browser": v.browser,
			"os": "Windows", "device": "tablet", "language": "de", "screen_resolution": "1366x768",
		} {
			if dropped[dim] {
				continue
			}
			visits, pageviews := 4, 5
			rows.Dimensions = append(rows.Dimensions, database.ImportedDimension{Date: day, Dimension: dim, Value: value, Visitors: 3, Visits: &visits, Pageviews: &pageviews})
		}
		for _, dim := range []string{"region", "city"} {
			if dropped[dim] {
				continue
			}
			visits, pageviews := 4, 5
			rows.Dimensions = append(rows.Dimensions, database.ImportedDimension{Date: day, Dimension: dim, Parent: v.country, Value: "R-" + v.country, Visitors: 3, Visits: &visits, Pageviews: &pageviews})
		}
		src, med, camp := "src"+v.country, "cpc", "camp"
		rows.Acquisition = append(rows.Acquisition, database.ImportedAcquisition{Date: day, Referrer: "ref-" + v.country + ".example",
			UTMSource: &src, UTMMedium: &med, UTMCampaign: &camp, SrcSource: src, SrcMedium: med, SrcCampaign: camp,
			SrcChannelGroup: "(test)", Visitors: 3, Visits: 4, Pageviews: 5})
	}
	if _, err := db.ApplyDataImportStep(ctx, database.DataImportStepResult{ImportID: imp.ID, Returned: 1, Exhausted: true, Report: "all", Rows: rows}); err != nil {
		t.Fatalf("apply rows: %v", err)
	}
	if err := db.CompleteDataImport(ctx, imp.ID); err != nil {
		t.Fatalf("complete import: %v", err)
	}
	site, err = db.GetSiteByID(ctx, s.ID)
	if err != nil || site == nil || site.ImportThrough == nil {
		t.Fatalf("reload site: %+v, %v (import_through must be set)", site, err)
	}
	return org, site, imp.ID
}

func seamRouter(t *testing.T, db *database.Client, org string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	dc := cache.NewDashboardCache(rc)

	r := gin.New()
	r.Use(setOrg(org))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dc))
	r.GET("/sites/:id/stats", GetStatsHandler(db))
	r.GET("/sites/:id/daily", GetDailyStatsHandler(db))
	r.GET("/sites/:id/pages", GetTopPagesHandler(db))
	r.GET("/sites/:id/entry-pages", GetEntryPagesHandler(db))
	r.GET("/sites/:id/exit-pages", GetExitPagesHandler(db))
	r.GET("/sites/:id/referrers", GetTopReferrersHandler(db))
	r.GET("/sites/:id/channels", GetChannelsHandler(db))
	r.GET("/sites/:id/countries", GetCountriesHandler(db))
	r.GET("/sites/:id/cities", GetCitiesHandler(db))
	r.GET("/sites/:id/regions", GetRegionsHandler(db))
	r.GET("/sites/:id/languages", GetLanguagesHandler(db))
	r.GET("/sites/:id/browsers", GetBrowsersHandler(db))
	r.GET("/sites/:id/os", GetOSHandler(db))
	r.GET("/sites/:id/devices", GetDevicesHandler(db))
	r.GET("/sites/:id/screen-resolutions", GetScreenResolutionsHandler(db))
	r.GET("/sites/:id/campaigns", GetCampaignsHandler(db))
	r.GET("/sites/:id/goals/stats", GetGoalStatsHandler(db))
	r.POST("/sites/:id/reset", ResetSiteDataHandler(db))
	return r
}

func seamGet(t *testing.T, r *gin.Engine, path string) map[string]json.RawMessage {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
	return body
}

// TestImportSeamDashboardAndCardsServeTheSameNumbers is design §3.5's cross-family invariant: the
// combined /dashboard and the per-card endpoints reach the same
// leaf functions by different routes, and for one site and range they must serve byte-identical
// numbers — imported history included — and the same provenance: the headline's `imported`, and
// each card's own `imported` equal to the combined responses' `imported_cards` entry for it.
//
// MUTATION CHECK: merge in a handler instead of the leaf (e.g. only in buildDashboardFromDB) and
// the per-card bodies stop matching the dashboard's.
func TestImportSeamDashboardAndCardsServeTheSameNumbers(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISite(t, db)
	r := seamRouter(t, db, org)
	q := fmt.Sprintf("?start_date=%s&end_date=%s", seamAPIDay(35), seamAPIDay(1))
	base := "/sites/" + site.ID

	dash := seamGet(t, r, base+"/dashboard"+q+"&limit=10")

	wantImported := fmt.Sprintf(`{"included":true,"from":%q,"through":%q,"source":"ga4","reason":null}`, seamAPIDay(35), seamAPIDay(11))
	if string(dash["imported"]) != wantImported {
		t.Fatalf("dashboard imported = %s, want %s", dash["imported"], wantImported)
	}
	var stats database.Stats
	if err := json.Unmarshal(dash["stats"], &stats); err != nil {
		t.Fatal(err)
	}
	// * 3 native pageviews + the imported D-30's 20; 3 measured visits beside 3 + 9 visits.
	if stats.Pageviews != 23 || stats.Visitors != 10 || stats.Visits != 12 || stats.MeasuredVisits != 3 {
		t.Fatalf("dashboard stats %+v: the imported day is not merged", stats)
	}

	same := func(what string, a, b json.RawMessage) {
		t.Helper()
		if !bytes.Equal(a, b) {
			t.Errorf("%s differs:\n  dashboard: %s\n  card:      %s", what, a, b)
		}
		if len(a) == 0 || string(a) == "null" || string(a) == "[]" {
			t.Errorf("%s is empty; the comparison proves nothing", what)
		}
	}
	var dashCards map[string]json.RawMessage
	if err := json.Unmarshal(dash["imported_cards"], &dashCards); err != nil {
		t.Fatalf("dashboard imported_cards %s: %v", dash["imported_cards"], err)
	}
	cards := map[string]struct{ dim, dashKey, path, key string }{
		"top pages":          {"page", "top_pages", "/pages", "pages"},
		"entry pages":        {"entry_page", "entry_pages", "/entry-pages", "pages"},
		"exit pages":         {"exit_page", "exit_pages", "/exit-pages", "pages"},
		"referrers":          {"referrer", "top_referrers", "/referrers", "referrers"},
		"channels":           {"channel", "channels", "/channels", "channels"},
		"cities":             {"city", "cities", "/cities", "cities"},
		"regions":            {"region", "regions", "/regions", "regions"},
		"languages":          {"language", "languages", "/languages", "languages"},
		"browsers":           {"browser", "browsers", "/browsers", "browsers"},
		"os":                 {"os", "os", "/os", "os"},
		"devices":            {"device", "devices", "/devices", "devices"},
		"screen resolutions": {"screen_resolution", "screen_resolutions", "/screen-resolutions", "screen_resolutions"},
		"campaigns":          {"campaign", "campaigns", "/campaigns", "campaigns"},
	}
	for name, c := range cards {
		body := seamGet(t, r, base+c.path+q+"&limit=10")
		same(name, dash[c.dashKey], body[c.key])
		same(name+" provenance", dashCards[c.dim], body["imported"])
		// * This import supplied every dimension, so every card includes it.
		if string(body["imported"]) != wantImported {
			t.Errorf("%s imported = %s, want %s", name, body["imported"], wantImported)
		}
	}
	// * The chart answers with the headline's provenance.
	daily := seamGet(t, r, base+"/daily"+q+"&limit=10")
	same("daily", dash["daily_stats"], daily["stats"])
	same("daily provenance", dash["imported"], daily["imported"])
	if !bytes.Contains(dash["exit_pages"], []byte(`"/imported"`)) {
		t.Errorf("exit pages do not carry the imported-only page: %s", dash["exit_pages"])
	}

	// * The dashboard asks for 250 countries (the map); the card is asked for the same.
	countries := seamGet(t, r, base+"/countries"+q+"&limit=250")
	same("countries", dash["countries"], countries["countries"])
	same("countries provenance", dashCards["country"], countries["imported"])
	// * imported_cards names exactly the importable cards the dashboard carries.
	if len(dashCards) != len(cards)+1 {
		t.Errorf("dashboard imported_cards has %d cards %s, want %d", len(dashCards), dash["imported_cards"], len(cards)+1)
	}

	// * /stats serves the Stats fields flat, beside `imported`.
	var cardStats database.Stats
	statsBody := seamGet(t, r, base+"/stats"+q)
	raw, _ := json.Marshal(statsBody)
	if err := json.Unmarshal(raw, &cardStats); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(stats)
	b, _ := json.Marshal(cardStats)
	same("stats", a, b)
	same("stats provenance", dash["imported"], statsBody["imported"])
}

// TestImportSeamCardsSayWhetherTheImportSuppliedThem: no source supplies every dimension (GA4 has
// no exit pages; Plausible's export and Fathom no language or screen size; Simple Analytics no
// region or city), so each card merges, and says `included`, only when the import holds its rows
// (design §3.5). Over the same native traffic, for exit pages, languages, regions and screen
// resolutions:
//   - an import that SUPPLIED them merges them into the member card, the combined dashboard and —
//     where the dimension is public — the public API's /breakdown
//     (RunBreakdown, no floor under MCP D3), and every provenance says included;
//   - an import that did NOT leaves all of them native, and every provenance for the card says
//     "surface_unsupported", while the headline's `imported` and the page card still say included
//     (the control: the import is visible and merges elsewhere).
//
// For each card the combined dashboard and the card's own endpoint serve byte-identical rows and
// provenance.
//
// MUTATION CHECK: force database importSupplies to true and every "not supplied" card claims
// `included`.
func TestImportSeamCardsSayWhetherTheImportSuppliedThem(t *testing.T) {
	start, err := time.Parse("2006-01-02", seamAPIDay(35))
	if err != nil {
		t.Fatal(err)
	}
	end, err := time.Parse("2006-01-02", seamAPIDay(1))
	if err != nil {
		t.Fatal(err)
	}
	end = end.AddDate(0, 0, 1).Add(-time.Microsecond)
	q := fmt.Sprintf("?start_date=%s&end_date=%s", seamAPIDay(35), seamAPIDay(1))
	included := fmt.Sprintf(`{"included":true,"from":%q,"through":%q,"source":"ga4","reason":null}`, seamAPIDay(35), seamAPIDay(11))
	unsupported := fmt.Sprintf(`{"included":false,"from":%q,"through":%q,"source":"ga4","reason":"surface_unsupported"}`, seamAPIDay(35), seamAPIDay(11))

	// * Each card: its dimension, where it lives in each response, the value only the import holds,
	// * and — for a dimension the public /breakdown serves — what RunBreakdown returns at limit 10 and
	// * at a SMALL limit where the native top-N differs from the merged one, so a merge after the
	// * LIMIT shows. Native D-5: /shared twice and /native once; language nl; region R in BE twice
	// * and in NL once. Imported D-30: /shared and /imported, each 3 visitors, 4 visits, 5 pageviews,
	// * both in language de, in regions R-BE (BE) and R-DE (DE).
	type card struct {
		dim, path, key, dashKey, importedValue string
		small                                  int
		breakdown, breakdownSmall              [2]string // [supplied, not supplied]
	}
	cards := []card{
		{"exit_page", "/exit-pages", "pages", "exit_pages", `"/imported"`, 2,
			// * Exit rows count visits: /shared 2 native + 4 imported sessions.
			[2]string{"[/shared=6 /imported=4 /native=1]", "[/shared=2 /native=1]"},
			[2]string{"[/shared=6 /imported=4]", "[/shared=2 /native=1]"}},
		{"language", "/languages", "languages", "languages", `"de"`, 1,
			// * de: 6 imported visitors outrank nl's 3 native ones.
			[2]string{"[de=10 nl=3]", "[nl=3]"},
			[2]string{"[de=10]", "[nl=3]"}},
		{"region", "/regions", "regions", "regions", `"R-DE"`, 2,
			// * visitors, then pageviews, then the (region, country) key.
			[2]string{"[R-BE(BE)=5 R-DE(DE)=5 R(BE)=2 R(NL)=1]", "[R(BE)=2 R(NL)=1]"},
			[2]string{"[R-BE(BE)=5 R-DE(DE)=5]", "[R(BE)=2 R(NL)=1]"}},
		{"screen_resolution", "/screen-resolutions", "screen_resolutions", "screen_resolutions", `"1366x768"`, 0,
			[2]string{}, [2]string{}},
	}
	drop := make([]string, 0, len(cards))
	for _, c := range cards {
		drop = append(drop, c.dim)
	}

	for i, tc := range []struct {
		name       string
		drop       []string
		provenance string
	}{
		{"supplied", nil, included},
		{"not supplied", drop, unsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := dbtesting.OpenDB(t)
			org, site, _ := seedSeamAPISiteWithout(t, db, tc.drop...)
			r := seamRouter(t, db, org)
			base := "/sites/" + site.ID
			dash := seamGet(t, r, base+"/dashboard"+q+"&limit=10")
			if string(dash["imported"]) != included {
				t.Fatalf("control: dashboard imported = %s, want %s", dash["imported"], included)
			}
			var dashCards map[string]json.RawMessage
			if err := json.Unmarshal(dash["imported_cards"], &dashCards); err != nil {
				t.Fatal(err)
			}
			if string(dashCards["page"]) != included {
				t.Fatalf("control: the page card says %s, want %s", dashCards["page"], included)
			}
			for _, c := range cards {
				body := seamGet(t, r, base+c.path+q+"&limit=10")
				for what, raw := range map[string]json.RawMessage{
					"card imported":            body["imported"],
					"dashboard imported_cards": dashCards[c.dim],
				} {
					if string(raw) != tc.provenance {
						t.Errorf("%s %s = %s, want %s", c.dim, what, raw, tc.provenance)
					}
				}
				if !bytes.Equal(dash[c.dashKey], body[c.key]) {
					t.Errorf("%s rows differ:\n  dashboard: %s\n  card:      %s", c.dim, dash[c.dashKey], body[c.key])
				}
				if got := bytes.Contains(body[c.key], []byte(c.importedValue)); got != (tc.drop == nil) {
					t.Errorf("%s card carries the imported-only value %s: %v, want %v (%s)", c.dim, c.importedValue, got, tc.drop == nil, body[c.key])
				}
				if c.breakdown[i] == "" {
					continue // * screen_resolution is not a public breakdown dimension
				}
				for limit, want := range map[int]string{10: c.breakdown[i], c.small: c.breakdownSmall[i]} {
					rows, err := RunBreakdown(context.Background(), db, site, BreakdownQuery{Dimension: c.dim, Start: start, End: end, Limit: limit})
					if err != nil {
						t.Fatalf("%s breakdown: %v", c.dim, err)
					}
					var out []string
					for _, row := range rows {
						v := row.Value
						if row.Country != nil {
							v += "(" + *row.Country + ")"
						}
						out = append(out, fmt.Sprintf("%s=%d", v, row.Pageviews))
					}
					if got := fmt.Sprint(out); got != want {
						t.Errorf("%s breakdown at limit %d: %s, want %s", c.dim, limit, got, want)
					}
				}
			}
			// * The public page breakdown merges the import in both cases (the control).
			rows, err := RunBreakdown(context.Background(), db, site, BreakdownQuery{Dimension: publicv1.DimensionPage, Start: start, End: end, Limit: 10})
			if err != nil || len(rows) != 3 || rows[0].Value != "/shared" || rows[0].Pageviews != 7 {
				t.Errorf("control: page breakdown %+v (%v), want /shared=7 first", rows, err)
			}
		})
	}
}

// TestImportSeamFilteredResponsesSayFiltered: a filtered read merges nothing, and its provenance
// names the imported days it left out, with reason "filtered".
func TestImportSeamFilteredResponsesSayFiltered(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISite(t, db)
	r := seamRouter(t, db, org)
	q := fmt.Sprintf("?start_date=%s&end_date=%s&filters=browser|is|Firefox", seamAPIDay(35), seamAPIDay(1))
	want := fmt.Sprintf(`{"included":false,"from":%q,"through":%q,"source":"ga4","reason":"filtered"}`, seamAPIDay(35), seamAPIDay(11))
	for _, path := range []string{"/dashboard", "/stats", "/pages", "/countries", "/daily"} {
		body := seamGet(t, r, "/sites/"+site.ID+path+q)
		if string(body["imported"]) != want {
			t.Errorf("%s: imported = %s, want %s", path, body["imported"], want)
		}
	}
	dash := seamGet(t, r, "/sites/"+site.ID+"/dashboard"+q)
	var stats database.Stats
	if err := json.Unmarshal(dash["stats"], &stats); err != nil {
		t.Fatal(err)
	}
	if stats.Pageviews != 2 || stats.Visitors != 2 {
		t.Errorf("filtered stats %+v, want the two native Firefox sessions only", stats)
	}
	// * An hourly series cannot hold an imported day, and says why.
	hourly := seamGet(t, r, fmt.Sprintf("/sites/%s/daily?start_date=%s&end_date=%s&interval=hour", site.ID, seamAPIDay(31), seamAPIDay(29)))
	if want := fmt.Sprintf(`{"included":false,"from":%q,"through":%q,"source":"ga4","reason":"granularity"}`, seamAPIDay(31), seamAPIDay(29)); string(hourly["imported"]) != want {
		t.Errorf("hourly: imported = %s, want %s", hourly["imported"], want)
	}
}

// TestImportSeamResetHandlerCancelsTheImport: POST /sites/:id/reset with analytics cancels the
// site's import (M1 left this for the read seam) and audits it as data_import_cancelled — naming
// the import and its source, never the source account.
func TestImportSeamResetHandlerCancelsTheImport(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, importID := seedSeamAPISite(t, db)
	r := seamRouter(t, db, org)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sites/"+site.ID+"/reset", bytes.NewBufferString(`{"modules":["analytics"]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", w.Code, w.Body.String())
	}
	imp, err := db.GetDataImport(context.Background(), importID)
	if err != nil || imp == nil || imp.Status != database.DataImportCancelled {
		t.Fatalf("after the reset the import is %+v (%v), want cancelled", imp, err)
	}
	var through *time.Time
	if err := db.DB().QueryRow(`SELECT import_through FROM sites WHERE id = $1`, site.ID).Scan(&through); err != nil || through != nil {
		t.Errorf("import_through = %v (%v), want NULL", through, err)
	}
	var payload []byte
	if err := db.DB().QueryRow(`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'data_import_cancelled'`, org).Scan(&payload); err != nil {
		t.Fatalf("no data_import_cancelled audit row: %v", err)
	}
	var got map[string]string
	_ = json.Unmarshal(payload, &got)
	if got["import_id"] != importID || got["source"] != "ga4" || got["trigger"] != "site_reset" {
		t.Errorf("audit payload %s", payload)
	}

	q := fmt.Sprintf("?start_date=%s&end_date=%s", seamAPIDay(35), seamAPIDay(1))
	if body := seamGet(t, r, "/sites/"+site.ID+"/stats"+q); string(body["imported"]) != `{"included":false,"from":null,"through":null,"source":null,"reason":null}` {
		t.Errorf("after the reset /stats still reports imported history: %s", body["imported"])
	}
}

// 🔑 PULSE-120 M12-f through the handlers: the goals card's two routes — the combined /dashboard
// (goal_counts beside imported_goals) and /goals/stats (goal_counts beside imported) — serve byte-identical rows and provenance for one site and range, with imported events
// merged by name and every row's instrument and native_count; filtered, the rows are Pulse-measured
// only and every provenance says "filtered". An import holding no events leaves the card native and
// says "surface_unsupported" (the rows seeded here are added to seedSeamAPISite's import directly).
func TestImportSeamGoalsRoutesServeTheSameMergedRows(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, importID := seedSeamAPISite(t, db)
	r := seamRouter(t, db, org)
	q := fmt.Sprintf("?start_date=%s&end_date=%s&limit=10", seamAPIDay(35), seamAPIDay(1))
	base := "/sites/" + site.ID

	// * Before any event row exists: the import holds none, so the card stays native.
	unsupported := fmt.Sprintf(`{"included":false,"from":%q,"through":%q,"source":"ga4","reason":"surface_unsupported"}`, seamAPIDay(35), seamAPIDay(11))
	if got := seamGet(t, r, base+"/goals/stats"+q)["imported"]; string(got) != unsupported {
		t.Fatalf("goals provenance of an import with no events = %s, want %s", got, unsupported)
	}

	if _, err := db.DB().Exec(`INSERT INTO imported_events (import_id, site_id, date, name, source_name, visitors, count) VALUES
		($1, $2, $3::date, 'outbound_link', 'Outbound Link: Click', 30, 40),
		($1, $2, $3::date, 'signup', 'Signup', 8, 10)`, importID, site.ID, seamAPIDay(30)); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().AddDate(0, 0, -5).Truncate(24 * time.Hour).Add(13 * time.Hour)
	for i, name := range []string{"outbound_link", "outbound_link", "native_only"} {
		if _, err := db.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, browser, device_type, timestamp, excluded)
			VALUES ($1, $2, $3, $4, '/', 'Firefox', 'desktop', $5, false)`, uuid.NewString(), site.ID, "goal-s-"+name, name, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	dash := seamGet(t, r, base+"/dashboard"+q)
	stats := seamGet(t, r, base+"/goals/stats"+q)
	included := fmt.Sprintf(`{"included":true,"from":%q,"through":%q,"source":"ga4","reason":null}`, seamAPIDay(35), seamAPIDay(11))
	want := `[{"event_name":"outbound_link","count":42,"visitors":31,"instrument":"mixed","native_count":2},` +
		`{"event_name":"signup","count":10,"visitors":8,"instrument":"imported","native_count":0},` +
		`{"event_name":"native_only","count":1,"visitors":1,"instrument":"measured","native_count":1}]`
	for name, pair := range map[string][2]json.RawMessage{
		"/dashboard":   {dash["goal_counts"], dash["imported_goals"]},
		"/goals/stats": {stats["goal_counts"], stats["imported"]},
	} {
		if string(pair[0]) != want {
			t.Errorf("%s goal_counts =\n%s\nwant\n%s", name, pair[0], want)
		}
		if string(pair[1]) != included {
			t.Errorf("%s goals provenance = %s, want %s", name, pair[1], included)
		}
	}

	fq := q + "&filters=browser|is|Firefox"
	filtered := fmt.Sprintf(`{"included":false,"from":%q,"through":%q,"source":"ga4","reason":"filtered"}`, seamAPIDay(35), seamAPIDay(11))
	for path, keys := range map[string][2]string{
		"/dashboard": {"goal_counts", "imported_goals"}, "/goals/stats": {"goal_counts", "imported"},
	} {
		body := seamGet(t, r, base+path+fq)
		if string(body[keys[1]]) != filtered || bytes.Contains(body[keys[0]], []byte("signup")) || bytes.Contains(body[keys[0]], []byte(`"imported"`)) {
			t.Errorf("filtered %s = %s / %s", path, body[keys[0]], body[keys[1]])
		}
	}
}
