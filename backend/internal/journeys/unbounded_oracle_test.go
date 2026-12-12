package journeys

// The unbounded oracle the Journeys read tests compare against
// (an internal note §12.9 "keep an unbounded oracle", §12.10,
// §13).
//
// It derives every answer from the fixtures' OWN sessions — the SessionFlowRecords the test wrote
// to the store (flowFixture), or those the producer computes from the fixture's events after its
// last rebuild (journeysFixture, producedSessions) — never from a store and never through a reader
// under test. Until the retirement of the Postgres Journeys tables it read session_flows /
// path_transitions; both are gone (migration 235), and the ClickHouse store is what the tests
// check, so the sessions themselves are the only independent source left.
//
// Which sessions a request covers is decided by Postgres, with the same predicate the deleted
// Postgres readers used: the range's calendar dates (a time.Time sent as text in its own location
// and cast to DATE), `entry_path = $n`, and database.BuildFilterClause over referrer / country /
// device_type — on a recordset built from the sessions, not on a table. Everything after that
// (hops, columns, entry points, the bounded flow) is plain Go. It shares no code with the
// ClickHouse readers (chdash, chjourneys.read_sql, chfilter).

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// transitionRow is one row the deleted /journeys/transitions returned: sessions that went from
// FromPath to ToPath as their (StepIndex+1)-th hop, summed over the range.
type transitionRow struct {
	FromPath     string
	ToPath       string
	StepIndex    int
	SessionCount int
}

// producedSessions is what the producer computes for each of days from the site's CURRENT events
// (computeDay, in the days' own location) — exactly what a fixture written only by the producer
// stores once its last rebuild covered every one of those days.
func producedSessions(t *testing.T, c *database.Client, siteID string, days []time.Time) []database.SessionFlowRecord {
	t.Helper()
	var out []database.SessionFlowRecord
	for _, d := range days {
		flows, _, err := computeDay(context.Background(), c, siteID, d, d.AddDate(0, 0, 1))
		if err != nil {
			t.Fatalf("oracle: compute %s: %v", d.Format("2006-01-02"), err)
		}
		out = append(out, flows...)
	}
	return out
}

// matchingSessions returns the sessions a request covers: flow date (each session's FlowDate read
// in its own location) within [start, end]'s calendar dates, the entry page if one is given, and
// the journeys filters — decided by Postgres on a recordset of the sessions (see the file header).
func matchingSessions(t *testing.T, c *database.Client, sessions []database.SessionFlowRecord, start, end time.Time, entryPath string, filters []database.DimensionFilter) []database.SessionFlowRecord {
	t.Helper()
	type rec struct {
		I          int     `json:"i"`
		FlowDate   string  `json:"flow_date"`
		EntryPath  string  `json:"entry_path"`
		Referrer   *string `json:"referrer"`
		Country    *string `json:"country"`
		DeviceType *string `json:"device_type"`
	}
	recs := make([]rec, len(sessions))
	for i, s := range sessions {
		recs[i] = rec{I: i, FlowDate: s.FlowDate.Format("2006-01-02"), EntryPath: s.EntryPath, Referrer: s.Referrer, Country: s.Country, DeviceType: s.DeviceType}
	}
	js, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	args := []any{string(js), start, end}
	q := `SELECT i FROM jsonb_to_recordset($1::jsonb) AS sf(i int, flow_date date, entry_path text, referrer text, country text, device_type text)
	       WHERE flow_date >= $2 AND flow_date <= $3`
	if entryPath != "" {
		args = append(args, entryPath)
		q += fmt.Sprintf(" AND entry_path = $%d", len(args))
	}
	filterClause, filterArgs := database.BuildFilterClause(filters, len(args)+1)
	rows, err := c.DB().QueryContext(context.Background(), q+filterClause+` ORDER BY i`, append(args, filterArgs...)...)
	if err != nil {
		t.Fatalf("oracle: matching sessions: %v", err)
	}
	defer rows.Close()
	var out []database.SessionFlowRecord
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			t.Fatalf("oracle: matching sessions: %v", err)
		}
		out = append(out, sessions[i])
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("oracle: matching sessions: %v", err)
	}
	return out
}

// unboundedTransitions is the deleted route's rows at min_sessions 1 (what the UI sent): every
// (step, from, to) key of the matching sessions with step < depth, hop i being pages[i] →
// pages[i+1] for i < len−1 — the producer's own derivation (groupJourneyDay). Row order is not part
// of what it promises: every consumer sums the rows.
func unboundedTransitions(t *testing.T, c *database.Client, sessions []database.SessionFlowRecord, start, end time.Time, depth int, entryPath string, filters []database.DimensionFilter) []transitionRow {
	t.Helper()
	counts := map[database.TransitionKey]int{}
	for _, s := range matchingSessions(t, c, sessions, start, end, entryPath, filters) {
		for i := 0; i < len(s.PageSequence)-1 && i < depth; i++ {
			counts[database.TransitionKey{FromPath: s.PageSequence[i], ToPath: s.PageSequence[i+1], StepIndex: i}]++
		}
	}
	out := make([]transitionRow, 0, len(counts))
	for k, n := range counts {
		out = append(out, transitionRow{FromPath: k.FromPath, ToPath: k.ToPath, StepIndex: k.StepIndex, SessionCount: n})
	}
	return out
}

// oracleEntryOnly adds to f the matching sessions that saw ONE page only, by that page's rank in f's
// column 0 top (−1 outside it): database.JourneyFlow.EntryOnly computed in Go from the fixtures' own
// sessions (PUL-85). f's column 0 must already be the oracle's.
func oracleEntryOnly(t *testing.T, c *database.Client, sessions []database.SessionFlowRecord, start, end time.Time, entryPath string, filters []database.DimensionFilter, f *database.JourneyFlow) {
	t.Helper()
	rank := map[string]int{}
	for i, p := range f.Columns[0].Top {
		rank[p.Path] = i
	}
	for _, s := range matchingSessions(t, c, sessions, start, end, entryPath, filters) {
		if len(s.PageSequence) != 1 {
			continue
		}
		idx, ok := rank[s.PageSequence[0]]
		if !ok {
			idx = database.JourneyFlowOther
		}
		if err := f.AddEntryOnly(idx, 1); err != nil {
			t.Fatalf("oracle entry only: %v", err)
		}
	}
}

// oracleEntryPoints is the entry points as the deleted Postgres reader answered them: the matching
// sessions counted by entry page, sessions DESC then path in byte order, the first 50; nil when
// none.
func oracleEntryPoints(t *testing.T, c *database.Client, sessions []database.SessionFlowRecord, start, end time.Time, filters []database.DimensionFilter) []*database.EntryPoint {
	t.Helper()
	counts := map[string]int{}
	for _, s := range matchingSessions(t, c, sessions, start, end, "", filters) {
		counts[s.EntryPath]++
	}
	var out []*database.EntryPoint
	for p, n := range counts {
		out = append(out, &database.EntryPoint{Path: p, SessionCount: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SessionCount != out[j].SessionCount {
			return out[i].SessionCount > out[j].SessionCount
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

// oracleFlow is /journeys/flow computed from the unbounded rows in Go (§12.9's contract): column c
// is hop 0's from_path (c = 0) or hop c−1's to_path, totalled over the whole range before the cut;
// its top K by (sessions DESC, path in byte order); every drawn hop's sessions grouped by the ranks
// of its ends in those tops (−1 below the cut), in the response's order — hop, sessions DESC, from,
// to.
func oracleFlow(t *testing.T, rows []transitionRow, depth int) database.JourneyFlow {
	t.Helper()
	f := database.NewJourneyFlow(depth)
	cols := unboundedColumns(rows, depth)
	rank := make([]map[string]int, depth)
	for c, pages := range cols {
		var top []database.JourneyFlowPage
		total := 0
		for p, n := range pages {
			top = append(top, database.JourneyFlowPage{Path: p, Sessions: n})
			total += n
		}
		sort.Slice(top, func(i, j int) bool {
			if top[i].Sessions != top[j].Sessions {
				return top[i].Sessions > top[j].Sessions
			}
			return top[i].Path < top[j].Path
		})
		if len(top) > database.JourneyFlowTopPages {
			top = top[:database.JourneyFlowTopPages]
		}
		rank[c] = map[string]int{}
		for i, p := range top {
			rank[c][p.Path] = i
		}
		if err := f.SetColumn(c, total, len(pages), top); err != nil {
			t.Fatalf("oracle flow: %v", err)
		}
	}
	idx := func(c int, path string) int {
		if i, ok := rank[c][path]; ok {
			return i
		}
		return database.JourneyFlowOther
	}
	links := map[[3]int]int{}
	for _, r := range rows {
		if r.StepIndex >= depth-1 {
			continue
		}
		links[[3]int{r.StepIndex, idx(r.StepIndex, r.FromPath), idx(r.StepIndex+1, r.ToPath)}] += r.SessionCount
	}
	var out []database.JourneyFlowLink
	for k, n := range links {
		out = append(out, database.JourneyFlowLink{Hop: k[0], From: k[1], To: k[2], Sessions: n})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Hop != b.Hop {
			return a.Hop < b.Hop
		}
		if a.Sessions != b.Sessions {
			return a.Sessions > b.Sessions
		}
		if a.From != b.From {
			return a.From < b.From
		}
		return a.To < b.To
	})
	for _, l := range out {
		if err := f.AddLink(l); err != nil {
			t.Fatalf("oracle flow: %v", err)
		}
	}
	return f
}
