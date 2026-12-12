package daystate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
)

// Builder runs the per-day build (§4.1 Builder steps 1-4) against a pooled ClickHouse
// connection. It owns no scheduling: callers (the eventual `cmd/pulse-daystate` daemon, or a
// test) decide WHICH (site, day)s are stale and in what tier, then call BuildChunk once per
// Chunk PlanChunks produced.
type Builder struct {
	DB *sql.DB
}

// NewBuilder wraps an already-open *sql.DB (a clickhouse-go stdlib pool scoped to the `pulse`
// database, e.g. the one a `pulse_daystate` ClickHouse user's credentials would open) — this
// package creates no connection of its own, the same division of labour chdash.Client's own
// Open/NewClient keeps.
func NewBuilder(db *sql.DB) *Builder { return &Builder{DB: db} }

// NanosecondDomainFloor separates the two lsn domains a built_lsn or a dirty marker can be in: a WAL
// LSN written by pulse-cdc (~1.5e12 on 11-10-2026, growing by the WAL volume, far from 1e15 for
// decades) and a nanosecond instant written after the ingest cut (~1.76e18). Phase 4 step 7, design
// §4A.9 item 1.
const NanosecondDomainFloor uint64 = 1_000_000_000_000_000

// BuiltInNanosecondDomain reports whether a day was built at an ingest watermark (after the cut)
// rather than at a CDC LSN.
func BuiltInNanosecondDomain(builtLSN uint64) bool { return builtLSN >= NanosecondDomainFloor }

// IngestWatermarkTarget is the ingest_state target the builder builds against after the cut: the
// lane that writes pulse.events (ingestch.TargetEvents).
const IngestWatermarkTarget = "events"

// ingestStateFreshness is chdash.IngestStateFreshness: a pod whose newest row is older stops
// counting.
const ingestStateFreshness = 30 * time.Second

// ErrNoLiveIngestWriter is IngestWatermark's answer when no ingest pod is live: nothing can be built
// against, so the builder waits.
var ErrNoLiveIngestWriter = errors.New("daystate: no live ingest writer in pulse.ingest_state")

// IngestWatermark is the builder's watermark (Phase 4 step 7, design §4A.9 item 3; the only one since
// pulse-cdc's retirement, §4A.15): min(acked_through) over the live ingest pods whose newest row is
// fresh — the query chdash's readers use — returned as an (lsn, commit time) pair: lsn = acked_through in
// nanoseconds, commitTime = acked_through. Every batch with a version at or below it is in
// ClickHouse, and a dirty marker's lsn is its batch's version, so a day built at this lsn has seen
// every row whose marker it is at or above. The first build of each day after the cut rebuilds it
// once (a nanosecond marker is above any LSN), which is correct. It needs SELECT on
// pulse.ingest_state for the builder's ClickHouse user.
func IngestWatermark(ctx context.Context, db *sql.DB) (lsn uint64, commitTime time.Time, err error) {
	var live uint64
	var acked time.Time
	row := db.QueryRowContext(ctx, `SELECT countIf(live = 1 AND fresh), minIf(acked_through, live = 1 AND fresh)
  FROM (SELECT argMax(acked_through, updated_at) AS acked_through,
               argMax(live, updated_at)          AS live,
               max(updated_at) >= now64(9, 'UTC') - toIntervalMillisecond({fresh_ms:UInt32}) AS fresh
          FROM pulse.ingest_state
         WHERE target = {target:String}
         GROUP BY pod)`,
		chdriver.Named("target", IngestWatermarkTarget),
		chdriver.Named("fresh_ms", uint32(ingestStateFreshness.Milliseconds())))
	if err := row.Scan(&live, &acked); err != nil {
		return 0, time.Time{}, fmt.Errorf("daystate: read ingest watermark: %w", err)
	}
	if live == 0 {
		return 0, time.Time{}, ErrNoLiveIngestWriter
	}
	acked = acked.UTC()
	return uint64(acked.UnixNano()), acked, nil
}

// BuildChunkInput is one chunk's worth of work (chunk.go's own Chunk, plus the context a build
// needs that chunking itself does not carry).
type BuildChunkInput struct {
	SiteID string
	// TZ is the site's CURRENT configured IANA timezone name, stored verbatim in ds_meta.tz —
	// the read-side C3 eligibility check (design §2.1) compares this string, byte for byte,
	// against the site's live setting, so it must be exactly what site.Timezone holds, never a
	// normalised or re-formatted copy.
	TZ  string
	Loc *time.Location // must be the *time.Location TZ names — caller's responsibility (mirrors how every other site-local-day computation in this codebase is given both together)
	// Days are the site-local midnights (each already in Loc) to build in this one statement
	// group — chunk.go's Chunk.Days, unchanged.
	Days []time.Time
	Tier Tier
	// BuiltLSN/BuiltCommitTime are the watermark read BEFORE this build's setup stages run
	// (§4.2's soundness argument: every commit at or below BuiltLSN is visible in what the scan
	// reads). Call Watermark immediately before BuildChunk, on the SAME *sql.DB — a caller that
	// reads it any earlier risks building against an older FINAL state than the LSN it records.
	BuiltLSN        uint64
	BuiltCommitTime time.Time
}

// DayResult is one built day's recorded metadata, mirroring the ds_meta row BuildChunk wrote for
// it — returned so a caller (a scheduler, a test) can log/assert without a second read of
// ds_meta.
type DayResult struct {
	Day                        time.Time
	Generation                 uint64
	CrossingPrev, CrossingNext uint32
	RowCount                   uint64
}

// BuildChunkResult is BuildChunk's full outcome.
type BuildChunkResult struct {
	Generation uint64
	Days       []DayResult
}

// BuildChunk runs the setup stages once over the chunk's whole [min day start, max day end)
// range, then the per-table INSERT ... SELECT statements once each (every statement's own `day
// IN {days}` filter confines its output to exactly in.Days, even if the chunk's scan range
// happens to span a day not in that list — see chunk.go's PlanChunks doc comment on why a
// non-contiguous chunk is correct, just not maximally efficient), then writes one ds_meta row
// per day LAST, after every other table's rows for this generation are already committed —
// §4.1 step 4's atomicity: a reader that joins against ds_meta can never observe a generation
// whose other tables are only partially written, because ds_meta for that generation does not
// exist until this function's final statement succeeds.
//
// Runs on ONE pinned *sql.Conn for the whole chunk (TEMPORARY TABLEs are connection-scoped, the
// same discipline GetDashboardCH's own setup-stage sequence requires) — acquired here, released
// on return. Idempotent on retry: a crash between the setup stages and the LAST ds_meta write
// leaves extra, simply-superseded rows in the per-table history (never read, because no ds_meta
// row names their generation) and DOES leave the temporary tables dropped (the deferred cleanup
// runs even on error) — a retry with a NEW generation (NewGeneration() is called once per
// BuildChunk call, never reused across retries) is always safe to run again.
func (b *Builder) BuildChunk(ctx context.Context, in BuildChunkInput) (BuildChunkResult, error) {
	if len(in.Days) == 0 {
		return BuildChunkResult{}, fmt.Errorf("daystate: BuildChunk: no days")
	}
	if in.Loc == nil {
		return BuildChunkResult{}, fmt.Errorf("daystate: BuildChunk: nil Loc")
	}

	conn, err := b.DB.Conn(ctx)
	if err != nil {
		return BuildChunkResult{}, fmt.Errorf("daystate: acquire connection: %w", err)
	}
	defer conn.Close()

	// Undo a previous borrower's leftovers first (a panic, a cancelled request) — the same
	// before-AND-after discipline TodaySinglePassClickHouseDropSQL documents.
	for _, stmt := range DropTemporaryTablesSQL() {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return BuildChunkResult{}, fmt.Errorf("daystate: pre-drop %q: %w", firstLine(stmt), err)
		}
	}
	defer func() {
		for _, stmt := range DropTemporaryTablesSQL() {
			_, _ = conn.ExecContext(ctx, stmt)
		}
	}()

	chunkStart, chunkEnd := dayBounds(in.Days[0], in.Loc)
	for _, d := range in.Days[1:] {
		s, e := dayBounds(d, in.Loc)
		if s.Before(chunkStart) {
			chunkStart = s
		}
		if e.After(chunkEnd) {
			chunkEnd = e
		}
	}

	// daysParam binds {days:Array(Date)} as ISO date STRINGS, deliberately never []time.Time —
	// clickhouse-go's query-parameter formatter renders a time.Time array element as quoted
	// EPOCH SECONDS text (its top-level `Named` contract: "query parameters send it as epoch
	// seconds"), and the server's `Array(Date)` literal parser rejects that text outright
	// (`Cannot parse input: expected '\'' before …`, measured directly against 25.8.33.6) — a
	// bare date string is the one representation both sides agree on.
	daysParam := DateStrings(in.Days)

	setupParams := []any{
		chdriver.Named("site_id", in.SiteID),
		chdriver.Named("chunk_start", chunkStart.UTC()),
		chdriver.Named("chunk_end", chunkEnd.UTC()),
		chdriver.Named("tz", in.TZ),
	}
	for _, stmt := range SetupSQL() {
		if _, err := conn.ExecContext(ctx, stmt, setupParams...); err != nil {
			return BuildChunkResult{}, fmt.Errorf("daystate: setup stage %q: %w", firstLine(stmt), err)
		}
	}

	generation := NewGeneration()
	builtAt := time.Now().UTC()

	insertParams := []any{
		chdriver.Named("site_id", in.SiteID),
		chdriver.Named("generation", generation),
		chdriver.Named("days", daysParam),
		chdriver.Named("built_at", builtAt),
	}
	inserts := []string{
		InsertTotalSQL(in.Tier),
		InsertBucketSQL(in.Tier),
		InsertDimSQL(in.Tier),
		InsertPathSQL(in.Tier),
		InsertPageSQL(in.Tier),
		InsertCampaignSQL(in.Tier),
		InsertGoalSQL(in.Tier),
	}
	for _, stmt := range inserts {
		if _, err := conn.ExecContext(ctx, stmt, insertParams...); err != nil {
			return BuildChunkResult{}, fmt.Errorf("daystate: insert stage %q: %w", firstLine(stmt), err)
		}
	}

	// The Visitors surface's visits (visit_sql.go), for every day already CLOSED at builtAt — the
	// SAME instant ds_meta.built_at records below, so a reader decides "this generation carries the
	// day's visits" from built_at >= the day's end with no second flag (chdash.VisitorStatePin).
	// Before the ds_meta writes, like every other table: a generation is never visible half-built.
	for _, day := range in.Days {
		dStart, dEnd := dayBounds(day, in.Loc)
		if dEnd.After(builtAt) {
			continue
		}
		dayParams := []any{
			chdriver.Named("site_id", in.SiteID),
			chdriver.Named("day_start", dStart.UTC()),
			chdriver.Named("day_end", dEnd.UTC()),
			chdriver.Named("day_str", day.Format("2006-01-02")),
			chdriver.Named("vmonth", day.Format("2006-01")),
			chdriver.Named("generation", generation),
			chdriver.Named("built_at", builtAt),
		}
		for _, stmt := range []string{InsertVisitSQL(in.Tier), InsertVisitorSetSQL(in.Tier)} {
			if _, err := conn.ExecContext(ctx, stmt, dayParams...); err != nil {
				return BuildChunkResult{}, fmt.Errorf("daystate: visits for %s: %q: %w", day.Format("2006-01-02"), firstLine(stmt), err)
			}
		}
	}

	results := make([]DayResult, 0, len(in.Days))
	for _, day := range in.Days {
		dStart, dEnd := dayBounds(day, in.Loc)
		pStart, _ := dayBounds(day.AddDate(0, 0, -1), in.Loc)
		_, nEnd := dayBounds(day.AddDate(0, 0, 1), in.Loc)

		var crossingPrev, crossingNext uint32
		row := conn.QueryRowContext(ctx, CrossingCountsSQL(),
			chdriver.Named("site_id", in.SiteID),
			chdriver.Named("day_start", dStart.UTC()),
			chdriver.Named("day_end", dEnd.UTC()),
			chdriver.Named("prev_start", pStart.UTC()),
			chdriver.Named("next_end", nEnd.UTC()),
		)
		if err := row.Scan(&crossingPrev, &crossingNext); err != nil {
			return BuildChunkResult{}, fmt.Errorf("daystate: crossing counts for %s: %w", day, err)
		}

		dayStr := day.Format("2006-01-02")

		var rowCount uint64
		if err := conn.QueryRowContext(ctx,
			fmt.Sprintf("SELECT count(*) FROM %s WHERE day = toDate({day_str:String})", tmpMarks),
			chdriver.Named("day_str", dayStr),
		).Scan(&rowCount); err != nil {
			return BuildChunkResult{}, fmt.Errorf("daystate: row count for %s: %w", day, err)
		}

		if _, err := conn.ExecContext(ctx, InsertMetaSQL(in.Tier),
			chdriver.Named("site_id", in.SiteID),
			chdriver.Named("day_str", dayStr),
			chdriver.Named("generation", generation),
			chdriver.Named("built_lsn", in.BuiltLSN),
			chdriver.Named("built_commit_time", in.BuiltCommitTime.UTC()),
			chdriver.Named("tz", in.TZ),
			chdriver.Named("def_hash", DefHash()),
			chdriver.Named("crossing_prev", crossingPrev),
			chdriver.Named("crossing_next", crossingNext),
			chdriver.Named("row_count", rowCount),
			chdriver.Named("built_at", builtAt),
		); err != nil {
			return BuildChunkResult{}, fmt.Errorf("daystate: meta write for %s: %w", day, err)
		}

		results = append(results, DayResult{
			Day: day, Generation: generation,
			CrossingPrev: crossingPrev, CrossingNext: crossingNext, RowCount: rowCount,
		})
	}

	return BuildChunkResult{Generation: generation, Days: results}, nil
}

// dayBounds returns [this site-local day's midnight, next midnight) in loc, as the pair every
// query above binds — a thin wrapper so every call site spells the same two-line computation
// identically (AddDate, not a bare +24h, so a DST day is 23 or 25 hours exactly as the design
// requires).
func dayBounds(day time.Time, loc *time.Location) (start, end time.Time) {
	start = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	end = start.AddDate(0, 0, 1)
	return start, end
}
