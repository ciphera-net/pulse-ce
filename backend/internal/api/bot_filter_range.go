package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
)

// GET /sites/:id/bot-filter/range: the Bots widget on the site dashboard (Cerberus v2 ask 15, a beta behind
// features.BotsWidget; design and rulings an internal note). What the bot filter kept
// out of one site's numbers over the dashboard's own range, in the one unit the widget counts in, page views:
//
//   - page views turned away as they arrived (site_ingest_drops, kept 90 days, so a range that starts earlier says
//     from when they are counted: turned_away_since);
//   - the visits filtered once they were over (pulse.conviction_holds, by the visit's first event) and their page
//     views.
//
// By reason (the bot filter's rules, a published contract, then the manual holds, then the previous filter's work as
// "earlier"), by site-local day (or hour, on a one-day range), and the same totals for the range before. It is served
// to the site's team and, on the public share surface, to share links and the demo, which draw the team's layout
// (ruling W19; decision of 01-12-2026: shown wherever it is placed). Either way it answers only while the site's team
// has the beta; closed, it answers as a path nothing is mounted on.

// BotFilterRangeCounts is the Postgres half (database.Client).
type BotFilterRangeCounts interface {
	BotFilterTurnedAwayDays(ctx context.Context, siteID, tz string, start, end time.Time, hourly bool) ([]database.BotFilterTurnedAwayDay, error)
	BotFilterEarlierPageviewDays(ctx context.Context, siteID, tz string, start, end time.Time, hourly bool) (map[string]int64, error)
}

// BotFilterRangeHolds is the ClickHouse half (chdash.Client).
type BotFilterRangeHolds interface {
	BotFilterHeldDays(ctx context.Context, siteID, tz string, ruleVerdicts []string, start, end time.Time, hourly bool) ([]database.BotFilterHeldBucket, error)
}

// BotFilterRangeTotals is what was kept out over a span, in its three counts.
type BotFilterRangeTotals struct {
	// PageViews were turned away as they arrived: never stored, part of no visit.
	PageViews int64 `json:"page_views"`
	// Visits were filtered once they were over.
	Visits int64 `json:"visits"`
	// VisitPageViews are the page views of those visits.
	VisitPageViews int64 `json:"visit_page_views"`
}

// BotFilterRangeRule is one reason: a rule of the bot filter, "manual" or "earlier".
type BotFilterRangeRule struct {
	Rule string `json:"rule"`
	BotFilterRangeTotals
}

// BotFilterRangeBucket is one site-local day (YYYY-MM-DD) or, on a one-day range, hour (YYYY-MM-DDTHH).
type BotFilterRangeBucket struct {
	Date string `json:"date"`
	BotFilterRangeTotals
}

// BotFilterRange is the answer.
type BotFilterRange struct {
	// Start and End are the range's first and last site-local days.
	Start string `json:"start"`
	End   string `json:"end"`
	BotFilterRangeTotals
	Rules []BotFilterRangeRule `json:"rules"`
	// Interval is "day", or "hour" on a member's one-day range (the share surface is day-granular); Days holds one
	// bucket of it for every step of the range, a step with nothing kept out included.
	Interval string                 `json:"interval"`
	Days     []BotFilterRangeBucket `json:"days"`
	// Previous is the same totals over the range just before, as long as this one. Null for period=all, and when the
	// range before starts before the turned-away page views are kept: it would lack them, and the change would read
	// as a rise that never happened.
	Previous *BotFilterRangeTotals `json:"previous"`
	// TurnedAwaySince is the first site-local day the turned-away page views are counted on, set only when the range
	// starts before it (they are kept 90 days).
	TurnedAwaySince *string `json:"turned_away_since"`
}

// BotFilterRangeHandler answers GET /sites/:id/bot-filter/range for the site's team and, mounted on the public share
// surface, for share links and the demo. holds is nil when ClickHouse is not configured: the answer is then 503,
// never a widget with the filtered visits left out. dropRetention is how long the turned-away page views are kept.
func BotFilterRangeHandler(sites SiteAccessStore, window DataWindowReader, counts BotFilterRangeCounts, holds BotFilterRangeHolds, flags features.Flags, dropRetention time.Duration, now func() time.Time) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		// A member's request is judged for its own person and team before anything about the site is read, as
		// RequireFeature does, so a closed beta does not announce itself.
		public := IsPublicSurface(c)
		if !public && (flags == nil || !flags.Enabled(features.BotsWidget, requestSubject(c))) {
			respondAsUnmounted(c)
			return
		}
		// The team's route is for the site's team only (verifySiteOwnership, never the is_public fall-through, which would
		// let anyone signed in read another team's public site); the share surface's gate has already admitted its site.
		var site *database.Site
		if public {
			site = publicShareSite(c, siteID)
		} else {
			site = verifySiteOwnership(c, sites, siteID)
		}
		if site == nil {
			return
		}
		// A share link and the demo have no person: the beta is the site's team's.
		if public && (flags == nil || site.OrganizationID == nil || !flags.Enabled(features.BotsWidget, features.Subject{OrganizationID: *site.OrganizationID})) {
			respondAsUnmounted(c)
			return
		}
		if holds == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "The bot filter's counts are not available right now"})
			return
		}
		start, end, period, ok := resolvePublicScopedRange(c, window, site)
		if !ok {
			return
		}
		// The share surface is day-granular, as every public-scoped read is: an hour holding one filtered visit would
		// say when it came. A member's one-day range is read by the hour.
		out, err := botFilterRange(c.Request.Context(), site, counts, holds, start, end, period != PeriodAll, !public, dropRetention, now())
		if err != nil {
			slog.Error("failed to read what the bot filter kept out over a range", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load what the bot filter kept out"})
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// botFilterRangeBuckets lists the site-local buckets of [start, end): every day, or, when byHour is set and the range
// is one day long, every hour. A DST day has 23 or 25 hours, and each is listed once by its wall-clock name.
func botFilterRangeBuckets(start, end time.Time, loc *time.Location, byHour bool) (keys []string, hourly bool) {
	s := start.In(loc)
	first := time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, loc)
	last := end.Add(-time.Nanosecond).In(loc)
	hourly = byHour && first.Year() == last.Year() && first.YearDay() == last.YearDay()
	keys = []string{}
	if hourly {
		seen := map[string]bool{}
		for t := first; t.Before(end) && t.In(loc).YearDay() == first.YearDay(); t = t.Add(time.Hour) {
			k := t.In(loc).Format("2006-01-02T15")
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		return keys, true
	}
	for d := first; !d.After(last); d = d.AddDate(0, 0, 1) {
		keys = append(keys, d.Format("2006-01-02"))
	}
	return keys, false
}

// botFilterRangeVerdicts is every verdict id that keeps its own row: the rules', then the manual holds'. Every other
// hold is the previous filter's.
func botFilterRangeVerdicts() (ids []string, rowOf map[string]string) {
	rowOf = map[string]string{}
	for _, r := range botfilter.Rules {
		ids = append(ids, r.VerdictID())
		rowOf[r.VerdictID()] = string(r)
	}
	ids = append(ids, botfilter.ManualVerdictID())
	rowOf[botfilter.ManualVerdictID()] = botFilterManual
	return ids, rowOf
}

type botFilterRangeTally struct {
	rules map[string]*BotFilterRangeTotals
	days  map[string]*BotFilterRangeTotals
	total BotFilterRangeTotals
}

func (t *botFilterRangeTally) add(row, bucket string, pv, visits, visitPV int64) {
	for _, into := range []*BotFilterRangeTotals{t.rules[row], t.days[bucket], &t.total} {
		if into == nil {
			continue
		}
		into.PageViews += pv
		into.Visits += visits
		into.VisitPageViews += visitPV
	}
}

// botFilterRangeRead tallies one span: its reasons, its buckets and its totals.
func botFilterRangeRead(ctx context.Context, siteID, tz string, counts BotFilterRangeCounts, holds BotFilterRangeHolds, start, end time.Time, keys []string, hourly bool) (*botFilterRangeTally, error) {
	verdicts, rowOf := botFilterRangeVerdicts()
	t := &botFilterRangeTally{rules: map[string]*BotFilterRangeTotals{}, days: map[string]*BotFilterRangeTotals{}}
	for _, r := range botfilter.Rules {
		t.rules[string(r)] = &BotFilterRangeTotals{}
	}
	t.rules[botFilterManual] = &BotFilterRangeTotals{}
	t.rules[botFilterEarlier] = &BotFilterRangeTotals{}
	for _, k := range keys {
		t.days[k] = &BotFilterRangeTotals{}
	}

	turned, err := counts.BotFilterTurnedAwayDays(ctx, siteID, tz, start, end, hourly)
	if err != nil {
		return nil, err
	}
	for _, d := range turned {
		r := botfilter.Rule(strings.TrimPrefix(d.Reason, "bot_"))
		if !r.Valid() || !r.AtArrival() {
			// A bot_ reason this binary has no request rule for is a newer deploy's rule: left out, and said so.
			slog.Warn("bot filter range: a drop reason this binary has no request rule for", "reason", d.Reason, "siteID", siteID)
			continue
		}
		t.add(string(r), d.Bucket, d.PageViews, 0, 0)
	}
	earlier, err := counts.BotFilterEarlierPageviewDays(ctx, siteID, tz, start, end, hourly)
	if err != nil {
		return nil, err
	}
	for bucket, n := range earlier {
		t.add(botFilterEarlier, bucket, n, 0, 0)
	}
	held, err := holds.BotFilterHeldDays(ctx, siteID, tz, verdicts, start, end, hourly)
	if err != nil {
		return nil, err
	}
	for _, h := range held {
		row, ok := rowOf[h.Verdict]
		if !ok {
			row = botFilterEarlier
		}
		t.add(row, h.Bucket, 0, h.Visits, h.PageViews)
	}
	return t, nil
}

func botFilterRange(ctx context.Context, site *database.Site, counts BotFilterRangeCounts, holds BotFilterRangeHolds, start, end time.Time, previous, byHour bool, dropRetention time.Duration, now time.Time) (*BotFilterRange, error) {
	tz := site.Timezone
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, err
	}
	keys, hourly := botFilterRangeBuckets(start, end, loc, byHour)
	cur, err := botFilterRangeRead(ctx, site.ID, tz, counts, holds, start, end, keys, hourly)
	if err != nil {
		return nil, err
	}
	last := end.Add(-time.Nanosecond).In(loc)
	out := &BotFilterRange{
		Start:                start.In(loc).Format("2006-01-02"),
		End:                  last.Format("2006-01-02"),
		BotFilterRangeTotals: cur.total,
		Interval:             "day",
		Days:                 make([]BotFilterRangeBucket, 0, len(keys)),
	}
	if hourly {
		out.Interval = "hour"
	}
	for _, r := range botfilter.Rules {
		out.Rules = append(out.Rules, BotFilterRangeRule{Rule: string(r), BotFilterRangeTotals: *cur.rules[string(r)]})
	}
	out.Rules = append(out.Rules,
		BotFilterRangeRule{Rule: botFilterManual, BotFilterRangeTotals: *cur.rules[botFilterManual]},
		BotFilterRangeRule{Rule: botFilterEarlier, BotFilterRangeTotals: *cur.rules[botFilterEarlier]})
	for _, k := range keys {
		out.Days = append(out.Days, BotFilterRangeBucket{Date: k, BotFilterRangeTotals: *cur.days[k]})
	}
	// The turned-away page views are kept dropRetention; a range that starts before says from when they count.
	var keptDay time.Time
	if dropRetention > 0 {
		kept := now.Add(-dropRetention).In(loc)
		keptDay = time.Date(kept.Year(), kept.Month(), kept.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
		if start.Before(keptDay) {
			s := keptDay.Format("2006-01-02")
			out.TurnedAwaySince = &s
		}
	}
	// The range before is compared only when it is counted as this one is: one that starts before the kept days would
	// lack its turned-away page views (most of what is kept out), and "Last 90 days" would show a rise that never was.
	if previous {
		prevStart := botFilterPreviousStart(start, end, loc)
		if keptDay.IsZero() || !prevStart.Before(keptDay) {
			prev, err := botFilterRangeRead(ctx, site.ID, tz, counts, holds, prevStart, start, nil, false)
			if err != nil {
				return nil, err
			}
			totals := prev.total
			out.Previous = &totals
		}
	}
	return out, nil
}

// botFilterPreviousStart is where the range just before [start, end) starts. A range of whole site-local days (it
// starts at a local midnight) steps back the same number of calendar days, so a DST change in between moves nothing;
// a rolling window (24h, 1h) steps back its own length.
func botFilterPreviousStart(start, end time.Time, loc *time.Location) time.Time {
	s := start.In(loc)
	if s.Hour() == 0 && s.Minute() == 0 && s.Second() == 0 && s.Nanosecond() == 0 {
		days := int(end.Sub(start).Hours()/24 + 0.5)
		if days < 1 {
			days = 1
		}
		return s.AddDate(0, 0, -days)
	}
	return start.Add(-end.Sub(start))
}
