package chjourneys

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
)

// ─── Reading one site's days back, as the writer identity (tests and diagnosis) ─────────────────
//
// The readers a request is waiting on are chdash's (read_sql.go). These read the store's own state
// — every current pointer of a site, or one day's live rows — for the store's tests and for an
// operator looking at one site.

// DayPointer is a (site, day)'s current journey_days row.
type DayPointer struct {
	Generation uint64
	Version    uint64
	Deleted    bool
}

// DayPointers returns the site's current pointer per day ("YYYY-MM-DD"), tombstones included.
func (s *Store) DayPointers(ctx context.Context, siteID string) (map[string]DayPointer, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.conn.Query(ctx, `
		SELECT toString(day), generation, version, deleted FROM journey_days FINAL WHERE site_id = {site_id:UUID}`,
		clickhouse.Named("site_id", siteID))
	if err != nil {
		return nil, fmt.Errorf("chjourneys: day pointers: %w", err)
	}
	defer rows.Close()
	out := map[string]DayPointer{}
	for rows.Next() {
		var (
			d       string
			p       DayPointer
			deleted uint8
		)
		if err := rows.Scan(&d, &p.Generation, &p.Version, &deleted); err != nil {
			return nil, fmt.Errorf("chjourneys: day pointers: scan: %w", err)
		}
		p.Deleted = deleted == 1
		out[d] = p
	}
	return out, rows.Err()
}

// ReadDay reads a (site, day)'s LIVE rows back (the generation its current pointer names), for
// tests and diagnosis. A day with no live pointer reads as no rows.
func (s *Store) ReadDay(ctx context.Context, siteID string, day time.Time) (DayRows, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	day = calendarDay(day)
	out := DayRows{SiteID: siteID, Day: day}
	if err := s.ensureSchema(ctx); err != nil {
		return out, err
	}
	// * The readers' own pointer rule (PinnedDaysSQL): FINAL, then deleted = 0.
	var gens []uint64
	prow, err := s.conn.Query(ctx, `
		SELECT generation FROM journey_days FINAL WHERE site_id = {site_id:UUID} AND day = {day:Date} AND deleted = 0`,
		clickhouse.Named("site_id", siteID), clickhouse.Named("day", day.Format(dayLayout)))
	if err != nil {
		return out, fmt.Errorf("chjourneys: read day: pointer: %w", err)
	}
	for prow.Next() {
		var g uint64
		if err := prow.Scan(&g); err != nil {
			prow.Close()
			return out, fmt.Errorf("chjourneys: read day: pointer: scan: %w", err)
		}
		gens = append(gens, g)
	}
	if err := prow.Err(); err != nil {
		prow.Close()
		return out, fmt.Errorf("chjourneys: read day: pointer: %w", err)
	}
	prow.Close()
	if len(gens) != 1 {
		return out, nil
	}
	gen := gens[0]
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("day", day.Format(dayLayout)), clickhouse.Named("gen", gen)}
	frows, err := s.conn.Query(ctx, `
		SELECT session_id, page_sequence, entry_path, exit_path, pageviews, duration_seconds, referrer, country, device_type
		  FROM journey_flows WHERE site_id = {site_id:UUID} AND flow_date = {day:Date} AND generation = {gen:UInt64}
		 ORDER BY session_id`, args...)
	if err != nil {
		return out, fmt.Errorf("chjourneys: read day: flows: %w", err)
	}
	for frows.Next() {
		var (
			f         FlowRow
			pageviews uint32
		)
		if err := frows.Scan(&f.SessionID, &f.PageSequence, &f.EntryPath, &f.ExitPath, &pageviews, &f.DurationSeconds, &f.Referrer, &f.Country, &f.DeviceType); err != nil {
			frows.Close()
			return out, fmt.Errorf("chjourneys: read day: flows: scan: %w", err)
		}
		f.Pageviews = int(pageviews)
		out.Flows = append(out.Flows, f)
	}
	if err := frows.Err(); err != nil {
		frows.Close()
		return out, fmt.Errorf("chjourneys: read day: flows: %w", err)
	}
	frows.Close()
	trows, err := s.conn.Query(ctx, `
		SELECT from_path, to_path, step_index, session_count
		  FROM journey_transitions WHERE site_id = {site_id:UUID} AND transition_date = {day:Date} AND generation = {gen:UInt64}`, args...)
	if err != nil {
		return out, fmt.Errorf("chjourneys: read day: transitions: %w", err)
	}
	defer trows.Close()
	for trows.Next() {
		var (
			t     TransitionRow
			step  uint8
			count uint32
		)
		if err := trows.Scan(&t.FromPath, &t.ToPath, &step, &count); err != nil {
			return out, fmt.Errorf("chjourneys: read day: transitions: scan: %w", err)
		}
		t.StepIndex, t.SessionCount = int(step), int(count)
		out.Transitions = append(out.Transitions, t)
	}
	if err := trows.Err(); err != nil {
		return out, fmt.Errorf("chjourneys: read day: transitions: %w", err)
	}
	sortTransitions(out.Transitions)
	return out, nil
}

func sortTransitions(ts []TransitionRow) {
	sort.Slice(ts, func(i, j int) bool {
		a, b := ts[i], ts[j]
		if a.StepIndex != b.StepIndex {
			return a.StepIndex < b.StepIndex
		}
		if a.FromPath != b.FromPath {
			return a.FromPath < b.FromPath
		}
		return a.ToPath < b.ToPath
	})
}
