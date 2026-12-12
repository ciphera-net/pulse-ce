//go:build !community

package api

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"time"

	"github.com/ciphera/pulse-backend/internal/bunny"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/demosite/model"
)

// The demo site's CDN responder (PUL-34 E7).
//
// The demo site (Halden Cycles) has no pull zone, and the key its bunny_connections row holds opens nothing. The two
// CDN endpoints that fetch from Bunny at request time, /bunny/regions and /bunny/live, therefore answer it from the
// generator's model instead: the same pure function the generator sums into the demo's stored bunny_data rows
// (model.CDNHour, model.POPShares), so what these endpoints say and what the stored days say agree by construction.
//
// Only the upstream is replaced. Each handler decides the demo branch from the site verifySiteOwnership returned
// (site.IsDemo, true on /sites/:id for the demo's own team and on /public/sites/:id for visitors) and then hands this
// file what Bunny's answer would have been; the windows, the age cap, the in_progress split, the empty-chart guard,
// the totals and the caches stay the handlers'.

// bunnyDailyReader is the one read the demo's regions need: the stored daily rows. *database.Client has it.
type bunnyDailyReader interface {
	GetBunnyDailyStats(ctx context.Context, siteID string, startDate, endDate time.Time) ([]database.BunnyDailyRow, error)
}

// demoRegionChunks is what Bunny's /statistics would answer for each window of a regions request (one distribution of
// bandwidth per edge, the way GeoTrafficDistribution is a range aggregate), for the demo site: the bandwidth its
// bunny_data rows store for the window's days, divided among the edges by the model's shares. One read of the stored
// rows covers every window.
//
// A window with no stored bandwidth (no rows, a day not generated yet, a window that lies in the future) is an empty
// distribution, never a distribution of zeros: no region is invented for traffic that was not served.
func demoRegionChunks(ctx context.Context, store bunnyDailyReader, siteID string, windows []regionWindow) ([]map[string]int64, error) {
	chunks := make([]map[string]int64, len(windows))
	if len(windows) == 0 {
		return chunks, nil
	}
	type span struct{ from, to time.Time }
	spans := make([]span, len(windows))
	for i, w := range windows {
		from, err := time.Parse("2006-01-02", w.from)
		if err != nil {
			return nil, fmt.Errorf("demo regions: window start %q: %w", w.from, err)
		}
		to, err := time.Parse("2006-01-02", w.to)
		if err != nil {
			return nil, fmt.Errorf("demo regions: window end %q: %w", w.to, err)
		}
		spans[i] = span{from, to}
	}
	first, last := spans[0].from, spans[0].to
	for _, sp := range spans[1:] {
		if sp.from.Before(first) {
			first = sp.from
		}
		if sp.to.After(last) {
			last = sp.to
		}
	}
	rows, err := store.GetBunnyDailyStats(ctx, siteID, first, last)
	if err != nil {
		return nil, fmt.Errorf("demo regions: read the stored days: %w", err)
	}
	days := make([]time.Time, len(rows))
	for i, r := range rows {
		d, err := time.Parse("2006-01-02", r.Date)
		if err != nil {
			return nil, fmt.Errorf("demo regions: stored day %q: %w", r.Date, err)
		}
		days[i] = d
	}
	shares := model.POPShares()
	for i, sp := range spans {
		var bytes int64
		for j, r := range rows {
			if !days[j].Before(sp.from) && !days[j].After(sp.to) {
				bytes += r.BandwidthUsed
			}
		}
		chunks[i] = popSplit(bytes, shares)
	}
	return chunks, nil
}

// popSplit divides bytes among the edges in proportion to their shares, as a map of Bunny's edge labels. Each edge gets
// the whole bytes of its share, and the few bytes the wholes leave over (fewer than one per edge) go to the edges with
// the largest remainders, so the parts add up to bytes exactly: the regions card's total is the stored bandwidth, not
// the stored bandwidth give or take rounding. The arithmetic is integer (shares as parts per million, a 128-bit
// product), so the split is the same on every processor. Shares need not sum to one: they are taken as proportions.
// An edge whose part is zero is left out. No bytes, or no shares, is an empty map.
func popSplit(bytes int64, shares []model.POPShare) map[string]int64 {
	out := map[string]int64{}
	if bytes <= 0 {
		return out
	}
	const perMillion = 1_000_000
	weights := make([]uint64, len(shares))
	var total uint64
	for i, s := range shares {
		if s.Share > 0 {
			weights[i] = uint64(math.Round(s.Share * perMillion))
		}
		total += weights[i]
	}
	if total == 0 {
		return out
	}
	parts := make([]int64, len(shares))
	rems := make([]uint64, len(shares))
	var given int64
	for i, w := range weights {
		// bytes * w fits 128 bits, and w <= total keeps the quotient <= bytes, so Div64 cannot overflow.
		hi, lo := bits.Mul64(uint64(bytes), w)
		q, r := bits.Div64(hi, lo, total)
		parts[i], rems[i] = int64(q), r
		given += parts[i]
	}
	// The remainders add up to total * (bytes - given), each is below total, so there are at least (bytes - given) edges
	// with a remainder above zero: the ones that get a byte below always have one.
	order := make([]int, len(shares))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return rems[order[a]] > rems[order[b]] })
	for k := int64(0); k < bytes-given; k++ {
		parts[order[k]]++
	}
	for i, s := range shares {
		if parts[i] > 0 {
			out[s.Label] += parts[i]
		}
	}
	return out
}

// demoHourlyStatistics is what Bunny's hourly /statistics would answer for the demo's pull zone over [from, to] (both
// bounds inclusive, UTC hours), as the live handler reads it (bunny.FlattenHourlyStats): one bucket per hour in every
// chart, keyed by RFC 3339. Every hour is the model's hour for the site. The hour still in progress at now is partial:
// its counts are the model's full hour scaled by the share of the hour that has passed, as a real bucket fills while
// the hour runs; the origin's average is not scaled, being an average. An hour that has not started is not there: the
// future is never plotted (Bunny zero-fills it and the handler drops it; the demo never makes it).
//
// The pulled-requests chart is always present, because it is what decides which requests were served from the cache
// (served minus pulled); without it the handler falls back to the rate chart. The origin time of an hour with no pulls
// is zero, which the handler reads as absent.
//
// siteID must be the site row's id, in its stored spelling: the model's draws are keyed from the exact string.
func demoHourlyStatistics(siteID string, from, to, now time.Time) *bunny.StatisticsResponse {
	stats := &bunny.StatisticsResponse{
		BandwidthUsedChart:      map[string]int64{},
		BandwidthCachedChart:    map[string]int64{},
		RequestsServedChart:     map[string]int64{},
		CacheHitRateChart:       map[string]float64{},
		PullRequestsPulledChart: map[string]int64{},
		Error3xxChart:           map[string]int64{},
		Error4xxChart:           map[string]int64{},
		Error5xxChart:           map[string]int64{},
		OriginResponseTimeChart: map[string]float64{},
	}
	now = now.UTC()
	hourInProgress := now.Truncate(time.Hour)
	var cached int64
	for h := from.UTC().Truncate(time.Hour); !h.After(to) && !h.After(now); h = h.Add(time.Hour) {
		s := model.CDNHour(siteID, h)
		if h.Equal(hourInProgress) {
			s = partialHour(s, now.Sub(h))
		}
		key := h.Format(time.RFC3339)
		stats.BandwidthUsedChart[key] = s.Bandwidth
		stats.BandwidthCachedChart[key] = s.BandwidthCached
		stats.RequestsServedChart[key] = s.Requests
		stats.PullRequestsPulledChart[key] = s.Requests - s.RequestsCached
		stats.Error3xxChart[key] = s.Err3xx
		stats.Error4xxChart[key] = s.Err4xx
		stats.Error5xxChart[key] = s.Err5xx
		stats.OriginResponseTimeChart[key] = s.OriginMs
		if s.Requests > 0 {
			stats.CacheHitRateChart[key] = float64(s.RequestsCached) / float64(s.Requests) * 100
		}
		stats.TotalBandwidthUsed += s.Bandwidth
		stats.TotalRequestsServed += s.Requests
		cached += s.RequestsCached
	}
	if stats.TotalRequestsServed > 0 {
		stats.CacheHitRate = float64(cached) / float64(stats.TotalRequestsServed) * 100
	}
	stats.GeoTrafficDistribution = popSplit(stats.TotalBandwidthUsed, model.POPShares())
	return stats
}

// partialHour is the first elapsed of an hour that is still running: every count grows with the time that has passed
// (rounded, so a cached count never passes its total), the origin's average does not.
func partialHour(s model.CDNStats, elapsed time.Duration) model.CDNStats {
	f := math.Min(1, math.Max(0, elapsed.Seconds()/3600))
	scale := func(v int64) int64 { return int64(math.Round(float64(v) * f)) }
	return model.CDNStats{
		Bandwidth: scale(s.Bandwidth), BandwidthCached: scale(s.BandwidthCached),
		Requests: scale(s.Requests), RequestsCached: scale(s.RequestsCached),
		Err3xx: scale(s.Err3xx), Err4xx: scale(s.Err4xx), Err5xx: scale(s.Err5xx),
		OriginMs: s.OriginMs,
	}
}
