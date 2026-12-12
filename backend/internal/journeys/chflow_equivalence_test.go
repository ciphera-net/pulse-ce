package journeys

// PUL-17, /journeys/flow (an internal note §12.9): the Sankey
// bounded on the server to the top 50 pages per column. Three properties, over two fixtures:
//
//	(a) TestCHJourneyFlowEqualsTheOracle — chdash.JourneyFlowCH returns exactly oracleFlow, the
//	    bounded flow computed in Go from the fixtures' own sessions, order included, for every range
//	    × shape × depth below; and (c) every total is exact: each column's session total and page
//	    count, total_sessions and each hop's links equal the sums over the UNBOUNDED rows the
//	    deleted /transitions returned for the same request (unboundedTransitions,
//	    unbounded_oracle_test.go). Until the Postgres Journeys tables were retired (§13), (a)
//	    compared ClickHouse with the Postgres reader instead.
//	(b) TestJourneyFlowRedrawsTodaysChartAtEveryPathsRung — for every Paths rung P ∈ {5, 10, 20,
//	    50}, re-slicing the bounded flow to the top P of each column gives exactly the columns and
//	    links the frontend draws today from the unbounded rows: a Go port of lib/journeys/aggregate.ts
//	    and chain.ts (below, line-cited), the check equivalence.mjs ran in Node during the round.
//
// Fixtures: journeysFixture (the REAL producer, Europe/Brussels and America/New_York: a replaced day,
// a tombstoned day, excluded and convicted pageviews, a 12-page session, filter columns) and
// flowFixture (the bounded hard cases, written through the producer's own day writers: a column of
// exactly 51 pages with a 50-way tie at the cut, a column of exactly 50, columns over 50 with ties
// straddling the cut and (other)→(other) hops, paths in mixed case, punctuation, non-ASCII and
// quotes, seven-page sessions so depth 6's undrawn hop exists, one-page sessions, a day in the
// site's DST change, a replaced day and a tombstoned day).

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ─── The frontend's chart model, ported (pulse-frontend origin/main 123a866f) ───────────────────
//
// Test code only: production never computes this. One stated patch, the same equivalence.mjs made:
// aggregate.ts:58 sorts a column by sessionCount alone, so equal counts keep the response's row
// order; the ruling (§12.7) pins (sessions DESC, path ASC) on both sides, so the port sorts by that.
// The path comparison here is byte order (the server's); the frontend must take `top` in the order
// it arrives rather than re-sort it, because JavaScript's `<` compares UTF-16 code units (§12.9).

const otherPath = "(other)"

type aggPage struct {
	Path         string
	SessionCount int
	IsOther      bool
}

type aggStep struct {
	Index, Visitors, DropOffPercent int
	Pages                           []aggPage
}

type chainLink struct {
	Source, Target string
	Value          int
}

// jsRound is Math.round: halves round towards +∞ (Math.round(-42.5) is -42; Go's math.Round
// gives -43).
func jsRound(x float64) int { return int(math.Floor(x + 0.5)) }

// dropOff is aggregate.ts:73–77.
func dropOff(steps []aggStep, stepIdx, visitors int) int {
	prev := visitors
	if stepIdx > 0 {
		prev = steps[stepIdx-1].Visitors
	}
	if stepIdx == 0 || prev == 0 {
		return 0
	}
	return jsRound(float64(visitors-prev) / float64(prev) * 100)
}

// aggregateJourney is lib/journeys/aggregate.ts:30–91 over today's unbounded rows.
func aggregateJourney(transitions []transitionRow, depth, maxPagesPerStep int) []aggStep {
	if len(transitions) == 0 { // :34
		return nil
	}
	var steps []aggStep
	for stepIdx := 0; stepIdx < depth; stepIdx++ { // :39
		pageMap := map[string]int{}
		for _, t := range transitions { // :42–54
			if stepIdx == 0 {
				if t.StepIndex == 0 {
					pageMap[t.FromPath] += t.SessionCount
				}
			} else if t.StepIndex == stepIdx-1 {
				pageMap[t.ToPath] += t.SessionCount
			}
		}
		sorted := make([]aggPage, 0, len(pageMap)) // :56–58, with the pinned tie-break
		for p, n := range pageMap {
			sorted = append(sorted, aggPage{Path: p, SessionCount: n})
		}
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].SessionCount != sorted[j].SessionCount {
				return sorted[i].SessionCount > sorted[j].SessionCount
			}
			return sorted[i].Path < sorted[j].Path
		})
		pages := sorted
		if len(sorted) > maxPagesPerStep { // :60–70
			kept := append([]aggPage{}, sorted[:maxPagesPerStep]...)
			other := 0
			for _, p := range sorted[maxPagesPerStep:] {
				other += p.SessionCount
			}
			pages = append(kept, aggPage{Path: otherPath, SessionCount: other, IsOther: true})
		}
		visitors := 0 // :72
		for _, p := range pages {
			visitors += p.SessionCount
		}
		steps = append(steps, aggStep{Index: stepIdx, Visitors: visitors, DropOffPercent: dropOff(steps, stepIdx, visitors), Pages: pages})
	}
	for len(steps) > 1 && len(steps[len(steps)-1].Pages) == 0 { // :83–85
		steps = steps[:len(steps)-1]
	}
	if len(steps) == 1 && len(steps[0].Pages) == 0 { // :88
		return nil
	}
	return steps
}

func nodeID(step int, path string) string { return fmt.Sprintf("%d:%s", step, path) } // chain.ts:27

// buildLinks is lib/journeys/chain.ts:37–62: each hop mapped onto the rows its two columns show,
// (other)→(other) dropped, hops outside the columns ignored.
func buildLinks(transitions []transitionRow, columns []aggStep) []chainLink {
	pathsByStep := map[int]map[string]bool{}
	for _, step := range columns {
		set := map[string]bool{}
		for _, p := range step.Pages {
			set[p.Path] = true
		}
		pathsByStep[step.Index] = set
	}
	linkMap := map[[2]string]int{}
	for _, t := range transitions {
		fromPaths, toPaths := pathsByStep[t.StepIndex], pathsByStep[t.StepIndex+1]
		if fromPaths == nil || toPaths == nil {
			continue
		}
		fp, tp := t.FromPath, t.ToPath
		if !fromPaths[fp] {
			fp = otherPath
		}
		if !toPaths[tp] {
			tp = otherPath
		}
		if fp == otherPath && tp == otherPath {
			continue
		}
		linkMap[[2]string{nodeID(t.StepIndex, fp), nodeID(t.StepIndex+1, tp)}] += t.SessionCount
	}
	return sortedLinks(linkMap)
}

func sortedLinks(m map[[2]string]int) []chainLink {
	out := make([]chainLink, 0, len(m))
	for k, v := range m {
		out = append(out, chainLink{Source: k[0], Target: k[1], Value: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Target < out[j].Target
	})
	return out
}

// resliceFlow is the client's side of the bounded response at Paths P — what the frontend change
// will do (bounded.mjs clientFromTopK, the function equivalence.mjs proved): the first P of each
// column's top named, the rest of the top and the server's (other) folded into one (other), and
// every link re-mapped onto those rows, (other)→(other) not drawn.
func resliceFlow(f database.JourneyFlow, p int) ([]aggStep, []chainLink) {
	var steps []aggStep
	for c, col := range f.Columns {
		n := min(p, len(col.Top))
		pages := make([]aggPage, 0, n+1)
		for _, tp := range col.Top[:n] {
			pages = append(pages, aggPage{Path: tp.Path, SessionCount: tp.Sessions})
		}
		other := col.OtherSessions
		for _, tp := range col.Top[n:] {
			other += tp.Sessions
		}
		if col.OtherPages+len(col.Top)-n > 0 {
			pages = append(pages, aggPage{Path: otherPath, SessionCount: other, IsOther: true})
		}
		visitors := 0
		for _, pg := range pages {
			visitors += pg.SessionCount
		}
		steps = append(steps, aggStep{Index: c, Visitors: visitors, DropOffPercent: dropOff(steps, c, visitors), Pages: pages})
	}
	for len(steps) > 1 && len(steps[len(steps)-1].Pages) == 0 {
		steps = steps[:len(steps)-1]
	}
	if len(steps) == 1 && len(steps[0].Pages) == 0 {
		return nil, nil
	}
	linkMap := map[[2]string]int{}
	for _, l := range f.Links {
		if l.Hop+1 >= len(steps) {
			continue
		}
		fp, tp := otherPath, otherPath
		if l.From >= 0 && l.From < p {
			fp = f.Columns[l.Hop].Top[l.From].Path
		}
		if l.To >= 0 && l.To < p {
			tp = f.Columns[l.Hop+1].Top[l.To].Path
		}
		if fp == otherPath && tp == otherPath {
			continue
		}
		linkMap[[2]string{nodeID(l.Hop, fp), nodeID(l.Hop+1, tp)}] += l.Sessions
	}
	return steps, sortedLinks(linkMap)
}

// ─── The bounded hard-case fixture ─────────────────────────────────────────────────────────────

// flowSeq is one session of flowFixture: its page sequence (≤ 10, no repeated neighbour — what
// the producer stores) and its filter columns ("" is NULL).
type flowSeq struct {
	pages                     []string
	referrer, country, device string
}

// writeFlowDay writes one day's sessions through the producer's day writers (CommitFlowDay, or
// ReplaceFlowDay when replace) to the Journeys store, and returns the sessions it wrote.
func writeFlowDay(t *testing.T, c *database.Client, siteID string, day time.Time, seqs []flowSeq, replace bool) []database.SessionFlowRecord {
	t.Helper()
	var flows []database.SessionFlowRecord
	transitions := map[database.TransitionKey]int{}
	nullable := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	for i, s := range seqs {
		if len(s.pages) > database.JourneyMaxPageSequence {
			t.Fatalf("fixture session %d has %d pages; the producer stores at most %d", i, len(s.pages), database.JourneyMaxPageSequence)
		}
		flows = append(flows, database.SessionFlowRecord{
			SiteID: siteID, FlowDate: day, SessionID: fmt.Sprintf("%s-%04d", day.Format("0102"), i), PageSequence: s.pages,
			EntryPath: s.pages[0], ExitPath: s.pages[len(s.pages)-1], Pageviews: len(s.pages), DurationSeconds: 10,
			Referrer: nullable(s.referrer), Country: nullable(s.country), DeviceType: nullable(s.device),
		})
		// * The producer's own derivation (groupJourneyDay): hop i is pages[i] → pages[i+1].
		for h := 0; h+1 < len(s.pages); h++ {
			transitions[database.TransitionKey{FromPath: s.pages[h], ToPath: s.pages[h+1], StepIndex: h}]++
		}
	}
	ctx := context.Background()
	var err error
	if replace {
		err = c.ReplaceFlowDay(ctx, siteID, day, len(flows), chWriteFor(siteID, day, flows, transitions))
	} else {
		err = c.CommitFlowDay(ctx, siteID, day, len(flows), chWriteFor(siteID, day, flows, transitions))
	}
	if err != nil {
		t.Fatalf("write %s: %v", day.Format("2006-01-02"), err)
	}
	return flows
}

// flowPool names a column's pages. The column-0 names differ in case, punctuation and script, so
// en_US collation (case- and punctuation-insensitive at its first level) and byte order rank the
// 50-way tie at column 0's cut differently, and "/é…" sorts after every ASCII name in bytes.
func flowPool(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%02d", prefix, i)
	}
	return out
}

// flowFixtureDays is flowFixture's five site-local days in Europe/Brussels around the 2026 spring
// change (29-03 is 23 hours long): D0–D2 hold the shapes, D1 being the DST day; D3 is REPLACED
// (its first write holds keys its second does not); D4 is TOMBSTONED (written, then replaced by
// nothing).
func flowFixtureDays(loc *time.Location) []time.Time {
	var days []time.Time
	for d := 28; d <= 32; d++ {
		days = append(days, time.Date(2026, 3, d, 0, 0, 0, 0, loc))
	}
	return days
}

// flowFixture writes the bounded hard cases (the shapes are asserted, not assumed, by
// assertFlowFixtureShape). It returns the number of sessions with a transition on the DST day, and
// the sessions the store holds once it is done (the replaced day's second write, nothing of the
// tombstoned day) — the oracle's input.
func flowFixture(t *testing.T, c *database.Client, siteID string, days []time.Time) (dstDaySessions int, stored []database.SessionFlowRecord) {
	t.Helper()
	ties := []string{"/A", "/a", "/_", "/-", "/B", "/b", "/é"}
	entries := make([]string, 50) // column 0: 50 tied entry pages + "/" = exactly 51
	for i := range entries {
		entries[i] = fmt.Sprintf("%s%02d", ties[i%len(ties)], i)
	}
	m := flowPool("/m", 50) // column 1: exactly 50
	m[3] = `/m03?q="x"`
	tp := flowPool("/t", 57) // column 2: over 50, ties at the cut
	tp[5] = `/t05/it's\here`
	u := flowPool("/u", 67) // column 3: over 50 — (other)→(other) on hop 2
	v, w, x, y := flowPool("/v", 9), flowPool("/w", 4), flowPool("/x", 3), flowPool("/y", 5)

	var byDay [3][]flowSeq
	for i := 0; i < 150; i++ {
		n := 2 + i%6 // 2 … 7 pages: depth 6's undrawn hop (hop 5) exists
		if i%25 == 0 {
			n = 10 // the stored maximum
		}
		pages := []string{entries[i%50], m[(i*7)%50], tp[(i*11)%57], u[(i*11+3)%67], v[i%9], w[i%4], x[i%3], y[i%5], y[(i+1)%5], y[(i+2)%5]}[:n]
		byDay[i%3] = append(byDay[i%3], flowSeq{pages: pages,
			referrer: []string{"https://www.google.com/", "", "direct", "https://news.example/x"}[(i/3)%4],
			country:  []string{"BE", "NL", "DE", ""}[i%4],
			device:   []string{"desktop", "mobile", "tablet", ""}[(i/2)%4]})
	}
	// Three sessions whose third and fourth pages are unique and sort after every other page of
	// their column, so both fall below the cut: (other)→(other) on hop 2.
	for k := 0; k < 3; k++ {
		byDay[0] = append(byDay[0], flowSeq{pages: []string{entries[k], m[10+k], fmt.Sprintf("/tz%d", k), fmt.Sprintf("/uz%d", k)}, country: "NL", device: "mobile"})
	}
	// "/" sessions on the DST day (the entry-page shapes), and one-page sessions on every day —
	// never in any column, whatever their page.
	for j := 0; j < 6; j++ {
		byDay[1] = append(byDay[1], flowSeq{pages: []string{"/", m[j], tp[j], u[j]}, referrer: "https://www.google.com/", country: "BE", device: "desktop"})
	}
	for d := 0; d < 3; d++ {
		for j := 0; j < 4; j++ {
			byDay[d] = append(byDay[d], flowSeq{pages: []string{"/single-only"}, country: "BE", device: "desktop"})
		}
		byDay[d] = append(byDay[d], flowSeq{pages: []string{"/"}, country: "BE", device: "desktop"})
	}
	for d := 0; d < 3; d++ {
		stored = append(stored, writeFlowDay(t, c, siteID, days[d], byDay[d], false)...)
	}
	for _, s := range byDay[1] {
		if len(s.pages) >= 2 {
			dstDaySessions++
		}
	}

	// D3: first written with keys the second write does not have; only the second may be read.
	writeFlowDay(t, c, siteID, days[3], []flowSeq{
		{pages: []string{"/", "/old-only", "/old-next"}, country: "BE", device: "desktop"},
		{pages: []string{"/", m[0]}, country: "BE", device: "desktop"},
	}, false)
	stored = append(stored, writeFlowDay(t, c, siteID, days[3], []flowSeq{
		{pages: []string{"/", m[0], tp[0]}, country: "BE", device: "desktop"},
		{pages: []string{entries[0], m[1]}, country: "NL", device: "mobile"},
	}, true)...)
	// D4: written, then replaced by nothing — a tombstone.
	writeFlowDay(t, c, siteID, days[4], []flowSeq{{pages: []string{"/tomb", "/tomb-next"}, country: "BE", device: "desktop"}}, false)
	writeFlowDay(t, c, siteID, days[4], nil, true)
	return dstDaySessions, stored
}

// ─── The comparison grid ──────────────────────────────────────────────────────────────────────

type flowRange struct {
	name       string
	start, end time.Time
}

type flowShape struct {
	name    string
	entry   string
	filters []database.DimensionFilter
	depths  []int
}

var allFlowDepths = []int{2, 3, 4, 5, 6}

// flowCase is one request: what ClickHouse answered, the oracle's bounded flow, and the deleted
// /transitions' unbounded rows for the same request at min_sessions 1 (what the UI sent).
type flowCase struct {
	name       string
	depth      int
	ch, oracle database.JourneyFlow
	unbounded  []transitionRow
}

// eachFlowCase runs every range × shape × depth on ClickHouse and on the unbounded oracle (over the
// site's own sessions), and hands each case to check.
func eachFlowCase(t *testing.T, c *database.Client, ch journeysCH, s flowSite, check func(t *testing.T, fc flowCase)) {
	t.Helper()
	ctx := context.Background()
	for _, r := range s.ranges {
		for _, sh := range s.shapes {
			for _, d := range sh.depths {
				name := fmt.Sprintf("%s / %s / depth %d", r.name, sh.name, d)
				got, err := ch.reader.JourneyFlowCH(ctx, s.siteID, r.start, r.end, d, sh.entry, database.PageFilters{Dimensions: sh.filters})
				if err != nil {
					t.Fatalf("%s: clickhouse err %v", name, err)
				}
				rows := unboundedTransitions(t, c, s.sessions, r.start, r.end, d, sh.entry, sh.filters)
				oracle := oracleFlow(t, rows, d)
				oracleEntryOnly(t, c, s.sessions, r.start, r.end, sh.entry, sh.filters, &oracle)
				check(t, flowCase{name: name, depth: d, ch: got, oracle: oracle, unbounded: rows})
			}
		}
	}
}

func fmtFlow(f database.JourneyFlow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  depth %d, total %d\n", f.Depth, f.TotalSessions)
	for i, col := range f.Columns {
		fmt.Fprintf(&b, "  col %d: total %d, pages %d, other %d/%d, top %v\n", i, col.TotalSessions, col.Pages, col.OtherSessions, col.OtherPages, col.Top)
	}
	fmt.Fprintf(&b, "  links %v\n", f.Links)
	return b.String()
}

// unboundedColumns is each column's pages summed from today's rows (aggregate.ts' pageMap, uncut).
func unboundedColumns(rows []transitionRow, depth int) []map[string]int {
	cols := make([]map[string]int, depth)
	for c := range cols {
		cols[c] = map[string]int{}
	}
	for _, r := range rows {
		if r.StepIndex == 0 {
			cols[0][r.FromPath] += r.SessionCount
		}
		if r.StepIndex+1 < depth {
			cols[r.StepIndex+1][r.ToPath] += r.SessionCount
		}
	}
	return cols
}

// checkFlowTotalsExact is (c): every total taken before the cut equals the unbounded sum.
func checkFlowTotalsExact(t *testing.T, fc flowCase) {
	t.Helper()
	f := fc.ch
	if f.Depth != fc.depth || len(f.Columns) != fc.depth {
		t.Errorf("%s: depth %d with %d columns, want %d", fc.name, f.Depth, len(f.Columns), fc.depth)
		return
	}
	todayTotal := 0 // the deleted /transitions handler's own sum: hop-0 rows
	for _, r := range fc.unbounded {
		if r.StepIndex == 0 {
			todayTotal += r.SessionCount
		}
	}
	if f.TotalSessions != todayTotal {
		t.Errorf("%s: total_sessions %d, the unbounded hop-0 rows sum to %d", fc.name, f.TotalSessions, todayTotal)
	}
	for c, pages := range unboundedColumns(fc.unbounded, fc.depth) {
		total := 0
		for _, n := range pages {
			total += n
		}
		col := f.Columns[c]
		if col.TotalSessions != total || col.Pages != len(pages) {
			t.Errorf("%s: column %d total %d over %d pages, unbounded %d over %d", fc.name, c, col.TotalSessions, col.Pages, total, len(pages))
		}
		if len(col.Top) > database.JourneyFlowTopPages || len(col.Top) != min(len(pages), database.JourneyFlowTopPages) {
			t.Errorf("%s: column %d carries %d top pages of %d", fc.name, c, len(col.Top), len(pages))
		}
		for _, p := range col.Top {
			if pages[p.Path] != p.Sessions {
				t.Errorf("%s: column %d top %q has %d sessions, unbounded %d", fc.name, c, p.Path, p.Sessions, pages[p.Path])
			}
		}
	}
	hopSum := make([]int, fc.depth-1)
	for _, r := range fc.unbounded {
		if r.StepIndex < fc.depth-1 {
			hopSum[r.StepIndex] += r.SessionCount
		}
	}
	linkSum := make([]int, fc.depth-1)
	for _, l := range f.Links {
		linkSum[l.Hop] += l.Sessions
	}
	if !reflect.DeepEqual(hopSum, linkSum) {
		t.Errorf("%s: links sum to %v per hop, the unbounded hops to %v — every hop's sessions, (other)→(other) included", fc.name, linkSum, hopSum)
	}
}

// ─── Fixture shapes ───────────────────────────────────────────────────────────────────────────

var journeysFixtureFlowShapes = []flowShape{
	{name: "unfiltered", depths: allFlowDepths},
	{name: "entry path", entry: "/", depths: []int{2, 4, 6}},
	{name: "country is", filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, depths: []int{2, 4, 6}},
	{name: "device is_not (NULL-safe)", filters: []database.DimensionFilter{{Dimension: "device", Operator: "is_not", Values: []string{"mobile"}}}, depths: []int{2, 4, 6}},
	{name: "referrer contains", filters: []database.DimensionFilter{{Dimension: "referrer", Operator: "contains", Values: []string{"google"}}}, depths: []int{2, 4, 6}},
	{name: "entry path and filter", entry: "/", filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, depths: []int{2, 4, 6}},
	// The two operator shapes TestCHJourneysReadsEqualPostgres' /transitions half held and this grid
	// did not, moved here when that half was deleted (§12.10): a two-value `is` and `not_contains`.
	{name: "country is two values", filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE", "NL"}}}, depths: []int{2, 4, 6}},
	{name: "referrer not_contains", filters: []database.DimensionFilter{{Dimension: "referrer", Operator: "not_contains", Values: []string{"google", "news"}}}, depths: []int{2, 4, 6}},
}

var flowFixtureShapes = []flowShape{
	{name: "unfiltered", depths: allFlowDepths},
	{name: "entry path /", entry: "/", depths: allFlowDepths},
	{name: "entry path /A00", entry: "/A00", depths: allFlowDepths},
	{name: "country is", filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, depths: allFlowDepths},
	{name: "device is_not (NULL-safe)", filters: []database.DimensionFilter{{Dimension: "device", Operator: "is_not", Values: []string{"mobile"}}}, depths: allFlowDepths},
	{name: "referrer contains", filters: []database.DimensionFilter{{Dimension: "referrer", Operator: "contains", Values: []string{"google"}}}, depths: allFlowDepths},
	{name: "entry path and filter", entry: "/", filters: []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, depths: allFlowDepths},
}

func endOfDay(d time.Time) time.Time { return d.AddDate(0, 0, 1).Add(-time.Microsecond) }

func journeysFixtureFlowRanges(days []time.Time) []flowRange {
	d0, d2, d3, d4 := days[0], days[2], days[3], days[4]
	return []flowRange{
		{"all five days", d0, endOfDay(d4)},
		{"the replaced day alone", d3, endOfDay(d3)},
		{"the tie day alone", d2, endOfDay(d2)},
		{"the tombstoned day alone", d0, endOfDay(d0)},
		{"empty range a month back", d0.AddDate(0, -1, 0), endOfDay(d0.AddDate(0, -1, 3))},
	}
}

func flowFixtureRanges(days []time.Time) []flowRange {
	return []flowRange{
		{"all five days", days[0], endOfDay(days[4])},
		{"the DST day alone", days[1], endOfDay(days[1])},
		{"the replaced day alone", days[3], endOfDay(days[3])},
		{"the tombstoned day alone", days[4], endOfDay(days[4])},
		{"empty range a month back", days[0].AddDate(0, -1, 0), endOfDay(days[0].AddDate(0, -1, 3))},
	}
}

// flowSite is one fixture site: its requests, and the sessions its store holds (the oracle's
// input). setupFlowSites builds journeysFixture in two timezones (the real producer) and
// flowFixture in Europe/Brussels.
type flowSite struct {
	name     string
	siteID   string
	ranges   []flowRange
	shapes   []flowShape
	sessions []database.SessionFlowRecord
}

func setupFlowSites(t *testing.T, c *database.Client, ch journeysCH) (sites []flowSite, dstDay time.Time, dstDaySessions int, flowSiteID string) {
	t.Helper()
	ensureJourneyEventPartitions(t, c)
	for _, tz := range []string{"Europe/Brussels", "America/New_York"} {
		site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
		cleanupJourneySite(t, c, site.ID)
		if _, err := c.DB().Exec(`UPDATE sites SET timezone = $1 WHERE id = $2`, tz, site.ID); err != nil {
			t.Fatal(err)
		}
		loc, _ := time.LoadLocation(tz)
		days := journeysFixture(t, c, ch, site.ID, loc)
		sites = append(sites, flowSite{name: "journeysFixture " + tz, siteID: site.ID, ranges: journeysFixtureFlowRanges(days), shapes: journeysFixtureFlowShapes,
			sessions: producedSessions(t, c, site.ID, days)})
	}
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyTables(t, c, site.ID)
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Europe/Brussels")
	days := flowFixtureDays(loc)
	if days[2].Sub(days[1]) != 23*time.Hour {
		t.Fatalf("the fixture's DST day is %v long, want 23h", days[2].Sub(days[1]))
	}
	dstDaySessions, stored := flowFixture(t, c, site.ID, days)
	sites = append(sites, flowSite{name: "flowFixture", siteID: site.ID, ranges: flowFixtureRanges(days), shapes: flowFixtureShapes, sessions: stored})
	return sites, days[1], dstDaySessions, site.ID
}

// assertFlowFixtureShape proves flowFixture holds the hard cases it claims, on today's unbounded
// rows — a fixture that drifted away from them would let every check below pass vacuously.
func assertFlowFixtureShape(t *testing.T, c *database.Client, s flowSite) {
	t.Helper()
	all := s.ranges[0]
	rows := unboundedTransitions(t, c, s.sessions, all.start, all.end, 6, "", nil)
	cols := unboundedColumns(rows, 6)
	if len(cols[0]) != 51 || len(cols[1]) != 50 {
		t.Fatalf("flowFixture: columns 0 and 1 hold %d and %d pages, want exactly 51 and 50", len(cols[0]), len(cols[1]))
	}
	tiedAtCut := 0
	for c := range cols {
		ranked := make([]int, 0, len(cols[c]))
		for _, n := range cols[c] {
			ranked = append(ranked, n)
		}
		sort.Sort(sort.Reverse(sort.IntSlice(ranked)))
		if len(ranked) > database.JourneyFlowTopPages && ranked[database.JourneyFlowTopPages-1] == ranked[database.JourneyFlowTopPages] {
			tiedAtCut++
		}
	}
	if tiedAtCut < 2 {
		t.Fatalf("flowFixture: %d columns have a tie straddling the 50th place, want at least 2", tiedAtCut)
	}
	undrawn := 0
	for _, r := range rows {
		if r.StepIndex == 5 {
			undrawn += r.SessionCount
		}
	}
	if undrawn == 0 {
		t.Fatal("flowFixture: no session reaches hop 5, so depth 6's undrawn hop proves nothing")
	}
	for _, r := range rows {
		if r.FromPath == "/single-only" || r.ToPath == "/single-only" || strings.Contains(r.FromPath, "old-") || strings.Contains(r.FromPath, "tomb") {
			t.Fatalf("flowFixture: %q reached the unbounded rows", r.FromPath)
		}
	}
	flow := oracleFlow(t, rows, 6)
	otherToOther := 0
	for _, l := range flow.Links {
		if l.From == database.JourneyFlowOther && l.To == database.JourneyFlowOther {
			otherToOther += l.Sessions
		}
	}
	if otherToOther == 0 {
		t.Fatalf("flowFixture: no (other)→(other) link at K=50\n%s", fmtFlow(flow))
	}
}

// ─── The tests ────────────────────────────────────────────────────────────────────────────────

// MUTATION CHECKS (each alone, restored after): the oracle's links in another order than the
// response's, or its tie-break by path reversed → every comparison with a tie or two links fails;
// the oracle ignoring the entry page → the totals check fails (a total larger than the hop-0 sum).
func TestCHJourneyFlowEqualsTheOracle(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ch := setupJourneysCH(t)
	stopJourneyPointerMerges(t)
	sites, dstDay, dstDaySessions, flowSiteID := setupFlowSites(t, c, ch)
	assertFlowFixtureShape(t, c, sites[len(sites)-1])

	nonEmpty, cut, onePage, onePageOutside := 0, 0, 0, 0
	for _, s := range sites {
		eachFlowCase(t, c, ch, s, func(t *testing.T, fc flowCase) {
			// PUL-85: the visits that saw one page, by page, are compared with the rest of the flow
			// (EntryOnly, EntryOnlyOther); count the cases that hold some, so the comparison is not vacuous.
			for _, n := range fc.ch.EntryOnly {
				if n > 0 {
					onePage++
					break
				}
			}
			if fc.ch.EntryOnlyOther > 0 {
				onePageOutside++
			}
			if !reflect.DeepEqual(fc.oracle, fc.ch) {
				t.Errorf("%s / %s: flows differ\noracle:\n%sclickhouse:\n%s", s.name, fc.name, fmtFlow(fc.oracle), fmtFlow(fc.ch))
				return
			}
			fc.name = s.name + " / " + fc.name
			checkFlowTotalsExact(t, fc)
			if fc.ch.TotalSessions > 0 {
				nonEmpty++
			}
			for _, col := range fc.ch.Columns {
				if col.OtherPages > 0 {
					cut++
					break
				}
			}
		})
	}
	t.Logf("%d comparisons with sessions, %d with a column cut at %d", nonEmpty, cut, database.JourneyFlowTopPages)
	t.Logf("%d comparisons with one-page visits on a top page, %d with some outside the top", onePage, onePageOutside)
	if onePage == 0 || onePageOutside == 0 {
		t.Fatalf("one-page visits on a top page in %d comparisons, outside it in %d: the fixtures are not exercising EntryOnly", onePage, onePageOutside)
	}
	if nonEmpty < 200 || cut < 15 { // measured: 208 and 15
		t.Fatalf("only %d comparisons had sessions and %d had a cut; the fixtures are not exercising the bound", nonEmpty, cut)
	}

	// The DST day alone (23 hours, Europe/Brussels): exactly that day's sessions with a transition
	// — the range's calendar dates are taken in the site's own location.
	flow, err := ch.reader.JourneyFlowCH(context.Background(), flowSiteID, dstDay, endOfDay(dstDay), 4, "", database.PageFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if flow.TotalSessions != dstDaySessions {
		t.Fatalf("the DST day reads %d sessions, want the %d written to it", flow.TotalSessions, dstDaySessions)
	}
}

func TestJourneyFlowRedrawsTodaysChartAtEveryPathsRung(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ch := setupJourneysCH(t)
	stopJourneyPointerMerges(t)
	sites, _, _, _ := setupFlowSites(t, c, ch)

	compared := 0
	for _, s := range sites {
		eachFlowCase(t, c, ch, s, func(t *testing.T, fc flowCase) {
			for _, p := range []int{5, 10, 20, 50} {
				wantCols := aggregateJourney(fc.unbounded, fc.depth, p)
				wantLinks := buildLinks(fc.unbounded, wantCols)
				gotCols, gotLinks := resliceFlow(fc.ch, p)
				if !reflect.DeepEqual(gotCols, wantCols) {
					t.Errorf("%s / %s / Paths %d: columns differ\ngot  %+v\nwant %+v", s.name, fc.name, p, gotCols, wantCols)
				}
				if !reflect.DeepEqual(gotLinks, wantLinks) && (len(gotLinks) > 0 || len(wantLinks) > 0) {
					t.Errorf("%s / %s / Paths %d: links differ\ngot  %v\nwant %v", s.name, fc.name, p, gotLinks, wantLinks)
				}
				if len(wantCols) > 0 {
					compared++
				}
			}
		})
	}
	t.Logf("%d non-empty rung comparisons", compared)
	if compared < 400 {
		t.Fatalf("only %d non-empty rung comparisons; the fixtures are not exercising the chart", compared)
	}
}
