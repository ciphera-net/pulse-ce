package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestPagesListReadsRouteThroughClickHouse: the Pages table's include=hours and the page scroll
// read are answered by ClickHouse under CH_READ_PAGES_TABLE. A ClickHouse-ONLY pageview carrying a
// scroll beacon is the proof: its hours and its scroll distribution cannot come from Postgres.
// Hours appear on a one-day range only and are absent without include=hours; include=bogus and
// by=bogus are 400s. With the surface off the table still answers (without hours) and the scroll
// read, which has no Postgres answer, is an error. Exactness is the equivalence suites' job
// (TestCHPageHoursEquivalence, TestCHPageScrollEquivalence); this proves the wiring.
func TestPagesListReadsRouteThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pages-list-chonly"
	session := "pages-list-chonly-" + siteID
	if _, err := ch.ExecContext(context.Background(), `INSERT INTO pulse.events (`+e2eChEventCols+`, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.New().String(), siteID, session, session, "pageview",
		marker, nil,
		nil, nil, nil, "desktop", nil,
		nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		time.Now().UTC(), nil, nil, nil, int16(70),
		false, nil, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("insert the ClickHouse-only pageview: %v", err)
	}

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}

	get := func(target string) (int, []byte) {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/pages/table", GetPagesTableHandler(db))
		r.GET("/sites/:id/pages/scroll", GetPageScrollHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+target, nil))
		return w.Code, w.Body.Bytes()
	}
	table := func(query string) ([]*database.PageTableRow, string) {
		t.Helper()
		code, body := get("/pages/table?" + query)
		if code != http.StatusOK {
			t.Fatalf("GET pages/table?%s: status %d, body %s", query, code, body)
		}
		var resp struct {
			Pages []*database.PageTableRow `json:"pages"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("decode: %v (body %s)", err, body)
		}
		return resp.Pages, string(body)
	}

	install(map[string]config.CHReadMode{CHPagesTableSurface: config.CHReadOn})

	// One day with include=hours: every row carries 24 hours summing to its pageviews, the
	// ClickHouse-only row included.
	rows, _ := table("period=today&include=hours")
	sawMarker := false
	for _, r := range rows {
		if len(r.Hours) != 24 {
			t.Fatalf("today with include=hours: %s has %d hours (%v)", r.Path, len(r.Hours), r.Hours)
		}
		var sum int64
		for _, v := range r.Hours {
			sum += v
		}
		if sum != r.Pageviews {
			t.Errorf("%s: hours sum to %d, pageviews %d", r.Path, sum, r.Pageviews)
		}
		sawMarker = sawMarker || r.Path == marker
	}
	if !sawMarker {
		t.Fatalf("today with include=hours: rows %+v lack the ClickHouse-only path", rows)
	}

	// No hours without include=hours, and none on a multi-day range.
	for _, q := range []string{"period=today", "period=7d&include=hours"} {
		if _, body := table(q); strings.Contains(body, `"hours"`) {
			t.Errorf("%s: the answer carries hours: %s", q, body)
		}
	}

	// The scroll read: the ClickHouse-only visit is the page's one visit, on desktop.
	code, body := get("/pages/scroll?period=today&path=" + url.QueryEscape(marker))
	if code != http.StatusOK {
		t.Fatalf("GET pages/scroll: status %d, body %s", code, body)
	}
	var scroll database.PageScrollBreakdown
	if err := json.Unmarshal(body, &scroll); err != nil {
		t.Fatalf("decode scroll: %v (body %s)", err, body)
	}
	want := database.ScrollDepthDistribution{Scroll25: 1, Scroll50: 1, TotalSessions: 1}
	if scroll.By != "device" || scroll.All != want || len(scroll.Rows) != 1 || scroll.Rows[0].Value != "desktop" || scroll.Rows[0].Depth != want {
		t.Fatalf("pages/scroll for the ClickHouse-only page: %s", body)
	}

	// Over DASHBOARD_CH_MAX_RANGE the scroll read is the dashboard's filtered raw read: with a
	// scan budget it answers the same visit, and without one the shape has no answer (never the
	// ClickHouse-only visit served some other way).
	SetDashboardCHGateConfig(745*time.Hour, 0, 0)
	t.Cleanup(cergResetLiveGate)
	overCap := "/pages/scroll?start_date=" + time.Now().UTC().AddDate(0, 0, -45).Format("2006-01-02") + "&end_date=" + time.Now().UTC().Format("2006-01-02") + "&path=" + url.QueryEscape(marker)
	if code, body := get(overCap); code < http.StatusBadRequest {
		t.Errorf("45 days with no scan budget: pages/scroll answered %d (%s), want no answer", code, body)
	}
	flSetBudget(t, 10_000_000)
	code, body = get(overCap)
	if code != http.StatusOK {
		t.Fatalf("45 days with a scan budget: GET pages/scroll: status %d, body %s", code, body)
	}
	var long database.PageScrollBreakdown
	if err := json.Unmarshal(body, &long); err != nil {
		t.Fatalf("decode the 45-day scroll: %v (body %s)", err, body)
	}
	if long.All != want || len(long.Rows) != 1 || long.Rows[0].Value != "desktop" || long.Rows[0].Depth != want {
		t.Fatalf("45 days with a scan budget: pages/scroll for the ClickHouse-only page: %s", body)
	}

	// The table itself, filtered, over the cap (20-11-2026): the same filtered raw read under the
	// same guards. With a scan budget it answers, the ClickHouse-only page among its rows. After the
	// ingest cut, with no budget, the shape has no answer, and the handler says so as the 422 the
	// analytics reads give a range they cannot build, never the 500 it gave until then.
	tableOverCap := "start_date=" + time.Now().UTC().AddDate(0, 0, -45).Format("2006-01-02") + "&end_date=" + time.Now().UTC().Format("2006-01-02") +
		"&limit=100&filters=" + url.QueryEscape("v2:device|is|desktop")
	longRows, _ := table(tableOverCap)
	sawMarker = false
	for _, r := range longRows {
		sawMarker = sawMarker || r.Path == marker
	}
	if !sawMarker {
		t.Fatalf("45 days, filtered, with a scan budget: pages/table rows %+v lack the ClickHouse-only path", longRows)
	}
	SetDashboardCHFilteredMaxScanRows(0)
	setIngestCut(t, true)
	if code, body := get("/pages/table?" + tableOverCap); code != http.StatusUnprocessableEntity {
		t.Errorf("45 days, filtered, no scan budget, after the cut: pages/table answered %d (%s), want 422", code, body)
	}
	setIngestCut(t, false)
	cergResetLiveGate()

	// Refusals.
	for _, target := range []string{"/pages/table?period=today&include=bogus", "/pages/scroll?period=today&by=bogus"} {
		if code, body := get(target); code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want 400 (%s)", target, code, body)
		}
	}

	// Surface off: the table answers from Postgres without hours; the scroll read has no answer.
	install(map[string]config.CHReadMode{})
	if rows, body := table("period=today&include=hours"); len(rows) == 0 || strings.Contains(body, `"hours"`) {
		t.Errorf("CH_READ_PAGES_TABLE off: want the Postgres table without hours, got %s", body)
	}
	if code, body := get("/pages/scroll?period=today&path=" + url.QueryEscape(marker)); code < http.StatusBadRequest {
		t.Errorf("CH_READ_PAGES_TABLE off: pages/scroll answered %d (%s), want an error (it has no Postgres answer)", code, body)
	}
}
