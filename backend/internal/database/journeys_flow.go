package database

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// ─── GET /sites/:id/journeys/flow — the Journeys Sankey, bounded on the server (PUL-17) ───────────
//
// an internal note §12 (the options round; Option B, ruled
// 10-10-2026) and §12.9 (as built). It replaced /journeys/transitions (deleted, §12.10), which
// returned EVERY distinct (step, from, to) key in range: ~2.2 M rows for the largest site's month,
// a 445 MiB JSON body that pulse-backend held and marshalled in a 2 GiB pod (§6.1), of which the
// browser kept at most 50 pages per column — the top of the Paths ladder (5 / 10 / 20 / 50,
// lib/journeys/aggregate.ts) — folding the rest into "(other)". This route does that fold on the
// server with K fixed at the ladder's top, so the body is bounded by the depth alone (≤ D columns
// × 50 pages, ≤ (D−1)·51² links: 13,005 at depth 6) whatever the range or the traffic, and every
// Paths rung still re-slices in the browser with no request.
//
// The chart's geometry, which every statement below follows (aggregate.ts):
//   - column c of a depth-D chart is the page a session was on at its (c+1)-th step: c = 0 is
//     hop 0's from_path, c ≥ 1 is hop c−1's to_path;
//   - the chart draws hops 0 … D−2. /transitions also returned hop D−1, which no column and no
//     link reads (§12.2 finding 2: 17% of its rows on the mocked site); this route never reads it.
//
// Two steps (internal/analytics/chdash JourneyFlowCH over the ClickHouse Journeys store, the only
// engine since the Postgres tables were retired; the Journeys doc's §13):
//  1. Columns. Each column's pages summed over the WHOLE range; the column's session total and its
//     distinct page count are taken BEFORE the cut (a total computed after it would shrink with the
//     cut — §12.2 finding 4); then the top K by sessions DESC, path in BYTE order.
//  2. Links. Every drawn hop's sessions grouped by (rank of from_path in its column's top, rank of
//     to_path in the next column's top), −1 for a page outside the top ("(other)"). (other)→(other)
//     is INCLUDED: a hop's links sum to exactly the sessions on that hop, so the client can state
//     the hops it does not draw (§12.7) instead of losing them silently, as today's step headers do.
//
// 🔑 The tie order is part of the contract. aggregate.ts sorted a column by count alone, so equal
// counts kept the response's row order and which page made a cut was arbitrary (§12.2 finding 5).
// Here (sessions DESC, path in byte order) is pinned — ClickHouse's plain String, Go's string
// comparison — and JourneyFlow.SetColumn refuses a top that is not in exactly that order. The client must slice `top` in the order it arrives and never
// re-sort it: JavaScript compares strings by UTF-16 code unit, which disagrees with byte order
// between a character above U+FFFF and one in U+E000–U+FFFF.

// JourneyFlowTopPages is K: the named pages each column carries — the top of the Paths ladder, so
// every rung re-slices in the browser. Fixed by the ruling (§12.7), never a request parameter.
const JourneyFlowTopPages = 50

// The depth (columns) /journeys/flow serves. The UI's Depth switcher is 2–6; a larger request is
// clamped to 6, not refused (the handler's parseIntParam), and 5 was /transitions' own default.
const (
	JourneyFlowMinDepth     = 2
	JourneyFlowMaxDepth     = 6
	JourneyFlowDefaultDepth = 5
)

// JourneyFlow is /journeys/flow's response. Columns has exactly Depth entries (a column no
// session reached is all zeros, never absent); Links holds hops 0 … Depth−2 only.
type JourneyFlow struct {
	// Depth is the depth served — the request's, clamped to [JourneyFlowMinDepth, JourneyFlowMaxDepth].
	Depth int `json:"depth"`
	// TotalSessions is column 0's exact total: the sessions with at least one transition, the
	// footer's "N sessions tracked". The deleted /transitions' handler summed the hop-0 rows it
	// returned, which is the same number while min_sessions is 1 (what the UI sent).
	TotalSessions int                 `json:"total_sessions"`
	Columns       []JourneyFlowColumn `json:"columns"`
	Links         []JourneyFlowLink   `json:"links"`
	// EntryOnly is the visits that saw ONE page only, by the page they saw: the visits that left after
	// their first page, which no column holds (a journey has two pages or more, so column 0 counts only
	// the visits that went on). Aligned with Columns[0].Top: EntryOnly[i] are the one-page visits on
	// Top[i]. EntryOnlyOther is the rest: one-page visits on a page outside that top (a page nobody went
	// on from is in no top at all). Column 0's pages plus these are every visit of the range, so the
	// Journeys page can draw who left after the first page as it draws who left after every other step
	// (PUL-85, 18-11-2026). Additive: a client that ignores it draws what it drew before.
	EntryOnly      []int `json:"entry_only"`
	EntryOnlyOther int   `json:"entry_only_other"`
}

// JourneyFlowColumn is one column: its exact totals and its top K pages in rank order.
type JourneyFlowColumn struct {
	// TotalSessions and Pages are exact over the whole range, taken before the cut.
	TotalSessions int `json:"total_sessions"`
	Pages         int `json:"pages"`
	// Top is at most JourneyFlowTopPages pages, sessions DESC then path in byte order.
	Top []JourneyFlowPage `json:"top"`
	// OtherSessions / OtherPages are what lies below the cut: TotalSessions − Σ Top, Pages − len(Top).
	OtherSessions int `json:"other_sessions"`
	OtherPages    int `json:"other_pages"`
}

// JourneyFlowPage is one named page of a column. On the wire: [path, sessions].
type JourneyFlowPage struct {
	Path     string
	Sessions int
}

// JourneyFlowLink is the sessions that went from column Hop's page From to column Hop+1's page To.
// From and To index those columns' Top; −1 is "(other)". On the wire: [hop, from, to, sessions] —
// index-encoded so no path is repeated and the body stays bounded however long the paths are.
type JourneyFlowLink struct {
	Hop, From, To, Sessions int
}

// JourneyFlowOther is the index a link carries for a page outside its column's top.
const JourneyFlowOther = -1

// MarshalJSON writes the page as [path, sessions].
func (p JourneyFlowPage) MarshalJSON() ([]byte, error) {
	path, err := json.Marshal(p.Path)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, len(path)+16)
	b = append(b, '[')
	b = append(b, path...)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(p.Sessions), 10)
	return append(b, ']'), nil
}

// UnmarshalJSON reads [path, sessions].
func (p *JourneyFlowPage) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if len(raw) != 2 {
		return fmt.Errorf("journey flow page: want [path, sessions], got %d elements", len(raw))
	}
	if err := json.Unmarshal(raw[0], &p.Path); err != nil {
		return err
	}
	return json.Unmarshal(raw[1], &p.Sessions)
}

// MarshalJSON writes the link as [hop, from, to, sessions].
func (l JourneyFlowLink) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 24)
	b = append(b, '[')
	b = strconv.AppendInt(b, int64(l.Hop), 10)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(l.From), 10)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(l.To), 10)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(l.Sessions), 10)
	return append(b, ']'), nil
}

// UnmarshalJSON reads [hop, from, to, sessions].
func (l *JourneyFlowLink) UnmarshalJSON(b []byte) error {
	var v []int
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if len(v) != 4 {
		return fmt.Errorf("journey flow link: want [hop, from, to, sessions], got %d elements", len(v))
	}
	l.Hop, l.From, l.To, l.Sessions = v[0], v[1], v[2], v[3]
	return nil
}

// NewJourneyFlow is a depth-column flow with every column empty — what the reader fills, so a
// column no session reached (or a range with no sessions at all) reads as zeros, never as a
// missing entry.
func NewJourneyFlow(depth int) JourneyFlow {
	cols := make([]JourneyFlowColumn, depth)
	for i := range cols {
		cols[i].Top = []JourneyFlowPage{}
	}
	return JourneyFlow{Depth: depth, Columns: cols, Links: []JourneyFlowLink{}, EntryOnly: []int{}}
}

// SetColumn records column col: its exact totals over the whole range and its top in rank order.
// It refuses an answer to a question the statement was not asked — a column outside the chart (a
// hop bound off by one), a top longer than K or than the column (a lost cut), a top larger than
// its total (a total taken after the cut), a top out of rank order (a lost or locale-dependent
// tie-break) — because serving any of them would draw a different chart from the one the rows
// describe, with nothing on screen to say so.
func (f *JourneyFlow) SetColumn(col, totalSessions, pages int, top []JourneyFlowPage) error {
	if col < 0 || col >= len(f.Columns) {
		return fmt.Errorf("journey flow: column %d outside a %d-column chart", col, len(f.Columns))
	}
	if len(top) > JourneyFlowTopPages || len(top) > pages {
		return fmt.Errorf("journey flow: column %d has %d top pages of %d (cut at %d)", col, len(top), pages, JourneyFlowTopPages)
	}
	topSessions := 0
	for i, p := range top {
		topSessions += p.Sessions
		if i > 0 && !journeyFlowRanksBefore(top[i-1], p) {
			return fmt.Errorf("journey flow: column %d's top is not in rank order at %d (sessions DESC, path in byte order)", col, i)
		}
	}
	if topSessions > totalSessions {
		return fmt.Errorf("journey flow: column %d's top holds %d sessions of a %d total", col, topSessions, totalSessions)
	}
	if top == nil {
		top = []JourneyFlowPage{}
	}
	f.Columns[col] = JourneyFlowColumn{
		TotalSessions: totalSessions,
		Pages:         pages,
		Top:           top,
		OtherSessions: totalSessions - topSessions,
		OtherPages:    pages - len(top),
	}
	if col == 0 {
		f.TotalSessions = totalSessions
		// One count of one-page visits per named page of column 0, zero until AddEntryOnly says more.
		f.EntryOnly = make([]int, len(top))
	}
	return nil
}

// AddEntryOnly records n one-page visits on column 0's top page idx, or on the pages outside that
// top when idx is JourneyFlowOther. It refuses an index outside column 0's top (a statement built
// from another top) and a negative count. Column 0 must be set first: the statement ranks by it.
func (f *JourneyFlow) AddEntryOnly(idx, n int) error {
	if n < 0 {
		return fmt.Errorf("journey flow: %d one-page visits", n)
	}
	if len(f.Columns) == 0 || idx < JourneyFlowOther || idx >= len(f.Columns[0].Top) {
		return fmt.Errorf("journey flow: one-page visits on index %d outside column 0's top", idx)
	}
	if idx == JourneyFlowOther {
		f.EntryOnlyOther += n
		return nil
	}
	f.EntryOnly[idx] += n
	return nil
}

// journeyFlowRanksBefore is the pinned rank: more sessions first, then the path in byte order (Go's
// string comparison is byte-wise, as is ClickHouse's String).
func journeyFlowRanksBefore(a, b JourneyFlowPage) bool {
	if a.Sessions != b.Sessions {
		return a.Sessions > b.Sessions
	}
	return a.Path < b.Path
}

// AddLink appends one link, refusing a hop the chart does not draw (≥ Depth−1: the hop
// /transitions sent and nothing read) or an index outside its column's top. Columns must be set
// first — the links statement is built from them.
func (f *JourneyFlow) AddLink(l JourneyFlowLink) error {
	if l.Hop < 0 || l.Hop > len(f.Columns)-2 {
		return fmt.Errorf("journey flow: hop %d outside a %d-column chart (hops 0 … %d)", l.Hop, len(f.Columns), len(f.Columns)-2)
	}
	if l.From < JourneyFlowOther || l.From >= len(f.Columns[l.Hop].Top) || l.To < JourneyFlowOther || l.To >= len(f.Columns[l.Hop+1].Top) {
		return fmt.Errorf("journey flow: hop %d link [%d → %d] outside its columns' tops (%d, %d pages)", l.Hop, l.From, l.To, len(f.Columns[l.Hop].Top), len(f.Columns[l.Hop+1].Top))
	}
	f.Links = append(f.Links, l)
	return nil
}

// TopPaths is each column's named pages in rank order — the parameter the links statement maps
// every hop onto.
func (f *JourneyFlow) TopPaths() [][]string {
	out := make([][]string, len(f.Columns))
	for c, col := range f.Columns {
		out[c] = make([]string, len(col.Top))
		for i, p := range col.Top {
			out[c][i] = p.Path
		}
	}
	return out
}
