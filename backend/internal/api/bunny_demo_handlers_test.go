//go:build !community

package api

// The two CDN handlers that fetch from Bunny at request time (/bunny/regions and /bunny/live), for the demo site
// (PUL-34 E7) and, as the control, for an ordinary site. The demo's answer is the model's, and nothing about it may
// reach Bunny: every test here replaces both upstreams (fetchBunnyStatistics, fetchBunnyHourlyStatistics) with
// functions that fail the test, so an outbound call is a failure, not a 502 that looks like an answer.
//
// The branch is the site verifySiteOwnership returned, so each answer is checked on BOTH surfaces: visitors on
// /api/v1/public/sites/:id through the real gate, and the demo's own team on /api/v1/sites/:id. The demo site is given
// a stored connection and a key that decrypts, as the provisioned one has: without the branch the handlers would
// open that key and call Bunny with it.
//
// The tests that open a database are DB-backed and selected in CI by
// ci/selectors/test/integration/internal/api/demo-cdn-responder.txt; the one that needs none runs everywhere.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/bunny"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/demosite/model"
	"github.com/ciphera/pulse-backend/internal/encryption"
)

const cdnTestEncryptionKey = "0123456789abcdef0123456789abcdef"

// resetCDNCaches empties both handlers' per-process caches now and when the test ends. They are keyed by site and
// range and answer for one and two minutes, so without this a second request, on the other surface, would be served the
// first one's payload and prove nothing about its own branch.
func resetCDNCaches(t *testing.T) {
	t.Helper()
	clearCaches := func() {
		regionCache.Lock()
		regionCache.m = map[string]regionCacheEntry{}
		regionCache.Unlock()
		liveCache.Lock()
		liveCache.m = map[string]liveCacheEntry{}
		liveCache.Unlock()
	}
	clearCaches()
	t.Cleanup(clearCaches)
}

// failOnBunnyCalls replaces both upstreams with functions that fail the test, and counts the calls. The failure is
// t.Errorf, not t.Fatalf: the regions upstream runs on errgroup goroutines, where Fatalf is not allowed.
func failOnBunnyCalls(t *testing.T) *atomic.Int64 {
	t.Helper()
	var calls atomic.Int64
	realStats, realHourly := fetchBunnyStatistics, fetchBunnyHourlyStatistics
	fetchBunnyStatistics = func(_ context.Context, _ string, _ int64, from, to string) (*bunny.StatisticsResponse, error) {
		calls.Add(1)
		t.Errorf("an outbound call to Bunny's daily /statistics (%s..%s): the demo site's regions must come from the model", from, to)
		return nil, errors.New("an outbound call is a failure in this test")
	}
	fetchBunnyHourlyStatistics = func(_ context.Context, _ string, _ int64, from, to time.Time) (*bunny.StatisticsResponse, error) {
		calls.Add(1)
		t.Errorf("an outbound call to Bunny's hourly /statistics (%s..%s): the demo site's live hours must come from the model", from, to)
		return nil, errors.New("an outbound call is a failure in this test")
	}
	t.Cleanup(func() { fetchBunnyStatistics, fetchBunnyHourlyStatistics = realStats, realHourly })
	return &calls
}

// seedBunnyConnection stores a connection whose key decrypts under cdnTestEncryptionKey. It goes with the site's
// deletion (ON DELETE CASCADE).
func seedBunnyConnection(t *testing.T, db *database.Client, siteID, orgID, apiKey string, pullZoneID int64) {
	t.Helper()
	sealed, err := encryption.Encrypt([]byte(apiKey), []byte(cdnTestEncryptionKey))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := db.DB().Exec(`
		INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key)
		VALUES ($1, $2, $3, 'zone', $4)`, siteID, orgID, pullZoneID, sealed); err != nil {
		t.Fatalf("insert bunny_connection: %v", err)
	}
}

// seedModelCDNDays stores the model's whole UTC days from..to (the way the generator stores them) and returns each day's
// bandwidth by date.
func seedModelCDNDays(t *testing.T, db *database.Client, siteID string, days ...time.Time) map[string]int64 {
	t.Helper()
	stored := map[string]int64{}
	for _, day := range days {
		s := model.CDNDay(siteID, day, day.AddDate(0, 0, 1))
		if err := db.UpsertBunnyData(context.Background(), siteID, day, s.Bandwidth, s.BandwidthCached, s.Requests, s.RequestsCached, s.Err3xx, s.Err4xx, s.Err5xx, s.OriginMs); err != nil {
			t.Fatalf("store %s: %v", day.Format("2006-01-02"), err)
		}
		stored[day.Format("2006-01-02")] = s.Bandwidth
	}
	return stored
}

func daysBetween(from, to time.Time) []time.Time {
	var out []time.Time
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		out = append(out, d)
	}
	return out
}

func storedBetween(stored map[string]int64, from, to time.Time) int64 {
	var sum int64
	for _, d := range daysBetween(from, to) {
		sum += stored[d.Format("2006-01-02")]
	}
	return sum
}

// cdnPublicRouter is the two CDN routes on the public share surface the way the route list registers them: behind the
// real gate, with the database as the gate's site store.
func cdnPublicRouter(db *database.Client, sites SiteAccessStore, cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := NewPublicShareGroup(r, (*redis.Client)(nil), cfg, "/api/v1/public")
	registerPublicShareRoutes(g, (*redis.Client)(nil), cfg, (*database.Client)(nil), sites, []PublicShareRoute{
		DemoRoute("/sites/:id/bunny/regions", SharePageCDN, GetBunnyRegionsHandler(db, cfg)),
		DemoRoute("/sites/:id/bunny/live", SharePageCDN, GetBunnyLiveHandler(db, cfg)),
	})
	return r
}

// cdnMemberRouter is the same two routes for a member of the site's team, the way main.go registers them on /sites/:id.
func cdnMemberRouter(db *database.Client, cfg *config.Config, orgID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/bunny/regions", GetBunnyRegionsHandler(db, cfg))
	r.GET("/sites/:id/bunny/live", GetBunnyLiveHandler(db, cfg))
	return r
}

func cdnGet(r *gin.Engine, path string) (int, []byte) {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.Bytes()
}

type cdnSurface struct {
	name   string
	router *gin.Engine
	prefix string // what comes before /sites/<id>/...
}

type regionsBody struct {
	Regions        []bunny.GeoEntry `json:"regions"`
	TotalBandwidth int64            `json:"total_bandwidth"`
	Range          struct {
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"range"`
	AgeCapped bool `json:"age_capped"`
}

type liveBody struct {
	Hours      []bunny.HourlyStats `json:"hours"`
	InProgress *bunny.HourlyStats  `json:"in_progress"`
	Totals     map[string]int64    `json:"totals"`
	Range      struct {
		Start time.Time `json:"start"`
		End   time.Time `json:"end"`
	} `json:"range"`
}

func decodeRegions(t *testing.T, label string, code int, body []byte) regionsBody {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("%s: %d %s, want 200", label, code, body)
	}
	var out regionsBody
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: decode %s: %v", label, body, err)
	}
	return out
}

func decodeLive(t *testing.T, label string, code int, body []byte) liveBody {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("%s: %d %s, want 200", label, code, body)
	}
	var out liveBody
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: decode %s: %v", label, body, err)
	}
	return out
}

// checkLiveIsTheModels asserts what the live handler made of the model's hours: the window, the model's hour for every
// completed bucket, an in-progress bucket that is the model's hour partly served, and totals of the completed hours only.
func checkLiveIsTheModels(t *testing.T, label, siteID string, hours int, got liveBody) {
	t.Helper()
	if want := got.Range.End.Add(-time.Duration(hours) * time.Hour); !got.Range.Start.Equal(want) {
		t.Errorf("%s: range.start %s, want %s (end minus %d hours)", label, got.Range.Start, want, hours)
	}
	if !got.Range.End.Equal(got.Range.End.Truncate(time.Hour)) {
		t.Errorf("%s: range.end %s is not the top of an hour", label, got.Range.End)
	}
	if len(got.Hours) != hours {
		t.Fatalf("%s: %d completed hours, want %d", label, len(got.Hours), hours)
	}
	var requests, cached, bandwidth, bandwidthCached, e4, e5 int64
	for i, h := range got.Hours {
		hour := got.Range.Start.Add(time.Duration(i) * time.Hour)
		if !h.Hour.Equal(hour) {
			t.Fatalf("%s: hour %d is %s, want %s (ascending, gapless, none in progress)", label, i, h.Hour, hour)
		}
		full := model.CDNHour(siteID, hour)
		if h.BandwidthUsed != full.Bandwidth || h.BandwidthCached != full.BandwidthCached || h.RequestsServed != full.Requests ||
			h.RequestsCached != full.RequestsCached || h.Error3xx != full.Err3xx || h.Error4xx != full.Err4xx || h.Error5xx != full.Err5xx {
			t.Errorf("%s: %s is %+v, the model's hour for the site is %+v", label, hour.Format(time.RFC3339), h, full)
		}
		requests += h.RequestsServed
		cached += h.RequestsCached
		bandwidth += h.BandwidthUsed
		bandwidthCached += h.BandwidthCached
		e4 += h.Error4xx
		e5 += h.Error5xx
	}
	want := map[string]int64{"requests": requests, "requests_cached": cached, "bandwidth": bandwidth, "bandwidth_cached": bandwidthCached, "error_4xx": e4, "error_5xx": e5}
	for k, v := range want {
		if got.Totals[k] != v {
			t.Errorf("%s: totals.%s = %d, the completed hours add up to %d (the hour in progress is not in the totals)", label, k, got.Totals[k], v)
		}
	}
	if _, ok := got.Totals["error_3xx"]; ok || len(got.Totals) != len(want) {
		t.Errorf("%s: totals carry %v, want exactly %d keys and no error_3xx", label, got.Totals, len(want))
	}
	ip := got.InProgress
	if ip == nil {
		t.Fatalf("%s: in_progress is null for a window that ends at the current hour", label)
	}
	if !ip.Hour.Equal(got.Range.End) {
		t.Errorf("%s: in_progress is %s, want the hour the range ends on, %s", label, ip.Hour, got.Range.End)
	}
	full := model.CDNHour(siteID, got.Range.End)
	if ip.RequestsServed > full.Requests || ip.BandwidthUsed > full.Bandwidth || ip.RequestsCached > ip.RequestsServed || ip.BandwidthCached > ip.BandwidthUsed {
		t.Errorf("%s: in_progress %+v is not part of the model's hour %+v", label, *ip, full)
	}
}

// demoCDNFixture is the demo site as provisioned for these tests: its team, a stored connection, and no other demo
// site in the database (dbtesting.SeedDemoSite refuses to make a second).
type demoCDNFixture struct {
	db   *database.Client
	org  string
	demo *database.Site
	cfg  *config.Config
}

func newDemoCDNFixture(t *testing.T) demoCDNFixture {
	t.Helper()
	db := dbtesting.OpenDB(t)
	resetCDNCaches(t)
	org := dbtesting.SeedOrg(t, db)
	demo := dbtesting.SeedDemoSite(t, db, org)
	seedBunnyConnection(t, db, demo.ID, org, "a-key-that-opens-nothing", 4242)
	return demoCDNFixture{db: db, org: org, demo: demo, cfg: &config.Config{EncryptionKey: cdnTestEncryptionKey}}
}

func (f demoCDNFixture) surfaces() []cdnSurface {
	return []cdnSurface{
		{"visitors on the public surface", cdnPublicRouter(f.db, f.db, f.cfg), "/api/v1/public"},
		{"the demo's own team", cdnMemberRouter(f.db, f.cfg, f.org), ""},
	}
}

// TestDemoCDNRegionsAreTheStoredDaysSplitByEdgeOnBothSurfaces: the regions of the demo site are its stored bandwidth
// for the range, divided among the model's edges, the total is the stored total, and nothing reaches Bunny.
//
// MUTATION CHECK: take the demo branch out of GetBunnyRegionsHandler and both surfaces decrypt the stored key and call the
// upstream, which fails this test; key the branch on isPublicFullFidelity(c) instead of site.IsDemo and the team's surface
// does.
func TestDemoCDNRegionsAreTheStoredDaysSplitByEdgeOnBothSurfaces(t *testing.T) {
	f := newDemoCDNFixture(t)
	calls := failOnBunnyCalls(t)

	today := utcMidnight(time.Now())
	stored := seedModelCDNDays(t, f.db, f.demo.ID, daysBetween(today.AddDate(0, 0, -70), today.AddDate(0, 0, -1))...)
	start, end := today.AddDate(0, 0, -60), today.AddDate(0, 0, -1)
	query := "/bunny/regions?start_date=" + start.Format("2006-01-02") + "&end_date=" + end.Format("2006-01-02")
	wantTotal := storedBetween(stored, start, end)

	var bodies [][]byte
	for _, s := range f.surfaces() {
		resetCDNCaches(t)
		code, body := cdnGet(s.router, s.prefix+"/sites/"+f.demo.ID+query)
		got := decodeRegions(t, s.name, code, body)
		bodies = append(bodies, body)

		if got.Range.Start != start.Format("2006-01-02") || got.Range.End != end.Format("2006-01-02") || got.AgeCapped {
			t.Errorf("%s: range %+v age_capped %v, want %s..%s not capped", s.name, got.Range, got.AgeCapped, start.Format("2006-01-02"), end.Format("2006-01-02"))
		}
		if got.TotalBandwidth != wantTotal {
			t.Errorf("%s: total_bandwidth %d, the stored days of the range add up to %d", s.name, got.TotalBandwidth, wantTotal)
		}
		var sum int64
		for _, r := range got.Regions {
			sum += r.Bandwidth
		}
		if sum != got.TotalBandwidth {
			t.Errorf("%s: the regions add up to %d, total_bandwidth says %d", s.name, sum, got.TotalBandwidth)
		}
		if len(got.Regions) != len(model.POPShares()) {
			t.Errorf("%s: %d regions, want the model's %d edges", s.name, len(got.Regions), len(model.POPShares()))
		}
		if !sort.SliceIsSorted(got.Regions, func(i, j int) bool {
			if got.Regions[i].Bandwidth != got.Regions[j].Bandwidth {
				return got.Regions[i].Bandwidth > got.Regions[j].Bandwidth
			}
			return got.Regions[i].Region < got.Regions[j].Region
		}) {
			t.Errorf("%s: regions are not sorted by bandwidth descending then name: %+v", s.name, got.Regions)
		}
		// Each edge holds its share of the total, to the one byte per window that the whole-byte division can move it.
		var shareSum float64
		for _, p := range model.POPShares() {
			shareSum += p.Share
		}
		byRegion := map[string]int64{}
		for _, r := range got.Regions {
			byRegion[r.Region] = r.Bandwidth
		}
		for _, p := range model.POPShares() {
			if want := float64(wantTotal) * p.Share / shareSum; math.Abs(float64(byRegion[p.Label])-want) >= 2 {
				t.Errorf("%s: %s has %d bytes, its share of %d is %.1f", s.name, p.Label, byRegion[p.Label], wantTotal, want)
			}
		}
	}
	if string(bodies[0]) != string(bodies[1]) {
		t.Errorf("the two surfaces answered differently:\n public %s\n team   %s", bodies[0], bodies[1])
	}
	if calls.Load() != 0 {
		t.Errorf("%d outbound calls", calls.Load())
	}
}

// TestDemoCDNRegionsKeepTheAgeCapTheWindowsAndTheEmptyAnswer: only the upstream is replaced. The age cap clamps the start
// and the regions cover only what is inside it, a range wholly older than the cap answers as it always did, and a
// window with nothing stored has no regions rather than a row of zeros.
//
// MUTATION CHECK: ask the stored days for the requested range instead of the windows' (read from the handler's start
// instead of the windows') and the age-capped total includes the days Bunny would refuse.
func TestDemoCDNRegionsKeepTheAgeCapTheWindowsAndTheEmptyAnswer(t *testing.T) {
	f := newDemoCDNFixture(t)
	calls := failOnBunnyCalls(t)
	if _, err := f.db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, f.demo.ID); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	dbtesting.SetSiteRetention(t, f.db, f.demo.ID, 24) // * the 420 days below stay inside it

	today := utcMidnight(time.Now())
	stored := seedModelCDNDays(t, f.db, f.demo.ID,
		today.AddDate(0, 0, -420), today.AddDate(0, 0, -380), today.AddDate(0, 0, -360), today.AddDate(0, 0, -1))
	format := func(d time.Time) string { return d.Format("2006-01-02") }

	for _, s := range f.surfaces() {
		base := s.prefix + "/sites/" + f.demo.ID + "/bunny/regions"

		// All time over 420 days of stored data: clamped to Bunny's cap, which the answer says, and the days older than it
		// are not in the regions.
		resetCDNCaches(t)
		oldestBefore := bunny.OldestStatisticsDay(time.Now())
		code, body := cdnGet(s.router, base+"?period=all")
		oldestAfter := bunny.OldestStatisticsDay(time.Now())
		got := decodeRegions(t, s.name+": all time", code, body)
		if !got.AgeCapped {
			t.Errorf("%s: all time over 420 days is not age_capped", s.name)
		}
		if got.Range.Start != format(oldestBefore) && got.Range.Start != format(oldestAfter) {
			t.Errorf("%s: range.start %s, want the cap %s", s.name, got.Range.Start, format(oldestBefore))
		}
		if got.Range.End != format(today.AddDate(0, 0, -1)) {
			t.Errorf("%s: range.end %s, want the last stored day %s", s.name, got.Range.End, format(today.AddDate(0, 0, -1)))
		}
		inside := stored[format(today.AddDate(0, 0, -360))] + stored[format(today.AddDate(0, 0, -1))]
		if got.TotalBandwidth != inside {
			t.Errorf("%s: all time totals %d, want the %d of the two stored days inside the cap (the 380 and 420 day old rows are outside it)", s.name, got.TotalBandwidth, inside)
		}

		// A range wholly older than the cap: production's early answer, with the REQUESTED start.
		resetCDNCaches(t)
		old1, old2 := today.AddDate(0, 0, -500), today.AddDate(0, 0, -400)
		code, body = cdnGet(s.router, base+"?start_date="+format(old1)+"&end_date="+format(old2))
		got = decodeRegions(t, s.name+": older than the cap", code, body)
		if len(got.Regions) != 0 || got.TotalBandwidth != 0 || !got.AgeCapped || got.Range.Start != format(old1) || got.Range.End != format(old2) {
			t.Errorf("%s: older than the cap answered %+v, want no regions, total 0, age_capped, the requested range", s.name, got)
		}

		// A window with nothing stored: no regions, never zeros.
		resetCDNCaches(t)
		fut1, fut2 := today.AddDate(0, 0, 10), today.AddDate(0, 0, 20)
		code, body = cdnGet(s.router, base+"?start_date="+format(fut1)+"&end_date="+format(fut2))
		if !strings.Contains(string(body), `"regions":[]`) {
			t.Errorf("%s: a window with nothing stored answered %s, want \"regions\":[] (an empty list, not null and not zeros)", s.name, body)
		}
		got = decodeRegions(t, s.name+": nothing stored", code, body)
		if len(got.Regions) != 0 || got.TotalBandwidth != 0 || got.AgeCapped || got.Range.Start != format(fut1) || got.Range.End != format(fut2) {
			t.Errorf("%s: a window with nothing stored answered %+v, want no regions, total 0, not capped, the requested range", s.name, got)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("%d outbound calls", calls.Load())
	}
}

// TestDemoCDNLiveIsTheModelsHoursOnBothSurfaces: the demo site's last hours are the model's, on both surfaces, in the
// handler's own shape: completed hours ascending, the current hour apart as in_progress, totals of the completed ones,
// the hours parameter bounded as always; and the model is keyed from the stored id, not the URL's spelling of it.
//
// MUTATION CHECK: key the branch on isPublicFullFidelity(c) and the team's surface calls Bunny; pass the URL's siteID to
// demoHourlyStatistics instead of site.ID and the upper-case request below draws other hours.
func TestDemoCDNLiveIsTheModelsHoursOnBothSurfaces(t *testing.T) {
	f := newDemoCDNFixture(t)
	calls := failOnBunnyCalls(t)

	for _, s := range f.surfaces() {
		base := s.prefix + "/sites/" + f.demo.ID + "/bunny/live"
		for _, hours := range []int{24, 1, 48} {
			resetCDNCaches(t)
			path := base
			if hours != 24 {
				path = fmt.Sprintf("%s?hours=%d", base, hours)
			}
			code, body := cdnGet(s.router, path)
			checkLiveIsTheModels(t, fmt.Sprintf("%s, %d hours", s.name, hours), f.demo.ID, hours, decodeLive(t, s.name, code, body))
		}
		for _, bad := range []string{"0", "49", "abc", "-1"} {
			resetCDNCaches(t)
			code, body := cdnGet(s.router, base+"?hours="+bad)
			if code != http.StatusBadRequest || !strings.Contains(string(body), "hours must be an integer between 1 and 48") {
				t.Errorf("%s: hours=%s answered %d %s, want the handler's 400", s.name, bad, code, body)
			}
		}
	}

	// On /sites/:id the URL may spell the id in upper case; the model is keyed from the row's id all the same.
	resetCDNCaches(t)
	member := cdnMemberRouter(f.db, f.cfg, f.org)
	code, body := cdnGet(member, "/sites/"+strings.ToUpper(f.demo.ID)+"/bunny/live")
	checkLiveIsTheModels(t, "the team, id in upper case", f.demo.ID, 24, decodeLive(t, "upper case", code, body))

	if calls.Load() != 0 {
		t.Errorf("%d outbound calls", calls.Load())
	}
}

// TestDemoCDNLiveOnThePublicSurfaceNeedsNoDatabaseOrBunny: through the real gate with a fake site store, a nil database
// client and no encryption key (the ordinary path would 503 at once), the demo site's live hours are the model's. It
// opens no database, so it runs in the unit lane; a customer's link is still refused before the handler.
func TestDemoCDNLiveOnThePublicSurfaceNeedsNoDatabaseOrBunny(t *testing.T) {
	resetCDNCaches(t)
	calls := failOnBunnyCalls(t)
	sites := fakeShareSites{
		shareTestDemo:    {ID: shareTestDemo, IsDemo: true},
		shareTestCustAll: {ID: shareTestCustAll, IsPublic: true, SharePages: AllSharePages},
	}
	cfg := &config.Config{}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := NewPublicShareGroup(r, (*redis.Client)(nil), cfg, "/api/v1/public")
	registerPublicShareRoutes(g, (*redis.Client)(nil), cfg, (*database.Client)(nil), sites, []PublicShareRoute{
		DemoRoute("/sites/:id/bunny/live", SharePageCDN, GetBunnyLiveHandler((*database.Client)(nil), cfg)),
	})

	code, body := cdnGet(r, "/api/v1/public/sites/"+shareTestDemo+"/bunny/live")
	checkLiveIsTheModels(t, "demo, no database", shareTestDemo, 24, decodeLive(t, "demo, no database", code, body))
	if code, _ := cdnGet(r, "/api/v1/public/sites/"+shareTestCustAll+"/bunny/live"); code != http.StatusNotFound {
		t.Errorf("a customer's link that shares every page answered %d, want the gate's 404 for a demo-only route", code)
	}
	if calls.Load() != 0 {
		t.Errorf("%d outbound calls", calls.Load())
	}
}

// TestCDNHandlersStillServeAnOrdinarySiteFromBunny is the control: the branch is the site's is_demo flag and nothing else.
// An ordinary site with a stored connection is served what the upstream answers, through the seams, with the handlers'
// own windows, in_progress split and totals.
//
// MUTATION CHECK: branch on anything an ordinary site also satisfies (say, a stored connection) and its answers
// become the model's, which fails the markers below.
func TestCDNHandlersStillServeAnOrdinarySiteFromBunny(t *testing.T) {
	db := dbtesting.OpenDB(t)
	resetCDNCaches(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	seedBunnyConnection(t, db, site.ID, org, "the-customers-key", 4242)
	cfg := &config.Config{EncryptionKey: cdnTestEncryptionKey}

	var mu sync.Mutex
	var regionWindowsAsked []regionWindow
	var liveFrom, liveTo time.Time
	realStats, realHourly := fetchBunnyStatistics, fetchBunnyHourlyStatistics
	t.Cleanup(func() { fetchBunnyStatistics, fetchBunnyHourlyStatistics = realStats, realHourly })
	fetchBunnyStatistics = func(_ context.Context, apiKey string, pullZoneID int64, from, to string) (*bunny.StatisticsResponse, error) {
		if apiKey != "the-customers-key" || pullZoneID != 4242 {
			return nil, fmt.Errorf("unexpected credentials %q / %d", apiKey, pullZoneID)
		}
		mu.Lock()
		regionWindowsAsked = append(regionWindowsAsked, regionWindow{from, to})
		mu.Unlock()
		return &bunny.StatisticsResponse{GeoTrafficDistribution: map[string]int64{"EU: Marker, XX": 7}}, nil
	}
	fetchBunnyHourlyStatistics = func(_ context.Context, apiKey string, pullZoneID int64, from, to time.Time) (*bunny.StatisticsResponse, error) {
		if apiKey != "the-customers-key" || pullZoneID != 4242 {
			return nil, fmt.Errorf("unexpected credentials %q / %d", apiKey, pullZoneID)
		}
		mu.Lock()
		liveFrom, liveTo = from, to
		mu.Unlock()
		st := &bunny.StatisticsResponse{
			BandwidthUsedChart: map[string]int64{}, BandwidthCachedChart: map[string]int64{}, RequestsServedChart: map[string]int64{},
			PullRequestsPulledChart: map[string]int64{}, Error3xxChart: map[string]int64{}, Error4xxChart: map[string]int64{},
			Error5xxChart: map[string]int64{}, OriginResponseTimeChart: map[string]float64{},
		}
		for i, h := 1, from; !h.After(to); i, h = i+1, h.Add(time.Hour) {
			key := h.Format(time.RFC3339)
			st.BandwidthUsedChart[key] = int64(1000 * i)
			st.BandwidthCachedChart[key] = int64(900 * i)
			st.RequestsServedChart[key] = int64(10 * i)
			st.PullRequestsPulledChart[key] = int64(i)
			st.OriginResponseTimeChart[key] = 111
		}
		return st, nil
	}

	member := cdnMemberRouter(db, cfg, org)
	today := utcMidnight(time.Now())
	start, end := today.AddDate(0, 0, -60), today.AddDate(0, 0, -1)
	code, body := cdnGet(member, "/sites/"+site.ID+"/bunny/regions?start_date="+start.Format("2006-01-02")+"&end_date="+end.Format("2006-01-02"))
	regions := decodeRegions(t, "regions", code, body)
	if len(regionWindowsAsked) != 2 {
		t.Errorf("Bunny was asked for %d windows, want 2 (60 days in 39 day windows)", len(regionWindowsAsked))
	}
	if len(regions.Regions) != 1 || regions.Regions[0].Region != "EU: Marker, XX" || regions.Regions[0].Bandwidth != 14 || regions.TotalBandwidth != 14 {
		t.Errorf("regions answered %+v, want the upstream's marker region summed over its 2 windows (14)", regions)
	}

	code, body = cdnGet(member, "/sites/"+site.ID+"/bunny/live")
	live := decodeLive(t, "live", code, body)
	if !liveTo.Equal(live.Range.End) || liveTo.Sub(liveFrom) != 24*time.Hour {
		t.Errorf("Bunny was asked for %s..%s, want the 24 hours ending at range.end %s", liveFrom, liveTo, live.Range.End)
	}
	if len(live.Hours) != 24 || live.Hours[0].BandwidthUsed != 1000 || live.Hours[23].BandwidthUsed != 24000 {
		t.Errorf("live hours %+v, want the upstream's 24 completed hours (1000 .. 24000 bytes)", live.Hours)
	}
	if live.InProgress == nil || live.InProgress.BandwidthUsed != 25000 || !live.InProgress.Hour.Equal(live.Range.End) {
		t.Errorf("in_progress %+v, want the upstream's 25th bucket (25000 bytes) at range.end", live.InProgress)
	}
	if live.Totals["bandwidth"] != 1000*(24*25/2) {
		t.Errorf("totals.bandwidth %d, want the completed hours only (%d)", live.Totals["bandwidth"], 1000*(24*25/2))
	}
	if live.Hours[0].OriginResponseTime == nil || *live.Hours[0].OriginResponseTime != 111 {
		t.Errorf("origin response %v, want 111 where the hour had pulls", live.Hours[0].OriginResponseTime)
	}
}

// TestCDNHandlersKeepProductionsErrorAnswersForAnOrdinarySite: the connection, key and fetch block moved into helpers; its
// answers did not change. Every refusal below is the handler's own, for both endpoints, and none of them is cached.
func TestCDNHandlersKeepProductionsErrorAnswersForAnOrdinarySite(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	realStats, realHourly := fetchBunnyStatistics, fetchBunnyHourlyStatistics
	t.Cleanup(func() { fetchBunnyStatistics, fetchBunnyHourlyStatistics = realStats, realHourly })

	today := utcMidnight(time.Now())
	regionsPath := "/bunny/regions?start_date=" + today.AddDate(0, 0, -10).Format("2006-01-02") + "&end_date=" + today.AddDate(0, 0, -1).Format("2006-01-02")
	endpoints := map[string]struct {
		query, failed string
	}{
		"regions": {regionsPath, "Failed to fetch edge regions from Bunny"},
		"live":    {"/bunny/live", "Failed to fetch live statistics from Bunny"},
	}

	for name, ep := range endpoints {
		for _, tc := range []struct {
			label  string
			setup  func(t *testing.T, siteID string)
			cfg    *config.Config
			status int
			error  string
		}{
			{"no connection", func(*testing.T, string) {}, &config.Config{EncryptionKey: cdnTestEncryptionKey}, http.StatusNotFound, "BunnyCDN is not connected"},
			{"no encryption key configured", func(t *testing.T, id string) { seedBunnyConnection(t, db, id, org, "k", 1) }, &config.Config{}, http.StatusServiceUnavailable, "CDN integration is not configured"},
			{"a key sealed under another secret", func(t *testing.T, id string) { seedBunnyConnection(t, db, id, org, "k", 1) }, &config.Config{EncryptionKey: "ffffffffffffffffffffffffffffffff"}, http.StatusBadGateway, "Failed to read CDN credentials. Reconnect BunnyCDN in Settings."},
			{"the upstream fails", func(t *testing.T, id string) { seedBunnyConnection(t, db, id, org, "k", 1) }, &config.Config{EncryptionKey: cdnTestEncryptionKey}, http.StatusBadGateway, ep.failed},
		} {
			resetCDNCaches(t)
			site := dbtesting.SeedSite(t, db, org)
			tc.setup(t, site.ID)
			fetchBunnyStatistics = func(context.Context, string, int64, string, string) (*bunny.StatisticsResponse, error) {
				return nil, errors.New("bunny is down")
			}
			fetchBunnyHourlyStatistics = func(context.Context, string, int64, time.Time, time.Time) (*bunny.StatisticsResponse, error) {
				return nil, errors.New("bunny is down")
			}
			code, body := cdnGet(cdnMemberRouter(db, tc.cfg, org), "/sites/"+site.ID+ep.query)
			var got struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(body, &got)
			if code != tc.status || got.Error != tc.error {
				t.Errorf("%s, %s: %d %s, want %d %q", name, tc.label, code, body, tc.status, tc.error)
			}
		}
	}

	// An empty chart on a 200 is the handler's 502, not a page of zeros (live only: its guard is past the upstream).
	resetCDNCaches(t)
	site := dbtesting.SeedSite(t, db, org)
	seedBunnyConnection(t, db, site.ID, org, "k", 1)
	fetchBunnyHourlyStatistics = func(context.Context, string, int64, time.Time, time.Time) (*bunny.StatisticsResponse, error) {
		return &bunny.StatisticsResponse{}, nil
	}
	code, body := cdnGet(cdnMemberRouter(db, &config.Config{EncryptionKey: cdnTestEncryptionKey}, org), "/sites/"+site.ID+"/bunny/live")
	if code != http.StatusBadGateway || !strings.Contains(string(body), "Failed to fetch live statistics from Bunny") {
		t.Errorf("an empty chart on a 200: %d %s, want the handler's 502", code, body)
	}
}
