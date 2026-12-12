package ingestch

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
)

//go:embed schema.sql
var schemaSQL string

//go:embed dirty_schema.sql
var dirtySchemaSQL string

//go:embed state_schema.sql
var stateSchemaSQL string

//go:embed engagement_schema.sql
var engagementSchemaSQL string

// targetSchemas is what each target's inserts need created: its table, and for the shadow its dirty
// markers' table too. Each target's schema is applied on its own, so a lane needs the CREATE TABLE
// grant on its own tables only.
//
// The cut's target, pulse.events, has none: the table exists (pulse-cdc created it, and its layout
// is not this writer's to change), and so does its markers' ds_dirty (the per-day state builder owns
// it). The ingest identity holds no CREATE TABLE on either.
var targetSchemas = map[string]string{
	TargetShadow:     schemaSQL + ";\n" + dirtySchemaSQL,
	TargetEngagement: engagementSchemaSQL,
	TargetEvents:     "",
}

// TargetShadow is the table step 2 writes: pulse.events_shadow (schema.sql). The target name is
// also the ingest_spool.target value and the `target` label on every metric, so the same lane can
// later write pulse.events (the cut, §4A.6 step 2) and pulse.event_engagement (step 4).
const TargetShadow = "events_shadow"

// TargetEvents is the cut's target (§4A.6 step 2, INGEST_TARGET=clickhouse): pulse.events itself, the
// table every reader reads. Its rows carry nanosecond versions (a batch's flush instant), which are
// above every version pulse-cdc ever wrote (a WAL LSN, ~1.5e12): the cut is a switch, never a dual
// write, so no row is written by both.
const TargetEvents = "events"

// dirtyTables is where each target's dirty markers go (dirty_schema.sql). The shadow's go to its own
// table, never pulse.ds_dirty: before the cut ds_dirty's lsn is compared with the CDC LSN the per-day
// state was built at, and a nanosecond version there would mark every touched day dirty forever
// (§4A.9). The cut's events go to pulse.ds_dirty, the builder then building at the ingest watermark.
//
// An EMPTY table is a target that writes no markers BEFORE the cut: event_engagement (design §4A.10),
// whose days CDC marks from the Postgres UPDATE until then; under the cut markerPolicy sends its markers
// to pulse.ds_dirty after its rows. A target missing from this map is refused, never silently unmarked.
var dirtyTables = map[string]string{TargetShadow: "ds_dirty_shadow", TargetEngagement: "", TargetEvents: "ds_dirty"}

// markerPolicy is where a target's dirty markers go, and when.
//
//   - Before the rows, at the batch's version (step 3's rule), for the shadow and the cut's events: the
//     builder builds at the ingest watermark, which is below every unacknowledged batch's version, so a
//     build that consumes the marker started after the rows were acknowledged.
//   - Engagement under the cut: AFTER the rows are acknowledged, stamped with this pod's clock plus
//     markerSkew. The ingest watermark describes the events lane only, so an engagement batch's own
//     version proves nothing about it, while a marker written after the insert and stamped ahead of
//     every ingest pod's clock can only be consumed by a build that started after the insert landed
//     (eventstore's rule for a rewrite or a delete). A marker that fails fails the insert: the batch is
//     spooled and replayed, and a replay is harmless (max per measure).
type markerPolicy struct {
	table string
	after bool
}

func (w *Writer) markerPolicy(target string) (markerPolicy, bool) {
	table, ok := dirtyTables[target]
	if !ok {
		return markerPolicy{}, false
	}
	if target == TargetEngagement && w.cut {
		return markerPolicy{table: "ds_dirty", after: true}, true
	}
	return markerPolicy{table: table}, true
}

// markerSkew is added to an after-the-rows marker's clock reading (see markerPolicy). The same second
// eventstore allows for a rewrite's or a delete's markers.
const markerSkew = time.Second

// dirtyBucketWidth is ds_dirty's bucket: 15 minutes, so a bucket lies inside one site-local day for
// every current UTC offset (internal/cdc/dirty.go, the same rule).
const dirtyBucketWidth = 15 * time.Minute

// insertColumns is the INSERT column list: the 35 columns of schema.sql in table order, then the two
// bookkeeping columns. TestSchemaColumnsMatchInsertColumns parses schema.sql and holds them equal.
var insertColumns = []string{
	"id", "site_id", "session_id", "event_name", "path", "referrer", "country", "city", "region",
	"device_type", "screen_resolution", "browser", "os", "timestamp", "created_at",
	"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "properties", "duration",
	"language", "timezone", "scroll_depth", "visible_duration", "raw_referrer", "raw_path", "excluded",
	"revenue", "is_datacenter", "cerberus_verdict_id", "human_signals", "visitor_id", "engaged_duration",
	"_version", "_deleted",
}

// appendArgs returns r's values in insertColumns order, with version as _version.
func appendArgs(r Row, version uint64) []any {
	var createdAt *time.Time
	if c := r.CreatedAt(); c != nil {
		createdAt = c
	}
	return []any{
		r.ID, r.SiteID, r.SessionID, r.EventName, r.Path, r.Referrer, r.Country, r.City, r.Region,
		r.DeviceType, r.ScreenResolution, r.Browser, r.OS, r.Timestamp(), createdAt,
		r.UTMSource, r.UTMMedium, r.UTMCampaign, r.UTMTerm, r.UTMContent, r.Properties,
		nil, // duration: engagement, never written by the ingest INSERT
		r.Language, r.Timezone,
		nil, // scroll_depth
		nil, // visible_duration
		r.RawReferrer, r.RawPath, r.Excluded, r.Revenue, r.IsDatacenter,
		nil, // cerberus_verdict_id: a conviction, never set at ingest
		r.HumanSignals, r.VisitorID,
		nil, // engaged_duration
		version, uint8(0),
	}
}

// WriterConfig is the writer's connection. Addr and Database are the dashboard engine's
// (CLICKHOUSE_ADDR, CLICKHOUSE_DATABASE). Username/Password are, for the lanes, the ingest hot path's
// OWN identity (CLICKHOUSE_INGEST_*, pulse_ingest; design §4A.14): every statement a lane sends —
// the inserts, their dirty markers, the freshness row, the spool drain's re-inserts — and the
// engagement key lookup run under its memory budget and nothing else does, so neither a heavy
// rollup, rewrite, deletion or reset on the writer identity (CLICKHOUSE_WRITER_*,
// pulse_backend_writer) nor ingestion can starve the other. cmd/server opens a second Writer as the
// writer identity for InsertRestored only (a quarantine restore is maintenance, not ingestion).
type WriterConfig struct {
	Addr               []string
	Database           string
	Username, Password string
	DialTimeout        time.Duration
	// MaxOpenConns bounds the pool (default 4). Each lane holds at most two inserts in flight (one
	// live, one drain) plus its freshness row; the ingest user's profile allows 16 concurrent queries
	// for the whole ingest path.
	MaxOpenConns int
	// Cut is INGEST_TARGET=clickhouse: ClickHouse is the system of record, so the engagement target
	// writes its dirty markers too (markerPolicy).
	Cut bool
}

// Writer inserts batches into a target table as the identity it was opened with (WriterConfig).
type Writer struct {
	conn     chdriver.Conn
	database string

	schemaMu           sync.Mutex
	schemaApplied      map[string]bool
	stateSchemaApplied bool

	cut bool
	now func() time.Time
}

// OpenWriter builds the pool without contacting ClickHouse (it dials lazily): an unreachable
// ClickHouse at boot costs the first insert an error, which spools, never the process.
func OpenWriter(cfg WriterConfig) (*Writer, error) {
	maxOpen := cfg.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 4
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: cfg.Addr,
		Auth: clickhouse.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: cfg.Password,
		},
		DialTimeout:  cfg.DialTimeout,
		MaxOpenConns: maxOpen,
		MaxIdleConns: maxOpen,
		// A connection that has seen ClickHouse restart is dead; the driver discards it on the next
		// use's error. A short lifetime bounds how long a half-open one can sit in the pool.
		ConnMaxLifetime: 10 * time.Minute,
	})
	if err != nil {
		return nil, fmt.Errorf("ingestch: open writer: %w", err)
	}
	return &Writer{conn: conn, database: cfg.Database, schemaApplied: make(map[string]bool), cut: cfg.Cut, now: time.Now}, nil
}

// Close releases the pool.
func (w *Writer) Close() error { return w.conn.Close() }

// Ping checks that ClickHouse answers to this identity.
func (w *Writer) Ping(ctx context.Context) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	return w.conn.Ping(ctx)
}

// ApplySchema creates what an insert writes (CREATE TABLE IF NOT EXISTS events_shadow, schema.sql,
// and its dirty markers' ds_dirty_shadow, dirty_schema.sql). Idempotent.
func (w *Writer) ApplySchema(ctx context.Context) error {
	return w.ApplyTargetSchema(ctx, TargetShadow)
}

// ApplyTargetSchema runs target's schema (CREATE TABLE IF NOT EXISTS, targetSchemas). Idempotent.
func (w *Writer) ApplyTargetSchema(ctx context.Context, target string) error {
	schema, ok := targetSchemas[target]
	if !ok {
		return fmt.Errorf("ingestch: unknown insert target %q", target)
	}
	return w.apply(ctx, schema)
}

// ApplyStateSchema creates pulse.ingest_state (state_schema.sql). Idempotent. Separate from
// ApplySchema so a missing grant on the freshness table never stops the inserts.
func (w *Writer) ApplyStateSchema(ctx context.Context) error {
	return w.apply(ctx, stateSchemaSQL)
}

func (w *Writer) apply(ctx context.Context, sqlText string) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	for _, stmt := range splitSQLStatements(sqlText) {
		if err := w.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ingestch: apply schema statement %q: %w", firstLine(stmt), err)
		}
	}
	return nil
}

func (w *Writer) ensureSchema(ctx context.Context, target string) error {
	w.schemaMu.Lock()
	defer w.schemaMu.Unlock()
	if w.schemaApplied[target] {
		return nil
	}
	if err := w.ApplyTargetSchema(ctx, target); err != nil {
		return err
	}
	w.schemaApplied[target] = true
	return nil
}

func (w *Writer) ensureStateSchema(ctx context.Context) error {
	w.schemaMu.Lock()
	defer w.schemaMu.Unlock()
	if w.stateSchemaApplied {
		return nil
	}
	if err := w.ApplyStateSchema(ctx); err != nil {
		return err
	}
	w.stateSchemaApplied = true
	return nil
}

// insertSettings are sent with every insert, and they are the SAME for every insert of every lane
// on every pod — which is what lets ClickHouse coalesce them.
//
//   - async_insert / wait_for_async_insert: the server buffers inserts and writes one part per flush;
//     the client is answered only once that part is written, so an acknowledged row is durable.
//   - async_insert_busy_timeout_ms = 1000 with the ADAPTIVE timeout OFF: production's default is
//     adaptive between 50 and 200 ms, which at a few inserts a second shrinks toward 50 ms and writes
//     a part per insert — the 3-row parts §4A.2 exists to avoid.
//   - max_execution_time / wait_for_async_insert_timeout: constants, see Insert.
//   - insert_deduplication_token + async_insert_deduplicate: see Insert.
//
// 🔴 MEASURED 10-10-2026 on 25.8.33.6: four concurrent inserts whose settings differ only in
// max_execution_time wrote FOUR parts; the same four with identical settings wrote ONE. clickhouse-go
// derives max_execution_time from the context deadline per query (remaining seconds + 5), so callers
// with different deadlines never share an async-insert flush. Different deduplication tokens did not
// split them.
var insertSettings = clickhouse.Settings{
	"async_insert":                           1,
	"wait_for_async_insert":                  1,
	"async_insert_busy_timeout_ms":           1000,
	"async_insert_use_adaptive_busy_timeout": 0,
	"async_insert_deduplicate":               1,
	"max_execution_time":                     int(insertExecutionCeiling / time.Second),
	"wait_for_async_insert_timeout":          int(insertExecutionCeiling / time.Second),
}

// syncInsertSettings are sent with the two small synchronous inserts (dirty markers, the freshness
// row): written and visible when the call returns, in milliseconds, with no wait for an async flush.
// The same constant max_execution_time as the event inserts, for the same reason (Insert's comment):
// a per-query value derived from a deadline could exceed the profile's MAX 180 (the ingest and the
// writer identities' profiles both cap max_execution_time at 180).
var syncInsertSettings = clickhouse.Settings{
	"async_insert":       0,
	"max_execution_time": int(insertExecutionCeiling / time.Second),
}

// insertExecutionCeiling bounds an insert on the server. Far under the profiles' MAX 180, so
// the profile never refuses it; an async insert normally answers in ~1 s (the busy timeout).
const insertExecutionCeiling = 30 * time.Second

// Insert writes batches into target as ONE insert (one async-insert entry), every row carrying its
// own batch's version. The live path passes one batch; the drainer passes the oldest few spooled
// ones. It returns nil only when ClickHouse acknowledged the written part.
//
// 🔑 THE DEADLINE IS DETACHED, NOT CLAMPED (chdeadline's rule, applied to an insert): the caller's
// deadline and cancellation still end the attempt, but the context handed to the driver carries no
// deadline, so the driver adds no per-query max_execution_time and every insert sends the identical
// constant above. A clamped deadline would still differ per insert and split the flushes; an
// unclamped one past the profile's 180 s is refused before the insert runs.
//
// insert_deduplication_token: a hash of the batches' tokens, the same for every replay of the same
// set. 🔴 MEASURED 10-10-2026: on a non-replicated MergeTree the token deduplicates only an insert
// that ClickHouse flushes ALONE; once a flush coalesces several inserts the block carries a combined
// token and a replay is written again. Exactly-once therefore rests on FINAL (same key, same version),
// and the token removes the duplicate part only when it can.
func (w *Writer) Insert(ctx context.Context, target string, batches ...*Batch) error {
	if len(batches) == 0 {
		return nil
	}
	if _, ok := targetSchemas[target]; !ok {
		return fmt.Errorf("ingestch: unknown insert target %q", target)
	}
	policy, ok := w.markerPolicy(target)
	if !ok {
		return fmt.Errorf("ingestch: no dirty-marker policy for target %q", target)
	}
	return w.insertWith(ctx, target, policy, true, batches)
}

// insertWith is Insert with an explicit marker policy, and the caller's error reporting. applySchema
// false never sends DDL: the target table must already exist (InsertRestored, whose identity holds no
// CREATE TABLE).
func (w *Writer) insertWith(ctx context.Context, target string, policy markerPolicy, applySchema bool, batches []*Batch) error {
	if err := w.insert(ctx, target, policy, applySchema, batches); err != nil {
		// The driver reports a cancelled detached context as "context canceled" (or a broken read);
		// when the caller's own deadline is what ended the attempt, say so, so it is counted as a
		// timeout (errKind) and not as a network failure.
		if parentErr := ctx.Err(); parentErr != nil && !errors.Is(err, parentErr) {
			return fmt.Errorf("%w: %w", parentErr, err)
		}
		return err
	}
	return nil
}

func (w *Writer) insert(ctx context.Context, target string, policy markerPolicy, applySchema bool, batches []*Batch) (err error) {
	ctx, end := detachDeadline(ctx)
	defer func() { end(err != nil) }()
	if applySchema {
		if err := w.ensureSchema(ctx, target); err != nil {
			return err
		}
	}
	// 🔑 THE MARKERS FIRST (design §4A.3, today's CDC order): a row is never in ClickHouse without a
	// marker covering it. If the markers fail, the rows are not written and the batch is spooled; if
	// the rows then fail, a marker without rows only costs a rebuild of an unchanged day.
	if !policy.after && policy.table != "" {
		if err := w.writeMarkers(ctx, policy.table, dirtyMarkersOf(batches)); err != nil {
			return err
		}
	}
	settings := make(clickhouse.Settings, len(insertSettings)+1)
	for k, v := range insertSettings {
		settings[k] = v
	}
	settings["insert_deduplication_token"] = insertToken(batches)
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(settings))

	columns := insertColumns
	if target == TargetEngagement {
		columns = engagementInsertColumns
	}
	b, err := w.conn.PrepareBatch(ctx, "INSERT INTO "+target+" ("+strings.Join(columns, ", ")+")")
	if err != nil {
		return fmt.Errorf("ingestch: prepare insert: %w", err)
	}
	defer b.Close()
	for _, batch := range batches {
		if (target == TargetEngagement) != (len(batch.Rows) == 0) {
			return fmt.Errorf("ingestch: a batch of the wrong kind for target %s", target)
		}
		for _, r := range batch.Rows {
			if err := b.Append(appendArgs(r, batch.Version)...); err != nil {
				return fmt.Errorf("ingestch: append row %s: %w", r.ID, err)
			}
		}
		for _, r := range batch.Engagement {
			if err := b.Append(engagementAppendArgs(r, batch.Version)...); err != nil {
				return fmt.Errorf("ingestch: append engagement row %s: %w", r.EventID, err)
			}
		}
	}
	if err := b.Send(); err != nil {
		return fmt.Errorf("ingestch: send insert: %w", err)
	}
	if policy.after {
		lsn := uint64(w.now().Add(markerSkew).UnixNano())
		markers := dirtyMarkersOf(batches)
		for i := range markers {
			markers[i].lsn = lsn
		}
		if err := w.writeMarkers(ctx, policy.table, markers); err != nil {
			return fmt.Errorf("ingestch: rows inserted but their dirty markers were not: %w", err)
		}
	}
	return nil
}

// dirtyMarker is one ds_dirty row: a (site, 15-minute UTC bucket) the batches touch, and the newest
// version among the batches that touch it.
type dirtyMarker struct {
	siteID string
	bucket time.Time
	lsn    uint64
}

// dirtyMarkersOf returns one marker per distinct (site_id, bucket) across batches, in first-seen
// order, each carrying the highest version that touches it: a day built at an lsn at or past that
// version saw every one of these batches (the ingest watermark is below every unacknowledged version).
func dirtyMarkersOf(batches []*Batch) []dirtyMarker {
	type key struct {
		site   string
		bucket int64
	}
	idx := map[key]int{}
	var out []dirtyMarker
	add := func(siteID string, ts time.Time, version uint64) {
		bucket := ts.Truncate(dirtyBucketWidth)
		k := key{siteID, bucket.Unix()}
		if i, ok := idx[k]; ok {
			out[i].lsn = max(out[i].lsn, version)
			return
		}
		idx[k] = len(out)
		out = append(out, dirtyMarker{siteID: siteID, bucket: bucket, lsn: version})
	}
	for _, b := range batches {
		for _, r := range b.Rows {
			add(r.SiteID, r.Timestamp(), b.Version)
		}
		for _, r := range b.Engagement {
			add(r.SiteID, r.EventTS(), b.Version)
		}
	}
	return out
}

// writeMarkers inserts markers into table, synchronously.
func (w *Writer) writeMarkers(ctx context.Context, table string, markers []dirtyMarker) error {
	if table == "" {
		return fmt.Errorf("ingestch: no dirty-marker table for this target")
	}
	if len(markers) == 0 {
		return nil
	}
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(syncInsertSettings))
	b, err := w.conn.PrepareBatch(ctx, "INSERT INTO "+table+" (site_id, bucket, lsn)")
	if err != nil {
		return fmt.Errorf("ingestch: prepare dirty markers: %w", err)
	}
	defer b.Close()
	for _, m := range markers {
		if err := b.Append(m.siteID, m.bucket, m.lsn); err != nil {
			return fmt.Errorf("ingestch: append dirty marker (%s, %s): %w", m.siteID, m.bucket, err)
		}
	}
	if err := b.Send(); err != nil {
		return fmt.Errorf("ingestch: send dirty markers: %w", err)
	}
	return nil
}

// State is one pod's row in pulse.ingest_state (state_schema.sql).
type State struct {
	Target, Pod  string
	AckedThrough time.Time
	Live         bool
	UpdatedAt    time.Time
}

// WriteState writes one freshness row, synchronously. Same deadline handling as Insert: the caller's
// deadline ends the attempt, the driver sees none.
func (w *Writer) WriteState(ctx context.Context, st State) error {
	if err := w.writeState(ctx, st); err != nil {
		if parentErr := ctx.Err(); parentErr != nil && !errors.Is(err, parentErr) {
			return fmt.Errorf("%w: %w", parentErr, err)
		}
		return err
	}
	return nil
}

func (w *Writer) writeState(ctx context.Context, st State) (err error) {
	ctx, end := detachDeadline(ctx)
	defer func() { end(err != nil) }()
	if err := w.ensureStateSchema(ctx); err != nil {
		return err
	}
	ctx = clickhouse.Context(ctx, clickhouse.WithSettings(syncInsertSettings))
	b, err := w.conn.PrepareBatch(ctx, "INSERT INTO ingest_state (target, pod, acked_through, live, updated_at)")
	if err != nil {
		return fmt.Errorf("ingestch: prepare state: %w", err)
	}
	defer b.Close()
	live := uint8(0)
	if st.Live {
		live = 1
	}
	if err := b.Append(st.Target, st.Pod, st.AckedThrough.UTC(), live, st.UpdatedAt.UTC()); err != nil {
		return fmt.Errorf("ingestch: append state: %w", err)
	}
	if err := b.Send(); err != nil {
		return fmt.Errorf("ingestch: send state: %w", err)
	}
	return nil
}

// insertToken is the deduplication token of an insert of these batches, in order.
func insertToken(batches []*Batch) string {
	if len(batches) == 1 {
		return batches[0].Token
	}
	h := sha256.New()
	for _, b := range batches {
		h.Write([]byte(b.Token))
		h.Write([]byte{'\n'})
	}
	return "ingest-n-" + hex.EncodeToString(h.Sum(nil))[:40]
}

// detachDeadline returns a context with no deadline that is cancelled when parent is done — by its
// own cancellation or its deadline — so the attempt ends exactly when the caller's bound says. end
// must be called once the attempt is over, with whether it failed: it stops following parent, and it
// cancels the context only when the attempt failed.
//
// 🔴 A SUCCESSFUL attempt's context is never cancelled. clickhouse-go's batch.Send arms a watchdog that
// closes the batch's TCP connection when the batch's context ends, and Send hands the connection back
// to the pool before it returns. If the watchdog goroutine had not run yet when the context was then
// cancelled, it could still fire and close a pooled connection that another statement was already
// using (ClickHouse/clickhouse-go#2032, open). That shows here as "use of closed network connection"
// and in system.query_log as code 210 "Connection reset by peer" or "Broken pipe" with written_rows 0.
// Measured 13-10-2026: 0, 1, then 20 a day, nearly all from the pod on clickhouse-0's node, where a
// statement's round trip is shortest and a fast state write ends before its watchdog is scheduled.
// Leaving the context uncancelled leaks nothing: its parent is context.WithoutCancel, so nothing
// holds it once the attempt returns.
func detachDeadline(parent context.Context) (ctx context.Context, end func(failed bool)) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, cancel)
	return ctx, func(failed bool) {
		stop()
		if failed {
			cancel()
		}
	}
}

// isServerError reports whether err is an exception ClickHouse raised for the statement (a type,
// grant or schema problem: something about THIS insert) rather than a connection, timeout or pool
// failure (something about reaching ClickHouse). It labels pulse_ingest_ch_insert_failures_total
// only. The drainer does NOT split a combined insert when ClickHouse refuses one of its batches: the
// whole claim is released and retried with backoff, so a bad batch at the head of the spool stops the
// drain, PulseIngestSpoolStale fires, and nothing is lost — the rows stay spooled until it is fixed.
func isServerError(err error) bool {
	var ex *clickhouse.Exception
	return errors.As(err, &ex)
}

// splitSQLStatements/firstLine: the same small helper internal/cdc, daystate and chwriter each carry
// (chwriter.go explains why it is copied rather than shared).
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
