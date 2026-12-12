package daystate

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// DayCandidate is one (site-local day, estimated row count) the scheduler wants rebuilt —
// row count is a CHEAP estimate (design §4.1: "a row budget", generic by row count never by
// site), not the real count a build will touch.
type DayCandidate struct {
	Day         time.Time // the site-local midnight instant (in the site's own *time.Location)
	RowEstimate uint64
}

// Chunk is one group of days PlanChunks decided to build together in a single ev/marks scan —
// §4.1's "one statement emits several days (grouped by day)". A chunk of one day is the ordinary
// case for a large site; several days land in one chunk only when each is cheap.
type Chunk struct {
	Days []time.Time
}

// DefaultRowBudget is the per-chunk row ceiling PlanChunks packs against — comfortably under the
// 1.5e9-byte dashboard query cap at the measured ~1.4 KB/row in a `ch_marks`-shaped temporary
// table (§1.3): 1,000,000 rows is ~1.4 GB, leaving headroom for the builder's own extra columns
// (dstate_nu's per-dimension fan-out) and for a server that is not alone on its node. A caller
// with a different measured per-row cost passes its own budget instead.
const DefaultRowBudget = 1_000_000

// PlanChunks packs candidates (already filtered to the (site, day)s that are actually stale —
// that selection is the scheduler's job, not this function's) into chunks of CALENDAR-CONSECUTIVE
// days whose summed RowEstimate stays at or under rowBudget, in day order. A day at or over the
// budget on its own gets its own singleton chunk (never dropped, never silently truncated — the
// design's own framing is "a site above ~1M rows/day cannot be built per day under the cap without a
// narrower ch_marks", which is a known, separate limitation this function surfaces by producing a
// chunk whose own RowEstimate the caller can see is over budget, not by hiding it).
//
// 🔴 CONSECUTIVE, because a build scans its chunk's whole SPAN (BuildChunk: from the earliest day's
// start to the latest day's end), not just its days. This used to pack largest-first with no regard
// for adjacency, so the busiest site's stale {03-10, 06-10} (425-490 k rows each, summing under the
// 1 M budget) became one chunk that scanned 03-06 October, ~1.85 M raw rows, and failed with code 241
// (would use 1.40 GiB) about 150 times an hour from 14-10-2026 09:00 UTC, keeping four closed days
// stale. A day that is not a candidate (fresh) never sits inside a chunk's span either: a gap ends
// the chunk, so a chunk's span reads exactly the rows that were estimated. Deterministic: candidates
// are walked in day order, so the same input always produces the same chunking.
func PlanChunks(candidates []DayCandidate, rowBudget uint64) []Chunk {
	if rowBudget == 0 {
		rowBudget = DefaultRowBudget
	}
	sorted := make([]DayCandidate, len(candidates))
	copy(sorted, candidates)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Day.Before(sorted[j].Day) })

	var chunks []Chunk
	var cur Chunk
	var curRows uint64
	flush := func() {
		if len(cur.Days) > 0 {
			chunks = append(chunks, cur)
		}
		cur = Chunk{}
		curRows = 0
	}
	for _, c := range sorted {
		if len(cur.Days) > 0 && (!isNextDay(cur.Days[len(cur.Days)-1], c.Day) || curRows+c.RowEstimate > rowBudget) {
			flush()
		}
		cur.Days = append(cur.Days, c.Day)
		curRows += c.RowEstimate
	}
	flush()
	return chunks
}

// isNextDay reports whether b is the calendar day after a (both site-local midnights, a.Location()):
// calendar arithmetic, so a 23- or 25-hour DST day is still one day.
func isNextDay(a, b time.Time) bool {
	y, m, d := a.Date()
	ny, nm, nd := time.Date(y, m, d+1, 0, 0, 0, 0, a.Location()).Date()
	by, bm, bd := b.In(a.Location()).Date()
	return ny == by && nm == bm && nd == bd
}

// EstimateRowCount is a cheap, single `count()` probe of pulse.events for one site-local day —
// the row-count input PlanChunks packs by. It applies the SAME dashboard population guards every
// build and every read uses (`_deleted = 0 AND NOT excluded AND cerberus_verdict_id IS NULL`),
// because an estimate the builder's own row budget is checked against must count the rows the
// build will actually scan, not the table's raw row count — including the held-session anti-join
// (database.HeldSessionsExcludedCH), which the build applies too.
func EstimateRowCount(ctx context.Context, db *sql.DB, siteID string, dayStart, dayEnd time.Time) (uint64, error) {
	var n uint64
	row := db.QueryRowContext(ctx, `
		SELECT count(*) FROM pulse.events FINAL
		WHERE site_id = {site_id:UUID} AND _deleted = 0 AND NOT coalesce(excluded, false)`+database.MarkedRowsExcludedCH("")+database.HeldSessionsExcludedCH("", database.HoldsScopeSite)+`
			AND timestamp >= {start:DateTime64(6)} AND timestamp < {end:DateTime64(6)}`,
		chdriver.Named("site_id", siteID),
		chdriver.Named("start", dayStart.UTC()),
		chdriver.Named("end", dayEnd.UTC()),
	)
	if err := row.Scan(&n); err != nil {
		return 0, fmt.Errorf("daystate: estimate row count: %w", err)
	}
	return n, nil
}
