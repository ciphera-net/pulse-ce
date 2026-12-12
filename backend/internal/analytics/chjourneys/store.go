// Package chjourneys holds the Journeys tab's tables on ClickHouse (PUL-17, Phase 2 of
// an internal note): their DDL
// (schema.sql), the writer every Journeys producer goes through (Store), and the read statements
// internal/analytics/chdash runs against them (read_sql.go).
//
// These tables are the ONLY store of a site's Journeys: the Postgres session_flows /
// path_transitions they were copied from were retired on 11-10-2026 (migration 235 drops them).
// internal/journeys computes a site-local day with database.ComputeJourneyDay and writes it here
// through Store.WriteDay, inside the Postgres transaction that then records the day complete in
// journey_day_state (database.CommitFlowDay / ReplaceFlowDay), holding the site's Journeys lock
// (internal/database/journeys_lock.go). A day this store refuses is not recorded complete: the
// producer returns the error and the next hourly cycle offers the same day again — see
// internal/journeys/chwrite.go.
//
// Design + as-built: an internal note
package chjourneys

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/database"
)

//go:embed schema.sql
var schemaSQL string

// Schema returns the embedded DDL text (tests apply it with their own writer connection).
func Schema() string { return schemaSQL }

// Writer is what the Journeys producer (internal/journeys), the reset handler (internal/api) and
// the retention purger (internal/retention) need from the ClickHouse side. *Store implements it;
// a test installs a fake to prove an ordering or a failure path without a server.
type Writer interface {
	// WriteDay makes the (site, day)'s live Journeys exactly flows + transitions. An empty day
	// (no flows and no transitions) is written as a tombstone, so it reads as a day with no rows.
	WriteDay(ctx context.Context, siteID string, day time.Time, flows []database.SessionFlowRecord, transitions map[database.TransitionKey]int) error
	// ResetSite tombstones every live day of the site (the Journeys module of a site data reset).
	ResetSite(ctx context.Context, siteID string) error
	// PurgeRetention deletes every row of the site for days before cutoffDay.
	PurgeRetention(ctx context.Context, siteID string, cutoffDay time.Time) (uint64, error)
	// GCSuperseded deletes data rows no live pointer names any more (superseded or tombstoned).
	GCSuperseded(ctx context.Context) (uint64, error)
	// SiteIDs lists every site that has a Journeys pointer row at all.
	SiteIDs(ctx context.Context) ([]string, error)
	// PurgeSite deletes every row of a site (one whose `sites` row no longer exists).
	PurgeSite(ctx context.Context, siteID string) (uint64, error)
}

var (
	writerMu sync.RWMutex
	writer   Writer
)

// SetWriter installs the process's Journeys writer (cmd/server at boot, when the journeys writer
// identity is configured). nil uninstalls: Journeys are then stored nowhere — the producer does not
// run (cmd/server starts it only with a writer), a rebuild skips, a day write is refused — which is
// the state of a deployment with no CLICKHOUSE_WRITER_USERNAME (staging, local development).
// CH_READ_JOURNEYS_READ must then be off, and on whenever a writer is installed
// (RequireReadsMatchWriter).
func SetWriter(w Writer) {
	writerMu.Lock()
	writer = w
	writerMu.Unlock()
}

// CurrentWriter returns the installed writer, or nil when none is.
func CurrentWriter() Writer {
	writerMu.RLock()
	defer writerMu.RUnlock()
	return writer
}

// RequireReadsMatchWriter refuses a Journeys read surface (CH_READ_JOURNEYS_READ, its resolved
// mode as text: "off", "shadow" or "on") that does not match the writer. cmd/server exits on the
// error.
//
//   - Not off with no writer installed: the journey_* tables would be a copy nobody updates, and
//     "on" would serve it with no error at all — stale Journeys that look current.
//   - Not on with a writer installed: the journey_* tables are the only store of Journeys, so a
//     read that is not served by ClickHouse has no other implementation (its Postgres leaf is
//     database.ErrJourneysNotOnPostgres). Turning the surface off is not a rollback any more; it is
//     an outage of the Journeys tab, refused here rather than discovered there.
func RequireReadsMatchWriter(readMode string, w Writer) error {
	off := readMode == "" || readMode == "off"
	switch {
	case w == nil && !off:
		return fmt.Errorf("CH_READ_JOURNEYS_READ=%s but CLICKHOUSE_WRITER_USERNAME is unset: the journey_* tables would have no writer", readMode)
	case w != nil && readMode != "on":
		return fmt.Errorf("CH_READ_JOURNEYS_READ=%q while the journeys writer is installed: Journeys are stored on ClickHouse only, so their reads have no other implementation; it must be on", readMode)
	}
	return nil
}

// Config is the writer's connection configuration: pulse-backend's ClickHouse write identity
// (config.Load's CLICKHOUSE_WRITER_USERNAME / CLICKHOUSE_WRITER_PASSWORD) on the server's own
// CLICKHOUSE_ADDR and CLICKHOUSE_DATABASE.
type Config struct {
	Addr                         []string
	Database, Username, Password string
	DialTimeout                  time.Duration
}

// Store is the writer: a native-protocol connection as pulse-backend's ClickHouse write identity,
// whose grant on these tables is SELECT, INSERT, CREATE TABLE and ALTER DELETE ON pulse.journey_*
// (the four statement kinds this file sends; CI's cdc-test.yml creates the user with exactly that
// grant and runs the store tests as it). It is NOT the dashboard engine's connection
// (pulse_dashboard is readonly=2: ClickHouse refuses INSERT and DDL to it whatever is granted) and
// never runs a read a request is waiting on.
type Store struct {
	conn chdriver.Conn

	// schemaMu/schemaApplied make every write ensure the tables exist first, once per process:
	// cmd/server applies the schema at boot, but a boot while ClickHouse is down must not leave
	// the process writing to tables that were never created until its next restart.
	schemaMu      sync.Mutex
	schemaApplied bool

	// Test seams (set only by export_test.go): beforePointer runs between a write's data rows and
	// its pointer, the window an in-flight generation is unpublished; beforeDelete runs before each
	// table's delete and may fail it; maxWriteAge overrides writeAgeLimit.
	beforePointer func()
	beforeDelete  func(table string) error
	maxWriteAge   time.Duration
}

// Open builds the connection pool without contacting ClickHouse (clickhouse-go dials lazily), so
// a writer opened while ClickHouse is down starts working when it is back; until then every write
// fails and the producer retries the day on its next cycle.
func Open(cfg Config) (*Store, error) {
	dial := cfg.DialTimeout
	if dial <= 0 {
		dial = 5 * time.Second
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:        cfg.Addr,
		Auth:        clickhouse.Auth{Database: cfg.Database, Username: cfg.Username, Password: cfg.Password},
		DialTimeout: dial,
		// A handful of writers at most: the forward aggregator runs up to 10 site queues at once
		// (internal/journeys maxWorkers), a rebuild and the daily retention pass add one each.
		MaxOpenConns: 6,
		MaxIdleConns: 2,
		// 🔴 The same reason internal/cdc's connection turns it off: the query condition cache is
		// keyed on the literal query text, and every statement here binds a different site and
		// day, so it can only miss and grow (measured 1.4 GiB of untracked memory on 03-10-2026).
		Settings: clickhouse.Settings{"use_query_condition_cache": 0},
	})
	if err != nil {
		return nil, fmt.Errorf("chjourneys: open: %w", err)
	}
	return &Store{conn: conn}, nil
}

// NewStore wraps an already-open connection (tests).
func NewStore(conn chdriver.Conn) *Store { return &Store{conn: conn} }

// Close releases the pool.
func (s *Store) Close() error { return s.conn.Close() }

// ApplySchema runs schema.sql's statements in order. Every one is CREATE TABLE IF NOT EXISTS, so
// it is safe on every boot of every replica; two replicas booting together race harmlessly.
func (s *Store) ApplySchema(ctx context.Context) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	for _, stmt := range splitSQLStatements(schemaSQL) {
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("chjourneys: apply schema statement %q: %w", firstLine(stmt), err)
		}
	}
	s.schemaApplied = true
	return nil
}

// ensureSchema applies the schema if this process has not yet done so successfully.
func (s *Store) ensureSchema(ctx context.Context) error {
	s.schemaMu.Lock()
	applied := s.schemaApplied
	s.schemaMu.Unlock()
	if applied {
		return nil
	}
	return s.ApplySchema(ctx)
}

// FlowRow is one journey_flows row. DurationSeconds is a pointer because the column is nullable.
type FlowRow struct {
	SessionID       string
	PageSequence    []string
	EntryPath       string
	ExitPath        string
	Pageviews       int
	DurationSeconds *float64
	Referrer        *string
	Country         *string
	DeviceType      *string
}

// TransitionRow is one journey_transitions row.
type TransitionRow struct {
	FromPath     string
	ToPath       string
	StepIndex    int
	SessionCount int
}

// DayRows is one (site, day) to write.
type DayRows struct {
	SiteID      string
	Day         time.Time // only its calendar date, read in its own location, is used
	Flows       []FlowRow
	Transitions []TransitionRow
}

// WriteDay implements Writer for the producer: the computed day written as a new generation that
// outranks whatever the day held.
func (s *Store) WriteDay(ctx context.Context, siteID string, day time.Time, flows []database.SessionFlowRecord, transitions map[database.TransitionKey]int) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows := DayRows{SiteID: siteID, Day: day, Flows: make([]FlowRow, len(flows)), Transitions: make([]TransitionRow, 0, len(transitions))}
	for i, f := range flows {
		d := f.DurationSeconds
		rows.Flows[i] = FlowRow{
			SessionID: f.SessionID, PageSequence: f.PageSequence, EntryPath: f.EntryPath, ExitPath: f.ExitPath,
			Pageviews: f.Pageviews, DurationSeconds: &d, Referrer: f.Referrer, Country: f.Country, DeviceType: f.DeviceType,
		}
	}
	for k, n := range transitions {
		rows.Transitions = append(rows.Transitions, TransitionRow{FromPath: k.FromPath, ToPath: k.ToPath, StepIndex: k.StepIndex, SessionCount: n})
	}
	_, err := s.WriteDayRows(ctx, rows)
	return err
}

// WriteDayRows writes one (site, day) as a new generation and returns it: the data rows first,
// then the journey_days pointer naming them — LAST, so a reader that pins the pointer before
// reading data (chdash's journey reads all do) never sees a generation that is only partly
// written. A failure part-way leaves data rows no pointer names: invisible to every reader, and
// removed by GCSuperseded once a later write of the day goes live.
//
// Version. The pointer's version is max(now, the day's newest stored version + 1): the newest write
// always wins, whatever the clocks of the replicas that made the two writes say. (The one-time copy
// of the Postgres history, which stamped each day with its Postgres completion instant instead,
// was deleted with the Postgres tables; the tests stamp a version through writeDayRows directly.)
func (s *Store) WriteDayRows(ctx context.Context, r DayRows) (uint64, error) {
	return s.writeDayRows(ctx, r, 0)
}

// writeDayRows is WriteDayRows with givenVersion, when non-zero, used as the pointer's version AS
// GIVEN (export_test.go: a replica clock ahead, for the tests that prove the live writer still
// outranks it).
func (s *Store) writeDayRows(ctx context.Context, r DayRows, givenVersion uint64) (uint64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return 0, err
	}
	day := calendarDay(r.Day)
	generation := NewGeneration()
	version := givenVersion
	if version == 0 {
		newest, err := s.newestVersion(ctx, r.SiteID, day)
		if err != nil {
			return 0, err
		}
		version = generation
		if newest >= version {
			version = newest + 1
		}
	}

	for start := 0; start < len(r.Flows); start += writeBatchRows {
		chunk := r.Flows[start:min(start+writeBatchRows, len(r.Flows))]
		batch, err := s.conn.PrepareBatch(ctx, `INSERT INTO journey_flows (site_id, flow_date, generation, session_id, page_sequence,
			entry_path, exit_path, pageviews, duration_seconds, referrer, country, device_type)`)
		if err != nil {
			return 0, fmt.Errorf("chjourneys: write day: prepare flows: %w", err)
		}
		for _, f := range chunk {
			seq := f.PageSequence
			if seq == nil {
				seq = []string{}
			}
			if err := batch.Append(r.SiteID, day, generation, f.SessionID, seq, f.EntryPath, f.ExitPath,
				uint32(f.Pageviews), f.DurationSeconds, f.Referrer, f.Country, f.DeviceType); err != nil {
				_ = batch.Abort()
				return 0, fmt.Errorf("chjourneys: write day: append flow: %w", err)
			}
		}
		if err := batch.Send(); err != nil {
			return 0, fmt.Errorf("chjourneys: write day: send flows: %w", err)
		}
	}

	for start := 0; start < len(r.Transitions); start += writeBatchRows {
		chunk := r.Transitions[start:min(start+writeBatchRows, len(r.Transitions))]
		batch, err := s.conn.PrepareBatch(ctx, `INSERT INTO journey_transitions (site_id, transition_date, generation, step_index,
			from_path, to_path, session_count)`)
		if err != nil {
			return 0, fmt.Errorf("chjourneys: write day: prepare transitions: %w", err)
		}
		for _, t := range chunk {
			if t.StepIndex < 0 || t.StepIndex > 255 {
				_ = batch.Abort()
				return 0, fmt.Errorf("chjourneys: write day: step_index %d outside UInt8", t.StepIndex)
			}
			if err := batch.Append(r.SiteID, day, generation, uint8(t.StepIndex), t.FromPath, t.ToPath, uint32(t.SessionCount)); err != nil {
				_ = batch.Abort()
				return 0, fmt.Errorf("chjourneys: write day: append transition: %w", err)
			}
		}
		if err := batch.Send(); err != nil {
			return 0, fmt.Errorf("chjourneys: write day: send transitions: %w", err)
		}
	}

	if s.beforePointer != nil {
		s.beforePointer()
	}
	// 🔴 Publish only a generation GCSuperseded cannot have touched. GC spares a generation whose
	// write started less than GCSupersededGrace ago (its id IS that instant), so a write that has
	// been running longer than writeAgeLimit — half the grace, the other half being margin for the
	// clocks of the pod that minted the id and the server GC compares it against — may have had
	// rows deleted under it. Publishing it would put a day live short of rows. Refusing costs one
	// retry: the error reaches the producer before it records the day complete, so the day stays due.
	if age := time.Since(time.UnixMicro(int64(generation))); age > s.writeAgeLimit() {
		return 0, fmt.Errorf("chjourneys: write day: %s of %s took %s, longer than the %s a generation may stay unpublished; not publishing it",
			r.SiteID, day.Format(dayLayout), age.Round(time.Millisecond), s.writeAgeLimit())
	}

	var deleted uint8
	if len(r.Flows) == 0 && len(r.Transitions) == 0 {
		deleted = 1
	}
	if err := s.insertPointers(ctx, []pointerRow{{
		siteID: r.SiteID, day: day, generation: generation, version: version, deleted: deleted,
		sessions: uint32(len(r.Flows)), transitions: uint32(len(r.Transitions)),
	}}); err != nil {
		return 0, err
	}
	return generation, nil
}

// writeBatchRows bounds one INSERT. The production writer user (pulse_backend_writer) is capped at
// 1e8 bytes per query AND per user, and that per-user budget is shared by every write it has in
// flight (several sites' days, the page_daily writer). Measured on 25.8.33.6 (10-10-2026), the
// largest site's largest day (185,000 flows, 78,000 transitions) under exactly those caps, peak
// server memory of one insert:
//
//	rows per insert   flows      transitions   whole day
//	all at once       179 MiB    56 MiB        —  (09-10, uncapped: over the cap)
//	50,000            73 MiB     26 MiB        —  (09-10, uncapped)
//	20,000            51.6 MiB   14.6 MiB      0.53 s
//	10,000            11.9 MiB   8.5 MiB       0.54 s
//	5,000             9.3 MiB    5.9 MiB       0.87 s
//	2,000             6.0 MiB    4.6 MiB       6.5 s (93 + 39 inserts, each a part)
//
// Memory is not proportional to rows: it jumps between 10,000 and 20,000. 10,000 keeps one insert
// near an eighth of the cap at no cost in time. Several inserts per generation cost nothing in
// correctness — rows are invisible until the pointer names their generation.
const writeBatchRows = 10000

// writeAgeLimit is how long a write may run, from minting its generation to publishing its
// pointer (WriteDayRows refuses to publish after it): half of GCSupersededGrace.
func (s *Store) writeAgeLimit() time.Duration {
	if s.maxWriteAge > 0 {
		return s.maxWriteAge
	}
	return GCSupersededGrace / 2
}

type pointerRow struct {
	siteID      string
	day         time.Time
	generation  uint64
	version     uint64
	deleted     uint8
	sessions    uint32
	transitions uint32
}

func (s *Store) insertPointers(ctx context.Context, rows []pointerRow) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := s.conn.PrepareBatch(ctx, `INSERT INTO journey_days (site_id, day, generation, version, deleted, sessions, transitions, written_at)`)
	if err != nil {
		return fmt.Errorf("chjourneys: prepare day pointer: %w", err)
	}
	now := time.Now().UTC()
	for _, p := range rows {
		if err := batch.Append(p.siteID, p.day, p.generation, p.version, p.deleted, p.sessions, p.transitions, now); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("chjourneys: append day pointer: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("chjourneys: send day pointer: %w", err)
	}
	return nil
}

// newestVersion is the highest pointer version stored for (site, day), 0 when none. A plain max
// over every row (not FINAL): the newest version is the same with or without the merge.
func (s *Store) newestVersion(ctx context.Context, siteID string, day time.Time) (uint64, error) {
	var v uint64
	if err := s.conn.QueryRow(ctx, `SELECT max(version) FROM journey_days WHERE site_id = {site_id:UUID} AND day = {day:Date}`,
		clickhouse.Named("site_id", siteID), clickhouse.Named("day", day.Format(dayLayout))).Scan(&v); err != nil {
		return 0, fmt.Errorf("chjourneys: newest version: %w", err)
	}
	return v, nil
}

// ResetSite tombstones every live day of the site — the Journeys module of a site data reset
// (database.ResetSiteData's ResetModuleJourneys), run BEFORE the Postgres transaction by the
// handler, so a reset ClickHouse refused fails the request instead of leaving data the person
// asked to delete readable here. Each tombstone outranks the day's newest stored version, so it
// cannot lose to a write a skewed replica clock stamped later. The data rows go physically at the
// next GCSuperseded pass, ten minutes after the tombstones at the earliest.
func (s *Store) ResetSite(ctx context.Context, siteID string) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return err
	}
	rows, err := s.conn.Query(ctx, `SELECT day, max(version) FROM journey_days WHERE site_id = {site_id:UUID} GROUP BY day`,
		clickhouse.Named("site_id", siteID))
	if err != nil {
		return fmt.Errorf("chjourneys: reset site: list days: %w", err)
	}
	var tombstones []pointerRow
	for rows.Next() {
		var (
			day     time.Time
			newest  uint64
			version = NewGeneration()
		)
		if err := rows.Scan(&day, &newest); err != nil {
			rows.Close()
			return fmt.Errorf("chjourneys: reset site: scan: %w", err)
		}
		if newest >= version {
			version = newest + 1
		}
		tombstones = append(tombstones, pointerRow{siteID: siteID, day: calendarDay(day), generation: version, version: version, deleted: 1})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("chjourneys: reset site: %w", err)
	}
	rows.Close()
	return s.insertPointers(ctx, tombstones)
}

// PurgeRetention deletes the site's rows for every day before cutoffDay from all three tables —
// the retention purger's journey step (cutoffDay is the retention cutoff instant; its calendar
// date, in its own location, is the bound, as the retired Postgres step's DATE comparison had it). Pointers first, so a day stops
// being readable before its data goes; a crash between the statements leaves data no pointer
// names, which the next pass deletes. Synchronous (mutations_sync = 1) like day-state's
// PurgeSiteRetention, and a statement whose count is zero is never sent: a mutation rewrites every
// part it touches, and most days most sites have nothing to purge.
func (s *Store) PurgeRetention(ctx context.Context, siteID string, cutoffDay time.Time) (uint64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return 0, err
	}
	cutoff := calendarDay(cutoffDay).Format(dayLayout)
	var total uint64
	for _, t := range []struct{ table, dayCol string }{
		{"journey_days", "day"}, {"journey_flows", "flow_date"}, {"journey_transitions", "transition_date"},
	} {
		where := fmt.Sprintf(`site_id = {site_id:UUID} AND %s < {cutoff:Date}`, t.dayCol)
		n, err := s.deleteWithCount(ctx, t.table, where, clickhouse.Named("site_id", siteID), clickhouse.Named("cutoff", cutoff))
		if err != nil {
			return total, fmt.Errorf("chjourneys: purge retention: %w", err)
		}
		total += n
	}
	return total, nil
}

// PurgeSite deletes every row of a site — one the retention purger found has no `sites` row any
// more (a permanently deleted site, an erased account, a deleted organisation: these tables have no
// foreign key to `sites`, so nothing else removes them).
//
// Data tables first, the pointer table LAST, and SiteIDs discovers sites from all three tables:
// a pass that fails part-way leaves rows SiteIDs still finds, so the next daily pass retries the
// site instead of leaving its remaining rows behind for good.
func (s *Store) PurgeSite(ctx context.Context, siteID string) (uint64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return 0, err
	}
	var total uint64
	for _, table := range []string{"journey_flows", "journey_transitions", "journey_days"} {
		n, err := s.deleteWithCount(ctx, table, `site_id = {site_id:UUID}`, clickhouse.Named("site_id", siteID))
		if err != nil {
			return total, fmt.Errorf("chjourneys: purge site: %w", err)
		}
		total += n
	}
	return total, nil
}

// SiteIDs lists every site with a row in ANY of the three tables, not only journey_days: data rows
// can outlive their site's pointers (a write that died before its pointer, a PurgeSite that failed
// part-way), and a site found only through its pointers would keep those rows forever. site_id
// leads every table's sorting key, so each DISTINCT reads one column in key order.
func (s *Store) SiteIDs(ctx context.Context) ([]string, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return nil, err
	}
	rows, err := s.conn.Query(ctx, `
		SELECT DISTINCT toString(site_id) FROM (
			SELECT DISTINCT site_id FROM journey_days
			UNION ALL SELECT DISTINCT site_id FROM journey_flows
			UNION ALL SELECT DISTINCT site_id FROM journey_transitions)`)
	if err != nil {
		return nil, fmt.Errorf("chjourneys: site ids: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("chjourneys: site ids: scan: %w", err)
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out, rows.Err()
}

// GCSupersededGrace is how long a (site, day)'s live pointer must have been written before the
// data rows it superseded may be deleted. A read pins (day, generation) pairs once and then reads
// data by them (chdash's journey reads); deleting the generation a read in flight has pinned would
// turn that read into a silent zero. A journeys read is bounded by the dashboard engine's
// per-attempt budget (DASHBOARD_CH_TIMEOUT, 30 s in production), so ten minutes is generous by an
// order of magnitude — day-state's GC uses the same window for the same reason.
const GCSupersededGrace = 10 * time.Minute

// GCSuperseded deletes every journey_flows / journey_transitions row whose (site, day,
// generation) is not a live, non-tombstoned pointer: the generations a replaced day left behind,
// every row of a tombstoned (reset, or rebuilt-to-empty) day, and the leftovers of a write that
// failed before its pointer. Run once a day by the retention purger. A row is spared while either
// of two clocks is inside GCSupersededGrace:
//
//   - its OWN generation (the instant its write started): a write in flight has written data rows
//     whose pointer does not exist yet, so "not live" is true of them for the whole write. Without
//     this, GC deleted them whenever the day's previous pointer was old, and the pointer then
//     landed naming a generation short of rows. WriteDayRows refuses to publish a generation older
//     than writeAgeLimit (half the grace), so no generation GC may delete can ever go live.
//   - its DAY's current pointer: a read pins (day, generation) pairs and then reads by them; the
//     generation it pinned may have been superseded a moment later, and must outlive that read.
//     A day with no pointer at all has no readers.
func (s *Store) GCSuperseded(ctx context.Context) (uint64, error) {
	return s.GCSupersededWithGrace(ctx, GCSupersededGrace)
}

// GCSupersededWithGrace is GCSuperseded with the grace injectable (tests use 0).
func (s *Store) GCSupersededWithGrace(ctx context.Context, grace time.Duration) (uint64, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	if err := s.ensureSchema(ctx); err != nil {
		return 0, err
	}
	// One server instant for every statement of the pass, bound as literals: the count and the
	// delete then test the same cutoffs, and the mutation carries no non-deterministic function.
	var now time.Time
	if err := s.conn.QueryRow(ctx, `SELECT now64(6, 'UTC')`).Scan(&now); err != nil {
		return 0, fmt.Errorf("chjourneys: gc superseded: server clock: %w", err)
	}
	cutoff := now.Add(-grace)
	var total uint64
	for _, t := range []struct{ table, dayCol string }{
		{"journey_flows", "flow_date"}, {"journey_transitions", "transition_date"},
	} {
		where := fmt.Sprintf(`generation < {gen_cutoff:UInt64}
			AND (site_id, %[1]s, generation) NOT IN (SELECT site_id, day, generation FROM journey_days FINAL WHERE deleted = 0)
			AND (site_id, %[1]s) NOT IN (SELECT site_id, day FROM journey_days FINAL WHERE written_at > {written_cutoff:DateTime64(6, 'UTC')})`, t.dayCol)
		n, err := s.deleteWithCount(ctx, t.table, where,
			clickhouse.Named("gen_cutoff", uint64(cutoff.UnixMicro())),
			clickhouse.Named("written_cutoff", cutoff.UTC().Format("2006-01-02 15:04:05.000000")))
		if err != nil {
			return total, fmt.Errorf("chjourneys: gc superseded: %w", err)
		}
		total += n
	}
	return total, nil
}

// deleteWithCount counts the rows `where` matches and, only when there are any, deletes them
// synchronously. table is one of this file's three constant names, never input.
func (s *Store) deleteWithCount(ctx context.Context, table, where string, args ...any) (uint64, error) {
	if s.beforeDelete != nil {
		if err := s.beforeDelete(table); err != nil {
			return 0, fmt.Errorf("delete %s: %w", table, err)
		}
	}
	var n uint64
	if err := s.conn.QueryRow(ctx, `SELECT count() FROM `+table+` WHERE `+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count %s: %w", table, err)
	}
	if n == 0 {
		return 0, nil
	}
	if err := s.conn.Exec(ctx, `ALTER TABLE `+table+` DELETE WHERE `+where+` SETTINGS mutations_sync = 1`, args...); err != nil {
		return 0, fmt.Errorf("delete %s: %w", table, err)
	}
	return n, nil
}

const dayLayout = "2006-01-02"

// calendarDay is t's calendar date, in t's own location, as UTC midnight — the site-local date the
// producer computed the day for (a site-local midnight). The driver would
// already append that date for a Date column (ch-go's proto.ToDate adds t's zone offset; measured:
// TestStoreReplacedDayReadsOnlyTheNewestGeneration's Brussels midnight lands on its local date with
// or without this), so this is normalisation, not a correction: the Date appended, the
// 'YYYY-MM-DD' text bound to every statement and DayPointers' keys all derive from one canonical
// value, whatever location the caller's time.Time carries.
func calendarDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// generationCounter keeps NewGeneration strictly increasing within one process even for two
// calls in the same wall-clock microsecond (the same guard day-state's NewGeneration carries).
var generationCounter struct {
	mu   sync.Mutex
	last uint64
}

// NewGeneration returns a fresh, strictly increasing id: microseconds since the Unix epoch,
// bumped past the last value this process handed out.
func NewGeneration() uint64 {
	generationCounter.mu.Lock()
	defer generationCounter.mu.Unlock()
	now := uint64(time.Now().UnixMicro())
	if now <= generationCounter.last {
		now = generationCounter.last + 1
	}
	generationCounter.last = now
	return now
}

// ErrNoWriter is returned by a caller that needs the ClickHouse writer and finds none installed.
var ErrNoWriter = errors.New("chjourneys: no journeys writer installed")

// splitSQLStatements / firstLine: a small copy of daystate's helpers of the same name (that
// package's comment explains why each schema owner carries its own four lines rather than an
// import edge between unrelated packages).
func splitSQLStatements(sqlText string) []string {
	var stripped strings.Builder
	for _, line := range strings.Split(sqlText, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		stripped.WriteString(line)
		stripped.WriteByte('\n')
	}
	parts := strings.Split(stripped.String(), ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
