package database

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── The Visitors surface on per-day state (CH_READ_VISITORS) ─────────────────────────────────
//
// Design, measurements and rollout: an internal note
//
// Under CHVisitorsSurface each of the four reads (ListVisitors, GetVisitorProfile,
// ListVisitorVisits, VisitorAttributes) is answered by ClickHouse alone:
//
//   - CLOSED site-local days come from ds_visit / ds_visitor_set (internal/analytics/daystate's
//     visit_sql.go), pinned to ds_meta's current generation: the per-day state builder writes a
//     closed day's visits with database.VisitRollupDaySelectCH, the SELECT the retired visits
//     rollup writer read before it upserted visit_rollup, so the rows are what that table held.
//   - Everything else — the open day, a floor-clamped partial first day, and any closed day state
//     cannot serve (never built, built while it was open, a timezone or DefHash change not yet
//     rebuilt) — is read RAW from pulse.events over N ranges (VisitorRaw*CHSQL). An unservable day
//     costs a raw read, never a wrong or missing answer, and never a Postgres one.
//
// The merges are shared with the Postgres statements' own final aggregates so there is one
// definition each: visitorAggAcc (count rows per identity, the later month for a key seen in two),
// reduceVisitorProfile, reduceVisitorAttributes, pageVisitRows, and walkRecencySegments for the
// two sorts whose extremum is decidable one segment at a time.
//
// 🔑 THE PAGER TOTAL STAYS EXACT: uniqExactMerge over each served day's stored (vkey, vmonth) set
// plus uniqExactState over the raw part's per-session identities — the same population
// countDistinctVisitorsPG counts, with no estimate anywhere (an HLL here would change what the
// pager promises; the dashboard_daily visitors_hll precedent is a headline number, not a pager).
//
// A dirty day (a conviction or a late engagement beacon after its build) is served from its
// current generation until the builder rebuilds it (within daystatebuilder.SettlingDebounce): the
// stored day is a complete answer, minutes behind a retroactive correction — the contract the
// retired Postgres confirmed-day gate gave visit_rollup.
//
// History: until 09/10-10-2026 these reads had their own surface, visitors_state
// (CH_READ_VISITORS_STATE), beside a legacy path that read visit_rollup / visitor_month_presence /
// visitor_presence_days for closed days. With the legacy path and its tables retired, per-day state
// is the only ClickHouse answer and routes under the surface the handler already tags; Postgres
// answers only what the engine does not serve (visitors.go's *PG leaves).

// VisitorStateDay is one closed site-local day's verdict from per-day state: whether ds_visit can
// serve it and, if so, at which generation (pinned once per request, like the dashboard's
// daystatePin, so every statement of one request reads the same build).
type VisitorStateDay struct {
	Day        time.Time
	Servable   bool
	Generation uint64
}

// VisitorStatePlan is one request split between state and raw. Days/Generations are the servable
// closed days (ISO dates) and their pinned generations, element for element. Raw is every other
// part of the request as inclusive instant ranges, ascending and disjoint.
type VisitorStatePlan struct {
	Days        []string
	Generations []uint64
	Raw         []VisitorLiveRange
	// dayStarts[i] is Days[i]'s site-local midnight, the instant the recency walk orders it by.
	dayStarts []time.Time
}

// VisitorStateArms is the ClickHouse side (installed at boot, SetVisitorStateArms; chdash cannot
// be imported here).
type VisitorStateArms struct {
	// PinDays reads ds_meta for the given closed days (site-local midnights).
	PinDays func(ctx context.Context, siteID, timezone string, days []time.Time) ([]VisitorStateDay, error)
	// Total is the exact number of distinct (vkey, vmonth) over the plan.
	Total func(ctx context.Context, siteID, timezone string, plan VisitorStatePlan) (int, error)
	// Page is the count-sorted page over the plan: ORDER BY sortCol order, vkey, vmonth; LIMIT/OFFSET.
	Page func(ctx context.Context, siteID, timezone string, plan VisitorStatePlan, sortCol, order string, limit, offset int) ([]VisitorListRow, error)
	// StateRecency is one walk segment over served days: per vkey, MAX(ended_at) DESC (desc) or
	// MIN(started_at) ASC, ties vkey ASC, at most limit.
	StateRecency func(ctx context.Context, siteID string, days []string, gens []uint64, desc bool, limit int) ([]VisitorRecencyCandidate, error)
	// RawRecency is one walk segment over one raw range (VisitorLiveRecencyCHSQL).
	RawRecency func(ctx context.Context, siteID string, r VisitorLiveRange, desc bool, limit int) ([]VisitorRecencyCandidate, error)
	// VisitsByKeys is every visit of the keys over the plan: served days' ds_visit rows whose vkey
	// is in keys, plus the raw part's visits of the sessions matching them (session_id or
	// visitor_id in keys, as every keyed live statement matches).
	VisitsByKeys func(ctx context.Context, siteID, timezone string, plan VisitorStatePlan, keys []string) ([]VisitorLiveVisit, error)
}

var (
	visitorStateArmsMu sync.RWMutex
	visitorStateArms   *VisitorStateArms
)

// SetVisitorStateArms installs the per-day-state arms (cmd/server at boot). nil uninstalls.
func SetVisitorStateArms(a *VisitorStateArms) {
	visitorStateArmsMu.Lock()
	visitorStateArms = a
	visitorStateArmsMu.Unlock()
}

func currentVisitorStateArms() (*VisitorStateArms, error) {
	visitorStateArmsMu.RLock()
	defer visitorStateArmsMu.RUnlock()
	if visitorStateArms == nil {
		return nil, errVisitorStateUnconfigured
	}
	return visitorStateArms, nil
}

var errVisitorStateUnconfigured = errors.New("visitors: no per-day state arm installed")

// visitorStatePlanFor pins the request's closed days and splits it. The closed/live split is
// visitRollupArms' calendar split; PinDays' verdict decides which closed days are served from state.
func visitorStatePlanFor(ctx context.Context, arms *VisitorStateArms, siteID, timezone string, start, end, now time.Time) (VisitorStatePlan, error) {
	loc := loadSiteLocationOrUTC(timezone)
	closedFrom, closedTo, live := visitRollupArms(start, end, loc, now)
	var days []time.Time
	for d := closedFrom; d.Before(closedTo); d = d.AddDate(0, 0, 1) {
		days = append(days, d)
	}
	var verdicts []VisitorStateDay
	if len(days) > 0 {
		var err error
		if verdicts, err = arms.PinDays(ctx, siteID, timezone, days); err != nil {
			return VisitorStatePlan{}, fmt.Errorf("pin days: %w", err)
		}
	}
	plan := buildVisitorStatePlan(days, verdicts, live)
	metrics.VisitorStateClosedDays.WithLabelValues("state").Add(float64(len(plan.Days)))
	metrics.VisitorStateClosedDays.WithLabelValues("raw").Add(float64(len(days) - len(plan.Days)))
	return plan, nil
}

// buildVisitorStatePlan is the pure split: each closed day (site-local midnights, ascending) goes
// to state when its verdict says servable, else to raw as [its midnight, next midnight - 1µs]; the
// two live ranges join raw unless empty; adjacent or touching raw ranges are merged so the raw
// statement carries as few OR'd ranges as the request allows. A day without a verdict is raw.
func buildVisitorStatePlan(days []time.Time, verdicts []VisitorStateDay, live [2]visitRange) VisitorStatePlan {
	byDay := make(map[string]VisitorStateDay, len(verdicts))
	for _, v := range verdicts {
		byDay[v.Day.Format("2006-01-02")] = v
	}
	plan := VisitorStatePlan{Days: []string{}, Generations: []uint64{}}
	var raw []VisitorLiveRange
	for _, d := range days {
		key := d.Format("2006-01-02")
		if v, ok := byDay[key]; ok && v.Servable {
			plan.Days = append(plan.Days, key)
			plan.Generations = append(plan.Generations, v.Generation)
			plan.dayStarts = append(plan.dayStarts, d)
			continue
		}
		raw = append(raw, VisitorLiveRange{From: d, To: d.AddDate(0, 0, 1).Add(-time.Microsecond)})
	}
	for _, r := range live {
		if !r.empty() {
			raw = append(raw, r.live())
		}
	}
	sort.Slice(raw, func(i, j int) bool { return raw[i].From.Before(raw[j].From) })
	for _, r := range raw {
		if n := len(plan.Raw); n > 0 && !r.From.After(plan.Raw[n-1].To.Add(time.Microsecond)) {
			if r.To.After(plan.Raw[n-1].To) {
				plan.Raw[n-1].To = r.To
			}
			continue
		}
		plan.Raw = append(plan.Raw, r)
	}
	return plan
}

// listVisitorsState is ListVisitors on per-day state: the exact total, then the page — the two
// recency sorts by walkRecencySegments over time-ordered segments (as listVisitorsRecencyPG), every
// other sort by one statement (as listVisitorsPG's count-sorted statement).
func (c *Client) listVisitorsState(ctx context.Context, p VisitorListParams, sortCol, order string) ([]VisitorListRow, int, error) {
	arms, err := currentVisitorStateArms()
	if err != nil {
		return nil, 0, err
	}
	plan, err := visitorStatePlanFor(ctx, arms, p.SiteID, p.Timezone, p.Start, p.End, time.Now())
	if err != nil {
		return nil, 0, fmt.Errorf("list visitors (state): %w", err)
	}
	// The total and the page are independent once the plan is pinned: two statements in flight per
	// request at most, the bound the dashboard's own day-state merges keep against the one replica
	// (chdash's daystateMergeConcurrency), and one round trip off a request that otherwise runs
	// every statement in sequence inside its 8 s budget.
	var total int
	var rows []VisitorListRow
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		n, err := arms.Total(gctx, p.SiteID, p.Timezone, plan)
		if err != nil {
			return fmt.Errorf("list visitors (state): total: %w", err)
		}
		total = n
		return nil
	})
	g.Go(func() error {
		offset := (p.Page - 1) * p.PageSize
		desc := order == "DESC"
		if (p.Sort == "last_seen" && desc) || (p.Sort == "first_seen" && !desc) {
			r, err := c.listVisitorsStateRecency(gctx, arms, p, plan, desc, offset)
			rows = r
			return err
		}
		r, err := arms.Page(gctx, p.SiteID, p.Timezone, plan, sortCol, order, p.PageSize, offset)
		if err != nil {
			return fmt.Errorf("list visitors (state): page: %w", err)
		}
		rows = r
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// listVisitorsStateRecency is listVisitorsRecencyPG on per-day state. Segments are the plan's
// served days and raw ranges in time order (newest first for last_seen desc), each one entirely
// newer or older than the next — walkRecencySegments' invariant. Consecutive served days are
// grouped into segments of 1, 2, 4, 8 … days, so a range the first day already fills costs one
// statement while a sparse 30-day range costs five rather than thirty.
func (c *Client) listVisitorsStateRecency(ctx context.Context, arms *VisitorStateArms, p VisitorListParams, plan VisitorStatePlan, desc bool, offset int) ([]VisitorListRow, error) {
	need := offset + p.PageSize
	candidates, err := walkRecencySegments(ctx, visitorStateSegments(arms, p.SiteID, plan, desc), need)
	if err != nil {
		return nil, fmt.Errorf("list visitors (state recency): walk: %w", err)
	}
	if offset >= len(candidates) {
		return []VisitorListRow{}, nil
	}
	page := candidates[offset:]
	keys := make([]string, len(page))
	for i, cand := range page {
		keys[i] = cand.vkey
	}
	visits, err := arms.VisitsByKeys(ctx, p.SiteID, p.Timezone, plan, keys)
	if err != nil {
		return nil, fmt.Errorf("list visitors (state recency): visits: %w", err)
	}
	acc := visitorAggAcc{}
	for _, v := range visits {
		acc.add(vkeyMonthKey{v.Key, v.Month}, v.StartedAt, v.EndedAt, 1, v.Pageviews, v.Events)
	}
	byKey := acc.byKey()
	out := make([]VisitorListRow, 0, len(page))
	for _, cand := range page {
		if row, ok := byKey[cand.vkey]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// visitorStateSegments orders the plan into walk segments: served days and raw ranges by time
// (ascending for first_seen asc, descending for last_seen desc), consecutive served days grouped
// into runs of doubling length.
func visitorStateSegments(arms *VisitorStateArms, siteID string, plan VisitorStatePlan, desc bool) []recencySegment {
	type unit struct {
		at  time.Time
		day int // index into plan.Days, or -1
		raw VisitorLiveRange
	}
	// Every unit is a disjoint interval (a served day is a whole site-local day; a raw range never
	// overlaps one), so ordering by first instant orders them by last instant too.
	units := make([]unit, 0, len(plan.Days)+len(plan.Raw))
	for i := range plan.Days {
		units = append(units, unit{at: plan.dayStarts[i], day: i})
	}
	for _, r := range plan.Raw {
		units = append(units, unit{at: r.From, day: -1, raw: r})
	}
	sort.SliceStable(units, func(i, j int) bool {
		if desc {
			return units[i].at.After(units[j].at)
		}
		return units[i].at.Before(units[j].at)
	})

	var segs []recencySegment
	var run []int
	runLen := 1
	flush := func() {
		if len(run) == 0 {
			return
		}
		days := make([]string, len(run))
		gens := make([]uint64, len(run))
		for i, idx := range run {
			days[i], gens[i] = plan.Days[idx], plan.Generations[idx]
		}
		segs = append(segs, recencySegment{fetch: func(ctx context.Context, limit int) ([]recencyCandidate, error) {
			got, err := arms.StateRecency(ctx, siteID, days, gens, desc, limit)
			if err != nil {
				return nil, err
			}
			return recencyFromCH(got), nil
		}})
		run = nil
		runLen *= 2
	}
	for _, u := range units {
		if u.day < 0 {
			flush()
			r := u.raw
			segs = append(segs, recencySegment{fetch: func(ctx context.Context, limit int) ([]recencyCandidate, error) {
				got, err := arms.RawRecency(ctx, siteID, r, desc, limit)
				if err != nil {
					return nil, err
				}
				return recencyFromCH(got), nil
			}})
			continue
		}
		run = append(run, u.day)
		if len(run) >= runLen {
			flush()
		}
	}
	flush()
	return segs
}

func recencyFromCH(got []VisitorRecencyCandidate) []recencyCandidate {
	out := make([]recencyCandidate, len(got))
	for i, k := range got {
		out[i] = recencyCandidate{vkey: k.Key, extremum: k.Extremum}
	}
	return out
}

// visitorProfileState is GetVisitorProfile on per-day state: the key's visits (served days by
// vkey, the raw part by session or visitor id) through reduceVisitorProfile.
func (c *Client) visitorProfileState(ctx context.Context, siteID, timezone, key string, start, end time.Time) (*VisitorProfile, error) {
	arms, err := currentVisitorStateArms()
	if err != nil {
		return nil, err
	}
	plan, err := visitorStatePlanFor(ctx, arms, siteID, timezone, start, end, time.Now())
	if err != nil {
		return nil, fmt.Errorf("visitor profile (state): %w", err)
	}
	visits, err := arms.VisitsByKeys(ctx, siteID, timezone, plan, []string{key})
	if err != nil {
		return nil, fmt.Errorf("visitor profile (state): %w", err)
	}
	byKey := map[string][]profileVisit{}
	for _, v := range visits {
		byKey[v.Key] = append(byKey[v.Key], profileVisitFromLive(v))
	}
	return reduceVisitorProfile(key, timezone, byKey), nil
}

// listVisitorVisitsState is ListVisitorVisits on per-day state, through pageVisitRows.
func (c *Client) listVisitorVisitsState(ctx context.Context, siteID, timezone, key string, start, end time.Time, page, pageSize int) ([]VisitRow, int, error) {
	arms, err := currentVisitorStateArms()
	if err != nil {
		return nil, 0, err
	}
	plan, err := visitorStatePlanFor(ctx, arms, siteID, timezone, start, end, time.Now())
	if err != nil {
		return nil, 0, fmt.Errorf("visitor visits (state): %w", err)
	}
	visits, err := arms.VisitsByKeys(ctx, siteID, timezone, plan, []string{key})
	if err != nil {
		return nil, 0, fmt.Errorf("visitor visits (state): %w", err)
	}
	all := make([]VisitRow, 0, len(visits))
	for _, v := range visits {
		all = append(all, visitRowFromLive(v))
	}
	rows, total := pageVisitRows(all, page, pageSize)
	return rows, total, nil
}

// visitorAttributesState is VisitorAttributes on per-day state, through reduceVisitorAttributes.
func (c *Client) visitorAttributesState(ctx context.Context, siteID, timezone string, start, end time.Time, keys []string) (map[string]VisitorAttrs, error) {
	arms, err := currentVisitorStateArms()
	if err != nil {
		return nil, err
	}
	plan, err := visitorStatePlanFor(ctx, arms, siteID, timezone, start, end, time.Now())
	if err != nil {
		return nil, fmt.Errorf("visitor attributes (state): %w", err)
	}
	visits, err := arms.VisitsByKeys(ctx, siteID, timezone, plan, keys)
	if err != nil {
		return nil, fmt.Errorf("visitor attributes (state): %w", err)
	}
	byKey := map[string][]attrVisit{}
	for _, v := range visits {
		byKey[v.Key] = append(byKey[v.Key], attrVisitFromLive(v))
	}
	return reduceVisitorAttributes(byKey), nil
}
