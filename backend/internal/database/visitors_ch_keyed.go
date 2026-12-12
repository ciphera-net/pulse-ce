package database

import (
	"fmt"
	"sort"
	"time"
)

// ─── Visitor explorer: the per-visit reducers (PULSE-306 part 2; per-day state since PUL-17) ────
//
// Per-day state answers the profile, the visit list, the attributes and the recency pages from
// VISIT rows (ds_visit for served days, VisitorRawVisitsByKeysCHSQL for the raw part) and reduces
// them in Go. These reducers are the Go twins of the Postgres statements' final aggregates
// (visitors.go: getVisitorProfilePG, listVisitorVisitsPG, visitorAttributesQuery;
// visitor_recency.go: aggregateVisitorsByKeysPG), tie-breaks included, so the two engines return
// the same answer for the same visits. They were written for the ClickHouse keyed arms that read
// closed days from visit_rollup (retired with that table, 09/10-10-2026).

type vkeyMonthKey struct{ vkey, vmonth string }

// visitorAggAcc accumulates one (vkey, vmonth) row per identity the way aggregateVisitorsByKeysPG's
// GROUP BY does — MIN first_seen, MAX last_seen, sums of visits, pageviews and events.
type visitorAggAcc map[vkeyMonthKey]*VisitorListRow

func (acc visitorAggAcc) add(k vkeyMonthKey, first, last time.Time, visits, pageviews, events int) {
	r, ok := acc[k]
	if !ok {
		acc[k] = &VisitorListRow{VisitorKey: k.vkey, Month: k.vmonth, FirstSeen: first, LastSeen: last,
			Visits: visits, Pageviews: pageviews, Events: events}
		return
	}
	if first.Before(r.FirstSeen) {
		r.FirstSeen = first
	}
	if last.After(r.LastSeen) {
		r.LastSeen = last
	}
	r.Visits += visits
	r.Pageviews += pageviews
	r.Events += events
}

// byKey keys the accumulated rows by vkey: a vkey seen in two months keeps the later month's row,
// the row aggregateVisitorsByKeysPG's ORDER BY reads last (the only shape that produces it is a key
// active on both sides of a month boundary — a site whose identity window is 7 or 30 days, not the
// calendar month).
func (acc visitorAggAcc) byKey() map[string]VisitorListRow {
	out := map[string]VisitorListRow{}
	for _, r := range acc {
		if prev, ok := out[r.VisitorKey]; ok && prev.Month > r.Month {
			continue
		}
		out[r.VisitorKey] = *r
	}
	return out
}

// attrVisit is one visit as the attribute reduce needs it: its span, first touch and dimensions.
type attrVisit struct {
	session         string
	visitNo         int
	started, ended  time.Time
	entry, referrer *string
	attrs           VisitorAttrs
}

func attrVisitFromLive(x VisitorLiveVisit) attrVisit {
	return attrVisit{
		session: x.SessionID, visitNo: x.VisitNo, started: x.StartedAt, ended: x.EndedAt,
		entry: x.EntryPath, referrer: x.Referrer,
		attrs: VisitorAttrs{Country: x.Country, Region: x.Region, City: x.City, DeviceType: x.DeviceType,
			Browser: x.Browser, OS: x.OS, Language: x.Language, ScreenResolution: x.ScreenResolution,
			Timezone: x.Timezone},
	}
}

// reduceVisitorAttributes is visitorAttributesQuery's `latest` / `first_touch` DISTINCT ON in Go,
// over every visit of every key: the dimensions of the visit with the largest ended_at, and the
// entry path/referrer of the earliest visit that has one. Equal instants between two of one key's
// visits are broken by session_id then visit_no, as the statement's ORDER BY breaks them.
func reduceVisitorAttributes(byKey map[string][]attrVisit) map[string]VisitorAttrs {
	tieAfter := func(a, b attrVisit) bool { // a orders after b on equal instants
		if a.session != b.session {
			return a.session > b.session
		}
		return a.visitNo > b.visitNo
	}
	out := map[string]VisitorAttrs{}
	for key, vs := range byKey {
		latest := vs[0]
		var first *attrVisit
		for i := range vs {
			v := vs[i]
			if v.ended.After(latest.ended) || (v.ended.Equal(latest.ended) && tieAfter(v, latest)) {
				latest = v
			}
			if v.entry != nil && (first == nil || v.started.Before(first.started) || (v.started.Equal(first.started) && tieAfter(*first, v))) {
				first = &vs[i]
			}
		}
		a := latest.attrs
		if first != nil {
			a.EntryPath, a.Referrer = first.entry, first.referrer
		}
		out[key] = a
	}
	return out
}

// profileVisit is one visit as the profile reduce needs it.
type profileVisit struct {
	started, ended    time.Time
	pageviews, events int
	duration          *float64
	signal            bool
}

func profileVisitFromLive(x VisitorLiveVisit) profileVisit {
	return profileVisit{x.StartedAt, x.EndedAt, x.Pageviews, x.Events, x.Duration, x.HasDurationSignal}
}

// reduceVisitorProfile is GetVisitorProfile's final aggregate over the visits grouped by vkey: the
// key's own group, else the smallest vkey's (a visitor_id-matched session can carry a different
// vkey — two visitor ids in one session), nil when there is none; getVisitorProfilePG's ORDER BY.
func reduceVisitorProfile(key, timezone string, byKey map[string][]profileVisit) *VisitorProfile {
	if len(byKey) == 0 {
		return nil
	}
	pick := key
	if _, ok := byKey[key]; !ok {
		pick = ""
		for k := range byKey {
			if pick == "" || k < pick {
				pick = k
			}
		}
	}
	loc := loadSiteLocationOrUTC(timezone)
	p := &VisitorProfile{VisitorKey: pick}
	var durSum float64
	var durN int
	for i, v := range byKey[pick] {
		if i == 0 || v.started.Before(p.FirstSeen) {
			p.FirstSeen = v.started
		}
		if i == 0 || v.ended.After(p.LastSeen) {
			p.LastSeen = v.ended
		}
		p.Pageviews += v.pageviews
		p.Events += v.events
		p.Visits++
		if v.signal && v.duration != nil {
			durSum += *v.duration
			durN++
		}
	}
	p.Month = p.LastSeen.In(loc).Format("2006-01")
	if durN > 0 {
		avg := durSum / float64(durN)
		p.AvgVisitSeconds = &avg
	}
	return p
}

// visitRowFromLive is one visit as ListVisitorVisits returns it — listVisitorVisitsPG's own
// `CASE WHEN has_duration_signal THEN duration ELSE NULL END`.
func visitRowFromLive(x VisitorLiveVisit) VisitRow {
	v := VisitRow{VisitKey: fmt.Sprintf("%s:%d", x.SessionID, x.VisitNo), StartedAt: x.StartedAt, EndedAt: x.EndedAt,
		Pageviews: x.Pageviews, Events: x.Events, EntryPath: x.EntryPath, ExitPath: x.ExitPath, Referrer: x.Referrer}
	if x.HasDurationSignal {
		v.DurationSeconds = x.Duration
	}
	return v
}

// pageVisitRows is listVisitorVisitsPG's DESC-then-ASC page over every visit of the key: newest
// first to choose the page, oldest first within it, and the pre-LIMIT total — 0 for an empty page,
// as the statement reads `total` from its page rows.
func pageVisitRows(all []VisitRow, page, pageSize int) ([]VisitRow, int) {
	sort.Slice(all, func(i, j int) bool {
		if !all[i].StartedAt.Equal(all[j].StartedAt) {
			return all[i].StartedAt.After(all[j].StartedAt)
		}
		return all[i].VisitKey < all[j].VisitKey
	})
	total := len(all)
	offset := (page - 1) * pageSize
	if offset > total {
		offset = total
	}
	end := offset + pageSize
	if end > total {
		end = total
	}
	out := append([]VisitRow{}, all[offset:end]...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	if len(out) == 0 {
		// The statement reads `total` from its page rows; an empty page reports 0.
		return out, 0
	}
	return out, total
}
