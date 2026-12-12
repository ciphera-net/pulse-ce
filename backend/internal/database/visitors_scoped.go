package database

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// ─── The Visitors page in beta: the server side (20-11-2026) ────────────────────────────────────────────────────
//
// visitors_scoped_ch_sql.go has the statements and the design note. This file decides which read answers, groups each
// row's day into visits, and assembles the strip. Every read here is ClickHouse's: the page is new, it ships behind a
// beta flag, and production's analytics have no Postgres events table since 12-10-2026, so there is no Postgres leaf
// to keep in step. A missing arm is a visible error, never an empty answer.

// VisitorDayStepCap is the most steps one listed identity's day carries for the page's marks (the marks draw at most
// twelve pages; a page's card lists that page's events). The identity's own-event count is over every step.
const VisitorDayStepCap = 200

// VisitorScopedQuery is one scoped read: a range, the dashboard's filter, a quick tab, and the site's named events.
type VisitorScopedQuery struct {
	SiteID, Timezone string
	Start, End       time.Time
	Filters          PageFilters
	Only             VisitorOnly
	// Named is the site's named events (GetGoalsBySiteID's event names), which Converted and the Converted tab count.
	Named []string
}

// VisitorSummary is the strip's figures for one range. Seconds is nil when no visit in it has a measured time.
// Converted is nil when the site has named no event: the page then shows how to name one, never a 0 %.
type VisitorSummary struct {
	Visitors  int      `json:"visitors"`
	Pageviews int      `json:"pageviews"`
	Visits    int      `json:"visits"`
	Seconds   *float64 `json:"seconds"`
	Converted *int     `json:"converted"`
}

// VisitCampaign is a visit's campaign tags: its first pageview's, nil each when the visit carried none.
type VisitCampaign struct {
	Source   *string `json:"utm_source"`
	Medium   *string `json:"utm_medium"`
	Campaign *string `json:"utm_campaign"`
}

// VisitorDayVisit is one visit of a listed identity's day: its steps in the trail's order and shape.
type VisitorDayVisit struct {
	Steps []VisitEvent `json:"steps"`
}

// VisitorDay is a listed identity's day: its visits in order and its count of the site's own events in range.
type VisitorDay struct {
	OwnEvents int
	Visits    []VisitorDayVisit
}

// VisitorScopedArms is the ClickHouse side of this file (installed at boot, SetVisitorScopedArms).
type VisitorScopedArms struct {
	// Guard runs before every raw read here: it waits for the CDC watermark (a range may hold the open day) and,
	// beside it, refuses a range whose row versions, read `reads` times, exceed the dashboard's scan budget
	// (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS): an error wrapping chdash.ErrTooManyRows, which the API answers with the
	// dashboard's 422. A failed count fails the read: never an unguarded one.
	Guard func(ctx context.Context, siteID string, start, end time.Time, reads int) error
	// Page and Total answer a scoped list (VisitorScopedPageCHSQL, VisitorScopedTotalCHSQL).
	Page  func(ctx context.Context, q VisitorScopedQuery, sortCol, order string, limit, offset int) ([]VisitorListRow, error)
	Total func(ctx context.Context, q VisitorScopedQuery) (int, error)
	// ScopedSummary answers the strip over a range with a filter (VisitorScopedSummaryCHSQL).
	ScopedSummary func(ctx context.Context, q VisitorScopedQuery) (VisitorSummary, error)
	// StateSummary answers the strip's pages, visits, seconds and Converted over an unscoped plan
	// (VisitorStateSummaryCHSQL); the visitors are VisitorStateArms.Total's. It waits for the watermark itself when the
	// plan has a raw part, as every per-day-state read does, and needs no Guard: its raw part is the open day and any
	// day state cannot serve.
	StateSummary func(ctx context.Context, siteID, timezone string, plan VisitorStatePlan, named []string) (VisitorSummary, error)
	// Days answers the listed identities' days (VisitorDaysByKeysCHSQL).
	Days func(ctx context.Context, siteID string, keys []string, start, end time.Time, perKey int) ([]VisitorDayRow, error)
	// Campaigns answers one identity's visits' campaign tags, by visit key (`{session_id}:{visit_no}`).
	Campaigns func(ctx context.Context, siteID, key string, start, end time.Time) (map[string]VisitCampaign, error)
}

// Reads is how many full reads of the range a scoped statement makes, for the Guard: the statement itself, plus the
// dimension filter's session scope (a subquery over the range), plus one per event condition (each a subquery over
// the range, as the dashboard counts them: chFilteredOverRangeScanGuard).
func (q VisitorScopedQuery) Reads() int {
	n := 1 + len(q.Filters.Events)
	if len(q.Filters.Dimensions) > 0 {
		n++
	}
	return n
}

var (
	visitorScopedArmsMu sync.RWMutex
	visitorScopedArms   *VisitorScopedArms
)

// SetVisitorScopedArms installs the arms (cmd/server at boot). nil uninstalls.
func SetVisitorScopedArms(a *VisitorScopedArms) {
	visitorScopedArmsMu.Lock()
	visitorScopedArms = a
	visitorScopedArmsMu.Unlock()
}

func currentVisitorScopedArms() (*VisitorScopedArms, error) {
	visitorScopedArmsMu.RLock()
	defer visitorScopedArmsMu.RUnlock()
	if visitorScopedArms == nil {
		return nil, errVisitorScopedUnconfigured
	}
	return visitorScopedArms, nil
}

var errVisitorScopedUnconfigured = errors.New("visitors: no ClickHouse arm installed for the scoped reads")

// Scoped reports whether a list request needs the scoped read: the dashboard's filter, a quick tab, or a sort by the
// site's own events. Every other request keeps the per-day-state roster.
func (p VisitorListParams) Scoped() bool {
	return len(p.Filters.Dimensions) > 0 || len(p.Filters.Events) > 0 || p.Only != "" || p.Sort == "own_events"
}

// listVisitorsScoped is ListVisitors for a scoped request: the total and the page, two statements in flight at most
// (listVisitorsState's own bound against the one replica).
func (c *Client) listVisitorsScoped(ctx context.Context, p VisitorListParams) ([]VisitorListRow, int, error) {
	arms, err := currentVisitorScopedArms()
	if err != nil {
		return nil, 0, err
	}
	sortCol, ok := VisitorScopedSortColumns[p.Sort]
	if !ok {
		return nil, 0, fmt.Errorf("list visitors (scoped): unknown sort %q", p.Sort)
	}
	order := "DESC"
	if p.Order == "asc" || p.Order == "ASC" {
		order = "ASC"
	}
	q := VisitorScopedQuery{SiteID: p.SiteID, Timezone: p.Timezone, Start: p.Start, End: p.End,
		Filters: p.Filters, Only: p.Only, Named: p.Named}
	if err := arms.Guard(ctx, q.SiteID, q.Start, q.End, q.Reads()); err != nil {
		return nil, 0, fmt.Errorf("list visitors (scoped): %w", err)
	}
	var (
		total int
		rows  []VisitorListRow
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		n, err := arms.Total(gctx, q)
		if err != nil {
			return fmt.Errorf("list visitors (scoped): total: %w", err)
		}
		total = n
		return nil
	})
	g.Go(func() error {
		r, err := arms.Page(gctx, q, sortCol, order, p.PageSize, (p.Page-1)*p.PageSize)
		if err != nil {
			return fmt.Errorf("list visitors (scoped): page: %w", err)
		}
		rows = r
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// VisitorDays returns each key's day for the page's marks, with the identity's own-event count. A key with no step in
// range is absent from the map. [start, end] is the listed rows' own span (VisitorDaySpan): every step of a listed
// identity lies inside it, so the read never scans the rest of the page's range.
func (c *Client) VisitorDays(ctx context.Context, siteID string, keys []string, start, end time.Time) (map[string]VisitorDay, error) {
	if len(keys) == 0 {
		return map[string]VisitorDay{}, nil
	}
	arms, err := currentVisitorScopedArms()
	if err != nil {
		return nil, err
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	if err := arms.Guard(ctx, siteID, start, end, 1); err != nil {
		return nil, fmt.Errorf("visitor days: %w", err)
	}
	rows, err := arms.Days(ctx, siteID, keys, start, end, VisitorDayStepCap)
	if err != nil {
		return nil, fmt.Errorf("visitor days: %w", err)
	}
	return groupVisitorDays(rows), nil
}

// groupVisitorDays folds VisitorDaysByKeysCHSQL's rows (in each key's trail order) into visits: one visit per
// (session, visit number), in the order the rows first name them.
func groupVisitorDays(rows []VisitorDayRow) map[string]VisitorDay {
	type visitID struct {
		session string
		no      int
	}
	out := map[string]VisitorDay{}
	index := map[string]map[visitID]int{}
	for _, r := range rows {
		day := out[r.Key]
		day.OwnEvents = r.OwnEvents
		if index[r.Key] == nil {
			index[r.Key] = map[visitID]int{}
		}
		id := visitID{r.SessionID, r.VisitNo}
		i, ok := index[r.Key][id]
		if !ok {
			i = len(day.Visits)
			index[r.Key][id] = i
			day.Visits = append(day.Visits, VisitorDayVisit{})
		}
		day.Visits[i].Steps = append(day.Visits[i].Steps, visitEventsFromCH([]VisitEventCHRow{r.Step})...)
		out[r.Key] = day
	}
	return out
}

// VisitorSummary returns the strip's figures for one range. A request with the dashboard's filter is answered by the
// scoped raw statement; one without, by per-day state plus the raw part (the exact visitor total, then the sums and
// Converted). named is the site's named events; with none, Converted is nil.
func (c *Client) VisitorSummary(ctx context.Context, q VisitorScopedQuery) (VisitorSummary, error) {
	arms, err := currentVisitorScopedArms()
	if err != nil {
		return VisitorSummary{}, err
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	var out VisitorSummary
	if len(q.Filters.Dimensions) > 0 || len(q.Filters.Events) > 0 {
		if err := arms.Guard(ctx, q.SiteID, q.Start, q.End, q.Reads()); err != nil {
			return VisitorSummary{}, fmt.Errorf("visitor summary (scoped): %w", err)
		}
		out, err = arms.ScopedSummary(ctx, q)
		if err != nil {
			return VisitorSummary{}, fmt.Errorf("visitor summary (scoped): %w", err)
		}
	} else {
		state, serr := currentVisitorStateArms()
		if serr != nil {
			return VisitorSummary{}, serr
		}
		plan, perr := visitorStatePlanFor(ctx, state, q.SiteID, q.Timezone, q.Start, q.End, time.Now())
		if perr != nil {
			return VisitorSummary{}, fmt.Errorf("visitor summary: %w", perr)
		}
		var visitors int
		g, gctx := errgroup.WithContext(ctx)
		g.Go(func() error {
			n, err := state.Total(gctx, q.SiteID, q.Timezone, plan)
			visitors = n
			return err
		})
		g.Go(func() error {
			s, err := arms.StateSummary(gctx, q.SiteID, q.Timezone, plan, q.Named)
			out = s
			return err
		})
		if err := g.Wait(); err != nil {
			return VisitorSummary{}, fmt.Errorf("visitor summary (state): %w", err)
		}
		out.Visitors = visitors
	}
	if len(q.Named) == 0 {
		out.Converted = nil
	}
	return out, nil
}

// VisitCampaigns returns one identity's visits' campaign tags by visit key. A visit without tags is absent.
func (c *Client) VisitCampaigns(ctx context.Context, siteID, key string, start, end time.Time) (map[string]VisitCampaign, error) {
	arms, err := currentVisitorScopedArms()
	if err != nil {
		return nil, err
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	if err := arms.Guard(ctx, siteID, start, end, 1); err != nil {
		return nil, fmt.Errorf("visit campaigns: %w", err)
	}
	got, err := arms.Campaigns(ctx, siteID, key, start, end)
	if err != nil {
		return nil, fmt.Errorf("visit campaigns: %w", err)
	}
	return got, nil
}

// NamedEventNames is the site's named events' stored names, sorted: what Converted counts.
func (c *Client) NamedEventNames(ctx context.Context, siteID string) ([]string, error) {
	goals, err := c.GetGoalsBySiteID(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("named events: %w", err)
	}
	names := make([]string, 0, len(goals))
	for _, g := range goals {
		if g != nil && g.EventName != "" {
			names = append(names, g.EventName)
		}
	}
	sort.Strings(names)
	return names, nil
}

// VisitorDaySpan is the instants the listed rows cover: the earliest first_seen to the latest last_seen. Every step of
// a listed identity in the list's population lies inside it (first_seen and last_seen are its first and last step),
// and since 27-10-2026 an identity is one site-day, so a page sorted by recency spans hours, not the whole range.
// ok is false for no rows.
func VisitorDaySpan(rows []VisitorListRow) (start, end time.Time, ok bool) {
	for i, r := range rows {
		if i == 0 || r.FirstSeen.Before(start) {
			start = r.FirstSeen
		}
		if i == 0 || r.LastSeen.After(end) {
			end = r.LastSeen
		}
	}
	return start, end, len(rows) > 0
}
