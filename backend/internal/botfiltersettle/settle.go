package botfiltersettle

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

const (
	// Quiet is how long a visit must go without an event before it is judged.
	Quiet = 30 * time.Minute
	// EarlyQuiet is how long a visit that one of the early rules filters (botfilter.CheckEarly) must go
	// without an event before it is held while still in progress: such a visit is hidden within minutes of
	// its last event, as the previous system's clickless-navigation rule held it (ruled 23-11-2026, "held
	// within minutes"), and counts again on the first pass that no longer finds it filtered.
	EarlyQuiet = 5 * time.Minute
	// Interval is the loop's period.
	Interval = 5 * time.Minute
	// dirtyBucket is pulse.ds_dirty's bucket width (15 minutes, as the event store and the holds
	// carrier write it).
	dirtyBucket = 15 * time.Minute
	// markerSkew keeps a marker ahead of a build that reads the rows in the same second, as the event
	// store and the holds carrier do.
	markerSkew = time.Second
	// overlap is read before the window so a visit that started before it is seen whole and left out
	// (a visit is judged only in the window its first event falls in).
	overlap  = 2 * time.Hour
	zeroUUID = "00000000-0000-0000-0000-000000000000"
)

// Settler runs passes against ClickHouse as the writer identity, which reads pulse.events,
// pulse.event_engagement and pulse.conviction_holds and writes pulse.conviction_holds and
// pulse.ds_dirty (the grants the holds carrier already has).
type Settler struct {
	ch chdriver.Conn
	// Skip returns the sites the rules must not touch: the demo site and every site whose owner
	// switched bot filtering off (sites.filter_bots = false).
	Skip func(context.Context) (map[string]bool, error)
	// Released returns the sessions an operator released on the given sites ("site|session"); the
	// loop leaves them alone for good. nil releases nothing.
	Released func(context.Context, []string) (map[string]bool, error)
	// Cities returns which of the given sites keep cities (collect_geo_data "full"): a visit with no city counts
	// as one only there (botfilter.Visit.NoCity). nil keeps none, so no visit is ever "no city".
	Cities func(context.Context, []string) (map[string]bool, error)
	// Status receives a report after every pass this replica runs, for the operator page. nil keeps
	// none.
	Status StatusStore
	now    func() time.Time
}

// New returns a Settler on ch. skip may be nil (no site is skipped); released may be nil (no session
// was released).
func New(ch chdriver.Conn, skip func(context.Context) (map[string]bool, error), released func(context.Context, []string) (map[string]bool, error)) *Settler {
	return &Settler{ch: ch, Skip: skip, Released: released, now: time.Now}
}

// Pass judges every visit whose first event is in the last `days` UTC days (today included) and,
// when apply is set, writes the difference. It works one UTC day at a time: a day is the unit
// repeated_fingerprint groups by, and one day's read stays far below the writer identity's
// per-query memory cap (measured 25-11-2026: two days 36 MiB, thirty days in one statement over
// the 95 MiB cap).
func (s *Settler) Pass(ctx context.Context, days int, apply bool) (Stats, error) {
	if days < 1 {
		days = 1
	}
	now := s.now().UTC()
	skip := map[string]bool{}
	if s.Skip != nil {
		var err error
		if skip, err = s.Skip(ctx); err != nil {
			return Stats{}, fmt.Errorf("botfiltersettle: sites to skip: %w", err)
		}
	}
	total := Stats{Filtered: map[botfilter.Rule]int{}}
	today := now.Truncate(24 * time.Hour)
	for d := days - 1; d >= 0; d-- {
		dayStart := today.AddDate(0, 0, -d)
		st, err := s.passDay(ctx, dayStart, now, skip, apply)
		if err != nil {
			return total, fmt.Errorf("botfiltersettle: day %s: %w", dayStart.Format("2006-01-02"), err)
		}
		total.Visits += st.Visits
		total.Waiting += st.Waiting
		total.Added += st.Added
		total.Released += st.Released
		total.Exempt += st.Exempt
		for r, n := range st.Filtered {
			total.Filtered[r] += n
		}
	}
	return total, nil
}

// passDay judges the visits whose first event falls on the UTC day starting at dayStart. It reads two
// hours either side of the day, so a visit that began just before midnight is seen whole and left to
// its own day, and a visit that runs past midnight is judged with its later pages.
func (s *Settler) passDay(ctx context.Context, dayStart, now time.Time, skip map[string]bool, apply bool) (Stats, error) {
	dayEnd := dayStart.Add(24 * time.Hour)
	readTo := dayEnd.Add(overlap)
	if readTo.After(now) {
		readTo = now
	}
	visits, err := s.readVisits(ctx, dayStart.Add(-overlap), readTo, skip)
	if err != nil {
		return Stats{}, err
	}
	kept := visits[:0]
	sites := map[string]bool{}
	for _, v := range visits {
		if v.First.Before(dayStart) || !v.First.Before(dayEnd) {
			continue
		}
		kept = append(kept, v)
		sites[v.SiteID] = true
	}
	if err := s.enrich(ctx, kept, sites); err != nil {
		return Stats{}, err
	}
	holds, err := s.readHolds(ctx, sites, dayStart.Add(-overlap), readTo)
	if err != nil {
		return Stats{}, err
	}
	writes, st := Plan(kept, holds, now.Add(-Quiet), now.Add(-EarlyQuiet))
	if !apply || len(writes) == 0 {
		return st, nil
	}
	if err := s.write(ctx, writes); err != nil {
		return st, err
	}
	for _, w := range writes {
		metrics.BotfilterHoldsWritten.WithLabelValues(ruleLabel(w.Rule)).Inc()
	}
	return st, nil
}

// enrich adds what Postgres knows about the visits judged on sites: an operator's releases, and which sites keep
// cities (botfilter.Visit.NoCity).
func (s *Settler) enrich(ctx context.Context, kept []VisitRow, sites map[string]bool) error {
	if len(sites) == 0 {
		return nil
	}
	ids := make([]string, 0, len(sites))
	for id := range sites {
		ids = append(ids, id)
	}
	// * A session an operator released counts for good: Plan never holds it and takes off any bot
	// * filter hold it finds on it (one a pass that raced the release wrote).
	if s.Released != nil {
		released, err := s.Released(ctx, ids)
		if err != nil {
			return fmt.Errorf("botfiltersettle: read releases: %w", err)
		}
		for i := range kept {
			kept[i].Released = released[kept[i].SiteID+"|"+kept[i].SessionID]
		}
	}
	// * "No city" is a fact only on a site that keeps cities: elsewhere every visit has none.
	if s.Cities != nil {
		keep, err := s.Cities(ctx, ids)
		if err != nil {
			return fmt.Errorf("botfiltersettle: read city settings: %w", err)
		}
		markNoCity(kept, keep)
	}
	return nil
}

func ruleLabel(r botfilter.Rule) string {
	if r == botfilter.None {
		return "released"
	}
	return string(r)
}

// Run passes every Interval until ctx ends, on one replica at a time (a lease on lock, nil = this
// replica alone). A failed pass is logged and counted; the next one recomputes everything.
func (s *Settler) Run(ctx context.Context, lock *distributed.Lock) {
	t := time.NewTicker(Interval)
	defer t.Stop()
	for {
		ran, err := lock.RunLeased(ctx, "botfilter-settle", Interval-30*time.Second, func(ctx context.Context) {
			start := time.Now()
			st, err := s.Pass(ctx, 2, true)
			s.report(ctx, start, st, err)
			if err != nil {
				metrics.BotfilterSettleRuns.WithLabelValues("error").Inc()
				slog.Error("botfilter settle pass failed", "error", err)
				return
			}
			metrics.BotfilterSettleRuns.WithLabelValues("ok").Inc()
			metrics.BotfilterSettleLastSuccess.SetToCurrentTime()
			slog.Info("botfilter settle pass", "visits", st.Visits, "waiting", st.Waiting, "added", st.Added,
				"released", st.Released, "exempt", st.Exempt, "took", time.Since(start).Round(time.Millisecond))
		})
		if err != nil {
			metrics.BotfilterSettleRuns.WithLabelValues("lock_error").Inc()
			slog.Warn("botfilter settle: lease unavailable", "error", err)
		} else if !ran {
			metrics.BotfilterSettleRuns.WithLabelValues("other_replica").Inc()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// report hands one pass's outcome to the status store. A failed save is logged and never fails the
// pass: the page then shows an older pass, and the stall alert reads the metric, not this.
func (s *Settler) report(ctx context.Context, start time.Time, st Stats, passErr error) {
	if s.Status == nil {
		return
	}
	r := PassReport{At: s.now().UTC(), OK: passErr == nil, Visits: st.Visits, Waiting: st.Waiting, Added: st.Added,
		Released: st.Released, Exempt: st.Exempt, TookMS: time.Since(start).Milliseconds()}
	if passErr != nil {
		r.Error = passErr.Error()
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.Status.Save(sctx, r); err != nil {
		slog.Warn("botfilter settle: pass report not saved", "error", err)
	}
}

// visitsSQL reads one row per visit with the facts the rules read. The event rows come from the
// shared engagement fragment (chevents.Source in Join mode, the measured sorted-merge join: since the
// ingest cut the time on page and the scroll live in pulse.event_engagement). Custom events carry no
// language or timezone, which any() skips because it ignores NULLs. The last three columns are for the one-page
// wait: whether the visit has a city, whether its browser lists several languages (human-signal bit 32 on a
// pageview or a report), and its arrival, the channel the dashboard files its first page under
// (database.ChannelCaseExprCH over the stored referrer and utm_medium).
var visitsSQL = `
SELECT toString(ev.site_id), ev.session_id, min(ev.timestamp), max(ev.timestamp),
       toInt64(countIf(ev.event_name = 'pageview')), toInt64(countIf(ev.event_name != 'pageview')),
       toFloat64(sum(ifNull(ev.engaged_duration, 0))), toInt64(max(ifNull(ev.scroll_depth, 0))),
       ifNull(any(ev.country), ''), ifNull(any(ev.browser), ''), ifNull(any(ev.os), ''),
       anyIf(ev.device_type, ev.device_type != ''), ifNull(any(ev.screen_resolution), ''),
       ifNull(any(ev.language), ''), ifNull(any(ev.timezone), ''),
       toUInt8(max(ifNull(ev.is_datacenter, false))),
       toUInt8(bitAnd(groupBitOr(ifNull(ev.human_signals, 0)), 1) != 0
            OR bitAnd(groupBitOr(ifNull(ev.` + chevents.EngagementInputColumn + `, 0)), 1) != 0),
       toUInt8(countIf(ev.` + chevents.EngagementInputColumn + ` IS NOT NULL) > 0),
       toUInt8(countIf(ifNull(ev.city, '') != '') > 0),
       toUInt8(bitAnd(groupBitOr(ifNull(ev.human_signals, 0)), 32) != 0
            OR bitAnd(groupBitOr(ifNull(ev.` + chevents.EngagementInputColumn + `, 0)), 32) != 0),
       argMinIf(` + database.ChannelCaseExprCH("ev.referrer", "ev.utm_medium") + `, ev.timestamp, ev.event_name = 'pageview')
FROM ` + chevents.Source(chevents.Join, "ev", chevents.Scope{
	// * Rule 8 reads the engagement reports' input bits (tracker 1.11.0): a page left by a full page
	// * load reports its input there and nowhere else.
	EngagementInput: true,
	// * The skipped sites (the demo site above all, with its synthetic traffic) are left out on both
	// * sides of the join, not after it: measured 25-11-2026, the demo site is most of a day's rows.
	Sites: "NOT has({skip:Array(UUID)}, site_id)",
	Time:  chevents.HalfOpen("{from:DateTime64(6, 'UTC')}", "{to:DateTime64(6, 'UTC')}"),
}) + `
WHERE ev._deleted = 0
GROUP BY ev.site_id, ev.session_id`

func (s *Settler) readVisits(ctx context.Context, from, to time.Time, skip map[string]bool) ([]VisitRow, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	ids := make([]string, 0, len(skip))
	for id := range skip {
		ids = append(ids, id)
	}
	rows, err := s.ch.Query(ctx, visitsSQL, clickhouse.Named("from", from), clickhouse.Named("to", to), clickhouse.Named("skip", ids))
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: read visits: %w", err)
	}
	defer rows.Close()
	var out []VisitRow
	for rows.Next() {
		var (
			v                                                   VisitRow
			pvs, evs, scroll                                    int64
			eng                                                 float64
			cc, br, os, dev, screen, lang, tz, channel          string
			dc, inputSeen, inputReported, hasCity, severalLangs uint8
		)
		if err := rows.Scan(&v.SiteID, &v.SessionID, &v.First, &v.Last, &pvs, &evs, &eng, &scroll,
			&cc, &br, &os, &dev, &screen, &lang, &tz, &dc, &inputSeen, &inputReported, &hasCity, &severalLangs, &channel); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan visit: %w", err)
		}
		if skip[v.SiteID] {
			continue
		}
		w, h := viewport(screen)
		v.Visit = botfilter.Visit{
			Device: botfilter.Device{Browser: br, OS: os, Type: dev, ViewportW: w, ViewportH: h,
				Language: lang, Timezone: tz, Country: cc},
			Start: v.First.UTC(), Pageviews: int(pvs), Events: int(evs), EngagedSeconds: eng,
			MaxScroll: int(scroll), Datacenter: dc == 1,
			InputSeen: inputSeen == 1, InputReported: inputReported == 1,
			SeveralLanguages: severalLangs == 1, Channel: channel,
		}
		v.HasCity = hasCity == 1
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Settler) readHolds(ctx context.Context, sites map[string]bool, from, to time.Time) ([]Hold, error) {
	if len(sites) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(sites))
	for id := range sites {
		ids = append(ids, id)
	}
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	// * A hold's first_at is its session's first event, so every hold of a visit in the window has
	// * first_at inside the read window.
	rows, err := s.ch.Query(ctx, `
		SELECT toString(site_id), session_id, toString(verdict_id)
		FROM pulse.conviction_holds FINAL
		WHERE _deleted = 0 AND has({sites:Array(String)}, toString(site_id))
		  AND first_at >= {from:DateTime64(6, 'UTC')} AND first_at < {to:DateTime64(6, 'UTC')}`,
		clickhouse.Named("sites", ids), clickhouse.Named("from", from), clickhouse.Named("to", to))
	if err != nil {
		return nil, fmt.Errorf("botfiltersettle: read holds: %w", err)
	}
	defer rows.Close()
	var out []Hold
	for rows.Next() {
		var h Hold
		if err := rows.Scan(&h.SiteID, &h.SessionID, &h.VerdictID); err != nil {
			return nil, fmt.Errorf("botfiltersettle: scan hold: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// write inserts the holds and tombstones at one version (this pass's clock, in Unix nanoseconds:
// above every WAL position the previous carrier used, so these rows win), then the per-day state's
// dirty markers for every 15-minute bucket of every changed visit, AFTER the rows are acknowledged.
func (s *Settler) write(ctx context.Context, writes []Write) error {
	now := s.now().UTC()
	version := uint64(now.UnixNano())
	wctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	batch, err := s.ch.PrepareBatch(wctx, "INSERT INTO pulse.conviction_holds (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)")
	if err != nil {
		return fmt.Errorf("botfiltersettle: prepare holds: %w", err)
	}
	for _, w := range writes {
		verdict, heldSince, deleted := w.Rule.VerdictID(), now, uint8(0)
		switch {
		case w.Verdict != "":
			verdict = w.Verdict
		case w.Rule == botfilter.None:
			verdict, heldSince, deleted = zeroUUID, time.Unix(0, 0).UTC(), 1
		}
		if err := batch.Append(w.SiteID, w.SessionID, verdict, w.First.UTC(), w.Last.UTC(), heldSince, version, deleted); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("botfiltersettle: append hold: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("botfiltersettle: write holds: %w", err)
	}

	type mark struct {
		site   string
		bucket time.Time
	}
	seen := map[mark]bool{}
	var marks []mark
	for _, w := range writes {
		for b := w.First.UTC().Truncate(dirtyBucket); !b.After(w.Last.UTC().Truncate(dirtyBucket)); b = b.Add(dirtyBucket) {
			m := mark{w.SiteID, b}
			if !seen[m] {
				seen[m] = true
				marks = append(marks, m)
			}
		}
	}
	sort.Slice(marks, func(i, j int) bool {
		if marks[i].site != marks[j].site {
			return marks[i].site < marks[j].site
		}
		return marks[i].bucket.Before(marks[j].bucket)
	})
	lsn := uint64(s.now().Add(markerSkew).UnixNano())
	mctx, mcancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer mcancel()
	mb, err := s.ch.PrepareBatch(mctx, "INSERT INTO pulse.ds_dirty (site_id, bucket, lsn)")
	if err != nil {
		return fmt.Errorf("botfiltersettle: prepare dirty markers: %w", err)
	}
	for _, m := range marks {
		if err := mb.Append(m.site, m.bucket, lsn); err != nil {
			_ = mb.Abort()
			return fmt.Errorf("botfiltersettle: append dirty marker: %w", err)
		}
	}
	if err := mb.Send(); err != nil {
		return fmt.Errorf("botfiltersettle: write dirty markers: %w", err)
	}
	return nil
}

// markNoCity sets Visit.NoCity on every visit with no city on a site that keeps cities (keep), and clears it
// everywhere else: on a site that keeps none, every visit has no city and that says nothing about it.
func markNoCity(visits []VisitRow, keep map[string]bool) {
	for i := range visits {
		visits[i].Visit.NoCity = keep[visits[i].SiteID] && !visits[i].HasCity
	}
}

func viewport(s string) (int, int) {
	var w, h int
	if _, err := fmt.Sscanf(s, "%dx%d", &w, &h); err != nil {
		return 0, 0
	}
	return w, h
}
