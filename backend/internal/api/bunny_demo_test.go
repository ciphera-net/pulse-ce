//go:build !community

package api

// The demo site's CDN responder (bunny_demo.go), without a database: the edge split of the stored bandwidth, the
// regions' windows over a stored-days reader, and the hourly statistics the live handler flattens. The handlers on
// both surfaces are in bunny_demo_handlers_test.go.
//
// Nothing here pins a value the model draws: the expectations are the model's own functions, called at test time, or
// laws (a sum, an order, a bound) that hold whatever the model draws.

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/bunny"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/demosite/model"
)

const demoCDNTestSite = "5e2c1a3b-0d4f-4e6a-9b7c-8d1e2f3a4b50"

func popLabels() map[string]bool {
	out := map[string]bool{}
	for _, s := range model.POPShares() {
		out[s.Label] = true
	}
	return out
}

// TestPopSplitAddsUpToTheBytesExactly: the regions card's total is the stored bandwidth, to the byte, whatever the total.
//
// MUTATION CHECK: hand the leftover bytes to nobody (delete the loop after the sort) and every total that the shares do
// not divide evenly comes up short.
func TestPopSplitAddsUpToTheBytesExactly(t *testing.T) {
	labels := popLabels()
	for _, bytes := range []int64{1, 2, 7, 13, 99, 1_000, 123_456_789, 8_000_000_000_007, math.MaxInt64 / 4, math.MaxInt64} {
		got := popSplit(bytes, model.POPShares())
		var sum int64
		for label, part := range got {
			if !labels[label] {
				t.Errorf("%d bytes: %q is not one of the model's edges", bytes, label)
			}
			if part <= 0 {
				t.Errorf("%d bytes: %q got %d; an edge with nothing is left out, never a zero", bytes, label, part)
			}
			sum += part
		}
		if sum != bytes {
			t.Errorf("%d bytes divided into parts that add up to %d", bytes, sum)
		}
	}
}

// TestPopSplitFollowsTheShares: every part is its share of the bytes, to within the one byte the whole-byte division
// can move it, and a larger share never gets fewer bytes than a smaller one.
func TestPopSplitFollowsTheShares(t *testing.T) {
	shares := model.POPShares()
	var total float64
	for _, s := range shares {
		total += s.Share
	}
	const bytes = int64(1_234_567_890_123)
	got := popSplit(bytes, shares)
	for _, s := range shares {
		want := float64(bytes) * s.Share / total
		if math.Abs(float64(got[s.Label])-want) >= 1 {
			t.Errorf("%s: %d bytes, its share of %d is %.2f", s.Label, got[s.Label], bytes, want)
		}
	}
	for _, a := range shares {
		for _, b := range shares {
			if a.Share > b.Share && got[a.Label] < got[b.Label] {
				t.Errorf("%s (share %v) got %d bytes, fewer than %s (share %v) with %d", a.Label, a.Share, got[a.Label], b.Label, b.Share, got[b.Label])
			}
		}
	}
}

func TestPopSplitEdgeCases(t *testing.T) {
	// Nothing to divide, or nothing to divide it by, is an empty map (not nil: callers merge it).
	for name, got := range map[string]map[string]int64{
		"no bytes":            popSplit(0, model.POPShares()),
		"negative bytes":      popSplit(-5, model.POPShares()),
		"no shares":           popSplit(100, nil),
		"only empty shares":   popSplit(100, []model.POPShare{{Label: "a", Share: 0}, {Label: "b", Share: -1}}),
		"a share of nothing":  popSplit(100, []model.POPShare{{Label: "a", Share: 0}}),
		"one byte, no shares": popSplit(1, []model.POPShare{}),
	} {
		if got == nil || len(got) != 0 {
			t.Errorf("%s: %v, want an empty map", name, got)
		}
	}

	// Shares are proportions, not fractions of one: the larger remainder gets the leftover byte.
	if got := popSplit(10, []model.POPShare{{Label: "a", Share: 2}, {Label: "b", Share: 1}}); !reflect.DeepEqual(got, map[string]int64{"a": 7, "b": 3}) {
		t.Errorf("2:1 over 10 bytes = %v, want a=7 b=3", got)
	}
	// Equal remainders go in list order, so the split is the same every time.
	if got := popSplit(10, []model.POPShare{{Label: "a", Share: 1}, {Label: "b", Share: 1}, {Label: "c", Share: 1}}); !reflect.DeepEqual(got, map[string]int64{"a": 4, "b": 3, "c": 3}) {
		t.Errorf("1:1:1 over 10 bytes = %v, want a=4 b=3 c=3", got)
	}
	// An edge too small to get a byte is left out, not drawn as a zero.
	got := popSplit(3, []model.POPShare{{Label: "big", Share: 0.98}, {Label: "tiny", Share: 0.01}, {Label: "tiny2", Share: 0.01}})
	if got["tiny"] != 0 || got["tiny2"] != 0 || got["big"] != 3 || len(got) != 1 {
		t.Errorf("3 bytes over 98:1:1 = %v, want only big=3", got)
	}
	// A label that is listed twice is one edge.
	if got := popSplit(10, []model.POPShare{{Label: "a", Share: 1}, {Label: "a", Share: 1}}); !reflect.DeepEqual(got, map[string]int64{"a": 10}) {
		t.Errorf("a listed twice = %v, want a=10", got)
	}
}

// fakeDailyStore stands in for bunny_data: the stored days, served as the SQL range read serves them.
type fakeDailyStore struct {
	rows  []database.BunnyDailyRow
	err   error
	calls []fakeDailyCall
}

type fakeDailyCall struct {
	siteID   string
	from, to time.Time
}

func (f *fakeDailyStore) GetBunnyDailyStats(_ context.Context, siteID string, from, to time.Time) ([]database.BunnyDailyRow, error) {
	f.calls = append(f.calls, fakeDailyCall{siteID, from, to})
	if f.err != nil {
		return nil, f.err
	}
	var out []database.BunnyDailyRow
	for _, r := range f.rows {
		d, err := time.Parse("2006-01-02", r.Date)
		if err == nil && (d.Before(from) || d.After(to)) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// modelDays is count days of the model's CDN, one stored row each, the last day being the day before end.
func modelDays(site string, end time.Time, count int) []database.BunnyDailyRow {
	var rows []database.BunnyDailyRow
	for i := count; i >= 1; i-- {
		day := end.AddDate(0, 0, -i)
		s := model.CDNDay(site, day, day.AddDate(0, 0, 1))
		rows = append(rows, database.BunnyDailyRow{Date: day.Format("2006-01-02"), BandwidthUsed: s.Bandwidth})
	}
	return rows
}

func bandwidthBetween(rows []database.BunnyDailyRow, from, to string) int64 {
	var sum int64
	for _, r := range rows {
		if r.Date >= from && r.Date <= to {
			sum += r.BandwidthUsed
		}
	}
	return sum
}

func chunkTotal(chunk map[string]int64) int64 {
	var sum int64
	for _, v := range chunk {
		sum += v
	}
	return sum
}

// TestDemoRegionChunksAreTheStoredDaysOfEachWindow: one distribution per window, the stored bandwidth of the window's
// days divided among the model's edges; one read of the stored days for all of them.
//
// MUTATION CHECK: sum every stored day into every window (drop the date test in the window loop) and each window's
// total is the whole range's.
func TestDemoRegionChunksAreTheStoredDaysOfEachWindow(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	rows := modelDays(demoCDNTestSite, now, 100)
	store := &fakeDailyStore{rows: rows}
	start, end := now.AddDate(0, 0, -80), now.AddDate(0, 0, -1)
	_, windows := regionWindows(start, end, now)
	if len(windows) != 3 {
		t.Fatalf("setup: 80 days make %d windows, want 3", len(windows))
	}

	chunks, err := demoRegionChunks(context.Background(), store, demoCDNTestSite, windows)
	if err != nil {
		t.Fatalf("demoRegionChunks: %v", err)
	}
	if len(store.calls) != 1 {
		t.Fatalf("%d reads of the stored days, want 1 for all the windows", len(store.calls))
	}
	if c := store.calls[0]; c.siteID != demoCDNTestSite || c.from.Format("2006-01-02") != windows[0].from || c.to.Format("2006-01-02") != windows[len(windows)-1].to {
		t.Errorf("the read was %+v, want the site over %s..%s", c, windows[0].from, windows[len(windows)-1].to)
	}
	if len(chunks) != len(windows) {
		t.Fatalf("%d chunks for %d windows", len(chunks), len(windows))
	}
	labels := popLabels()
	for i, w := range windows {
		want := bandwidthBetween(rows, w.from, w.to)
		if want == 0 {
			t.Fatalf("setup: window %d (%s..%s) has no stored bandwidth", i, w.from, w.to)
		}
		if got := chunkTotal(chunks[i]); got != want {
			t.Errorf("window %d (%s..%s): the distribution adds up to %d, the stored days to %d", i, w.from, w.to, got, want)
		}
		for label := range chunks[i] {
			if !labels[label] {
				t.Errorf("window %d: %q is not one of the model's edges", i, label)
			}
		}
	}
	merged := bunny.MergeGeoDistributions(chunks)
	var total int64
	for _, e := range merged {
		total += e.Bandwidth
	}
	if want := bandwidthBetween(rows, windows[0].from, windows[len(windows)-1].to); total != want {
		t.Errorf("merged regions add up to %d, the stored range to %d", total, want)
	}
}

// TestDemoRegionChunksNeverInventARegion: a window with no stored bandwidth is an empty distribution, not a row of
// zeros per edge, and stored days that no window names are not counted.
func TestDemoRegionChunksNeverInventARegion(t *testing.T) {
	rows := []database.BunnyDailyRow{
		{Date: "2026-10-01", BandwidthUsed: 1_000_000},
		{Date: "2026-10-05", BandwidthUsed: 5_000_000}, // in the gap between the two windows below
		{Date: "2026-10-10", BandwidthUsed: 0},         // a stored day of no bandwidth
	}
	windows := []regionWindow{
		{"2026-10-01", "2026-10-03"}, // one stored day
		{"2026-10-08", "2026-10-12"}, // only a zero day
		{"2030-01-01", "2030-02-08"}, // the future: no rows at all
	}
	chunks, err := demoRegionChunks(context.Background(), &fakeDailyStore{rows: rows}, demoCDNTestSite, windows)
	if err != nil {
		t.Fatalf("demoRegionChunks: %v", err)
	}
	if got := chunkTotal(chunks[0]); got != 1_000_000 {
		t.Errorf("the first window adds up to %d, want its one stored day (the day in the gap must not count)", got)
	}
	for _, i := range []int{1, 2} {
		if chunks[i] == nil || len(chunks[i]) != 0 {
			t.Errorf("window %d = %v, want an empty distribution", i, chunks[i])
		}
	}
	if merged := bunny.MergeGeoDistributions(chunks[1:]); len(merged) != 0 {
		t.Errorf("windows with no bandwidth merged into regions %v, want none", merged)
	}
}

func TestDemoRegionChunksFailLoudly(t *testing.T) {
	win := []regionWindow{{"2026-10-01", "2026-10-03"}}
	ctx := context.Background()

	boom := errors.New("replica gone")
	if _, err := demoRegionChunks(ctx, &fakeDailyStore{err: boom}, demoCDNTestSite, win); !errors.Is(err, boom) {
		t.Errorf("a failed read: %v, want it to carry the store's error", err)
	}
	if _, err := demoRegionChunks(ctx, &fakeDailyStore{rows: []database.BunnyDailyRow{{Date: "yesterday", BandwidthUsed: 1}}}, demoCDNTestSite, win); err == nil {
		t.Error("a stored day whose date cannot be read was skipped; a card built from a partial read must not be served")
	}
	for _, bad := range []regionWindow{{"x", "2026-10-03"}, {"2026-10-01", "y"}} {
		if _, err := demoRegionChunks(ctx, &fakeDailyStore{}, demoCDNTestSite, []regionWindow{bad}); err == nil {
			t.Errorf("window %+v was accepted", bad)
		}
	}
	// No windows, no read.
	store := &fakeDailyStore{}
	chunks, err := demoRegionChunks(ctx, store, demoCDNTestSite, nil)
	if err != nil || len(chunks) != 0 || len(store.calls) != 0 {
		t.Errorf("no windows: %v, %d chunks, %d reads, want nothing at all", err, len(chunks), len(store.calls))
	}
}

func approxCount(got, full int64, f float64) bool {
	return math.Abs(float64(got)-float64(full)*f) <= 0.5+1e-6
}

// TestDemoHourlyStatisticsAreTheModelsHoursAndFlattenLikeBunnys: what the live handler reads of a response, hour by
// hour, is the model's hour; the hour in progress is the model's hour scaled by what has passed of it.
//
// MUTATION CHECK: leave the in-progress hour whole (delete the partialHour call) and the partial-hour test below fails;
// key the model from another site id and every hour differs from the model's for the site.
func TestDemoHourlyStatisticsAreTheModelsHoursAndFlattenLikeBunnys(t *testing.T) {
	now := time.Date(2026, 10, 20, 9, 25, 30, 0, time.UTC) // 25 min 30 s into the hour
	to := now.Truncate(time.Hour)
	from := to.Add(-24 * time.Hour)
	stats := demoHourlyStatistics(demoCDNTestSite, from, to, now)

	rows := bunny.FlattenHourlyStats(stats, from, to)
	if len(rows) != 25 {
		t.Fatalf("%d buckets for a 24 hour window with both bounds, want 25", len(rows))
	}
	for i, r := range rows {
		hour := from.Add(time.Duration(i) * time.Hour)
		if !r.Hour.Equal(hour) {
			t.Fatalf("bucket %d is %s, want %s: ascending and gapless", i, r.Hour, hour)
		}
		full := model.CDNHour(demoCDNTestSite, hour)
		if r.Hour.Equal(to) {
			continue // the partial hour has its own test
		}
		if r.BandwidthUsed != full.Bandwidth || r.BandwidthCached != full.BandwidthCached ||
			r.RequestsServed != full.Requests || r.RequestsCached != full.RequestsCached ||
			r.Error3xx != full.Err3xx || r.Error4xx != full.Err4xx || r.Error5xx != full.Err5xx {
			t.Errorf("%s: flattened to %+v, the model's hour is %+v", hour.Format(time.RFC3339), r, full)
		}
		pulled := full.Requests - full.RequestsCached
		switch {
		case pulled == 0 && r.OriginResponseTime != nil:
			t.Errorf("%s: an hour with no origin pulls reads an origin time of %v, want none", hour.Format(time.RFC3339), *r.OriginResponseTime)
		case pulled > 0 && (r.OriginResponseTime == nil || *r.OriginResponseTime != full.OriginMs):
			t.Errorf("%s: the origin time is %v, the model's is %v", hour.Format(time.RFC3339), r.OriginResponseTime, full.OriginMs)
		}
	}

	// Every hour is in every chart that is per hour, under a key Bunny's own responses use.
	charts := map[string]int{
		"BandwidthUsedChart": len(stats.BandwidthUsedChart), "BandwidthCachedChart": len(stats.BandwidthCachedChart),
		"RequestsServedChart": len(stats.RequestsServedChart), "PullRequestsPulledChart": len(stats.PullRequestsPulledChart),
		"Error3xxChart": len(stats.Error3xxChart), "Error4xxChart": len(stats.Error4xxChart), "Error5xxChart": len(stats.Error5xxChart),
		"OriginResponseTimeChart": len(stats.OriginResponseTimeChart),
	}
	for name, n := range charts {
		if n != 25 {
			t.Errorf("%s has %d hours, want 25", name, n)
		}
	}
	for key := range stats.BandwidthUsedChart {
		if !strings.HasSuffix(key, "Z") {
			t.Errorf("key %q is not UTC RFC 3339 as Bunny writes it", key)
		}
		if _, err := time.Parse(time.RFC3339, key); err != nil {
			t.Errorf("key %q does not parse: %v", key, err)
		}
	}

	// The totals and the edges of the window agree with the hours.
	var bw, req int64
	for _, v := range stats.BandwidthUsedChart {
		bw += v
	}
	for _, v := range stats.RequestsServedChart {
		req += v
	}
	if stats.TotalBandwidthUsed != bw || stats.TotalRequestsServed != req {
		t.Errorf("totals %d bytes / %d requests, the charts add up to %d / %d", stats.TotalBandwidthUsed, stats.TotalRequestsServed, bw, req)
	}
	if got := chunkTotal(stats.GeoTrafficDistribution); got != bw {
		t.Errorf("the edge distribution adds up to %d bytes, the hours to %d", got, bw)
	}
	for label := range stats.GeoTrafficDistribution {
		if !popLabels()[label] {
			t.Errorf("edge %q is not one of the model's", label)
		}
	}
}

// TestDemoHourlyStatisticsFillTheHourInProgressByTheTimePassed: a bucket that is still filling holds what the hour has
// served so far.
func TestDemoHourlyStatisticsFillTheHourInProgressByTheTimePassed(t *testing.T) {
	to := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	full := model.CDNHour(demoCDNTestSite, to)
	if full.Requests < 100 {
		t.Fatalf("setup: the model's hour has only %d requests, too few to tell a fraction", full.Requests)
	}
	for _, elapsed := range []time.Duration{90 * time.Second, 15 * time.Minute, 25*time.Minute + 30*time.Second, 59 * time.Minute} {
		now := to.Add(elapsed)
		rows := bunny.FlattenHourlyStats(demoHourlyStatistics(demoCDNTestSite, to.Add(-2*time.Hour), to, now), to.Add(-2*time.Hour), to)
		last := rows[len(rows)-1]
		if !last.Hour.Equal(to) {
			t.Fatalf("the last bucket is %s, want the hour in progress %s", last.Hour, to)
		}
		f := elapsed.Seconds() / 3600
		for name, pair := range map[string][2]int64{
			"bandwidth": {last.BandwidthUsed, full.Bandwidth}, "bandwidth cached": {last.BandwidthCached, full.BandwidthCached},
			"requests": {last.RequestsServed, full.Requests}, "requests cached": {last.RequestsCached, full.RequestsCached},
		} {
			if !approxCount(pair[0], pair[1], f) {
				t.Errorf("after %v, %s is %d; the model's whole hour is %d, so %v of it is %.1f", elapsed, name, pair[0], pair[1], f, float64(pair[1])*f)
			}
		}
		if last.RequestsCached > last.RequestsServed || last.BandwidthCached > last.BandwidthUsed {
			t.Errorf("after %v, cached passes served: %+v", elapsed, last)
		}
		if last.OriginResponseTime == nil || *last.OriginResponseTime != full.OriginMs {
			t.Errorf("after %v, the origin average is %v, an average is not scaled: want %v", elapsed, last.OriginResponseTime, full.OriginMs)
		}
	}

	// A running clock, no time passed: the bucket is there and empty, the way a new hour starts.
	rows := bunny.FlattenHourlyStats(demoHourlyStatistics(demoCDNTestSite, to.Add(-2*time.Hour), to, to), to.Add(-2*time.Hour), to)
	last := rows[len(rows)-1]
	if !last.Hour.Equal(to) || last.RequestsServed != 0 || last.BandwidthUsed != 0 || last.OriginResponseTime != nil {
		t.Errorf("an hour that has just begun = %+v, want an empty bucket with no origin time", last)
	}
}

// TestDemoHourlyStatisticsNeverPlotTheFuture: an hour that has not started is not in the answer, whatever window was asked.
func TestDemoHourlyStatisticsNeverPlotTheFuture(t *testing.T) {
	now := time.Date(2026, 10, 20, 9, 25, 0, 0, time.UTC)
	from := now.Truncate(time.Hour).Add(-3 * time.Hour)
	stats := demoHourlyStatistics(demoCDNTestSite, from, now.Truncate(time.Hour).Add(5*time.Hour), now)
	if len(stats.BandwidthUsedChart) != 4 {
		t.Errorf("%d buckets, want 4 (three whole hours and the one in progress)", len(stats.BandwidthUsedChart))
	}
	var keys []string
	for k := range stats.BandwidthUsedChart {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if last := keys[len(keys)-1]; last != "2026-10-20T09:00:00Z" {
		t.Errorf("the last bucket is %s, want 2026-10-20T09:00:00Z", last)
	}
}

func TestDemoHourlyStatisticsAreDeterministicAndKeyedByTheSite(t *testing.T) {
	now := time.Date(2026, 10, 20, 9, 25, 30, 0, time.UTC)
	to := now.Truncate(time.Hour)
	from := to.Add(-48 * time.Hour)
	a := demoHourlyStatistics(demoCDNTestSite, from, to, now)
	b := demoHourlyStatistics(demoCDNTestSite, from, to, now)
	if !reflect.DeepEqual(a, b) {
		t.Error("two calls with the same arguments answered differently")
	}
	// The model is keyed from the site id's exact string, which is why the handler passes the stored id and never the
	// URL's spelling of it.
	other := demoHourlyStatistics(strings.ToUpper(demoCDNTestSite), from, to, now)
	if reflect.DeepEqual(a.BandwidthUsedChart, other.BandwidthUsedChart) {
		t.Error("another spelling of the id drew the same hours: the id is not what keys the model, and the test of the handler's id proves nothing")
	}
}

func TestPartialHourClampsToTheHour(t *testing.T) {
	s := model.CDNStats{Bandwidth: 1000, BandwidthCached: 900, Requests: 100, RequestsCached: 90, Err3xx: 10, Err4xx: 4, Err5xx: 2, OriginMs: 120}
	if got := partialHour(s, 3*time.Hour); got != s {
		t.Errorf("more than an hour elapsed = %+v, want the whole hour %+v", got, s)
	}
	if got := partialHour(s, -time.Minute); got != (model.CDNStats{OriginMs: 120}) {
		t.Errorf("a clock before the hour = %+v, want empty counts and the same average", got)
	}
	if got := partialHour(s, 30*time.Minute); got.Requests != 50 || got.RequestsCached != 45 || got.Bandwidth != 500 || got.OriginMs != 120 {
		t.Errorf("half an hour = %+v", got)
	}
}
