// Package eventstore is the ClickHouse side of every operation that CHANGES stored events once
// ClickHouse is their system of record (INGEST_TARGET=clickhouse, Phase 4 step 6; design
// an internal note §4A.11): the page-rule rewrite and the deletion
// primitive.
//
// 🔴 ONE TARGET AT A TIME. Until the ingest cut (step 7) Postgres `events` is the system of record:
// page rules rewrite it, retention deletes from it, and pulse-cdc carries both to pulse.events with
// WAL-LSN versions. Nothing here may run then. A rewrite stamped in nanoseconds (~1.8e18) would
// outrank every later CDC version of the same row (~1.5e12) forever — the next engagement update or
// conviction mark of that row would be silently dropped by FINAL. So the switch is one installed value
// (SetTarget / Current): nil means Postgres, and every caller (internal/reprocess, internal/retention,
// the deletion worker) takes exactly one path per call from it. cmd/server installs a Store only when
// INGEST_TARGET=clickhouse, which this build still refuses.
//
// Identity: pulse-backend's ClickHouse write identity (CLICKHOUSE_WRITER_USERNAME). It needs SELECT,
// INSERT, ALTER UPDATE and ALTER DELETE on pulse.events (a lightweight DELETE is checked as
// ALTER UPDATE(_row_exists) under this server's lightweight_delete_mode = alter_update) and INSERT on
// pulse.ds_dirty, and SELECT, INSERT and CREATE TABLE on its own pulse.pagerule_rewrite_map (schema.sql) —
// grants production does not hold yet (step 7 adds them with the ingest writer's).
package eventstore

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
)

// Store acts on pulse.events as the write identity.
type Store struct {
	conn chdriver.Conn
	// now is the clock the rewrite's version and every dirty marker's lsn come from (tests pin it).
	now func() time.Time
	// markerSkew is added to every dirty marker's lsn; see markDirty.
	markerSkew time.Duration
	// maxWindowRows bounds one rewrite window (defaultMaxWindowRows; tests shrink it).
	maxWindowRows uint64

	// schemaMu/schemaApplied: ensureSchema applies schema.sql before the first rewrite and again
	// after a failure, never after it once succeeded (chjourneys' shape).
	schemaMu      sync.Mutex
	schemaApplied bool
}

//go:embed schema.sql
var schemaSQL string

// ensureSchema creates this package's own table (schema.sql) once per process.
func (s *Store) ensureSchema(ctx context.Context) error {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	if s.schemaApplied {
		return nil
	}
	for _, stmt := range strings.Split(schemaSQL, ";") {
		var lines []string
		for _, l := range strings.Split(stmt, "\n") {
			if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "--") {
				lines = append(lines, l)
			}
		}
		if len(lines) == 0 {
			continue
		}
		if err := s.exec(ctx, strings.Join(lines, "\n")); err != nil {
			return fmt.Errorf("eventstore: apply schema: %w", err)
		}
	}
	s.schemaApplied = true
	return nil
}

// Config is the connection configuration: the write identity on the server's own CLICKHOUSE_ADDR and
// CLICKHOUSE_DATABASE.
type Config struct {
	Addr                         []string
	Database, Username, Password string
	DialTimeout                  time.Duration
}

// Open builds the pool without contacting ClickHouse.
func Open(cfg Config) (*Store, error) {
	dial := cfg.DialTimeout
	if dial <= 0 {
		dial = 5 * time.Second
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:        cfg.Addr,
		Auth:        clickhouse.Auth{Database: cfg.Database, Username: cfg.Username, Password: cfg.Password},
		DialTimeout: dial,
		// One rewrite and one deletion pass at a time per pod in practice; a little headroom.
		MaxOpenConns: 4,
		MaxIdleConns: 2,
		// The same reason internal/cdc and chjourneys turn it off: every statement here binds a
		// different site and window, so the query condition cache can only miss and grow.
		Settings: clickhouse.Settings{"use_query_condition_cache": 0},
	})
	if err != nil {
		return nil, fmt.Errorf("eventstore: open: %w", err)
	}
	return New(conn), nil
}

// New wraps an open connection.
func New(conn chdriver.Conn) *Store {
	return &Store{conn: conn, now: time.Now, markerSkew: defaultMarkerSkew, maxWindowRows: defaultMaxWindowRows}
}

// Close releases the pool.
func (s *Store) Close() error { return s.conn.Close() }

var (
	targetMu sync.RWMutex
	target   *Store
)

// SetTarget makes ClickHouse the system of record for every event-changing operation in this
// process (nil: Postgres). Only cmd/server's INGEST_TARGET=clickhouse path, and tests, call it.
func SetTarget(s *Store) {
	targetMu.Lock()
	target = s
	targetMu.Unlock()
}

// Current returns the installed Store, or nil while Postgres `events` is the system of record.
//
// ⚠️ An event-changing operation decides its path with Resolve, never with Current: nil from Current
// cannot tell "Postgres is the system of record" from "ClickHouse is, and the Store is not installed
// yet", and taking the Postgres path in the second case acts on a table frozen at the cut.
func Current() *Store {
	targetMu.RLock()
	defer targetMu.RUnlock()
	return target
}

// required records that ClickHouse is the system of record in this process (Require), whether or not
// the Store is installed yet.
var required atomic.Bool

// ErrNotInstalled is an event-changing operation refused because ClickHouse is the system of record
// (Require) and no Store is installed (SetTarget): a boot-order fault, or a test that declared the cut
// without a Store. Temporary from the caller's side: every caller is a retried pass (the retention
// purger, the deletion worker) or answers an error, so the operation runs once the Store is there.
var ErrNotInstalled = errors.New("eventstore: ClickHouse is the system of record (INGEST_TARGET=clickhouse) but no event store is installed yet: refused rather than acting on Postgres `events`")

// Require declares that ClickHouse is the system of record in this process (INGEST_TARGET=clickhouse).
// cmd/server calls it at the top of boot, before any worker starts and before SetTarget, so the gap
// between the two refuses (Resolve) instead of answering "Postgres". Tests set and reset it.
func Require(on bool) { required.Store(on) }

// Resolve is the path an event-changing operation takes: the installed Store (ClickHouse), nil with no
// error while Postgres `events` is the system of record, and ErrNotInstalled when ClickHouse is
// declared the system of record (Require) and no Store is installed — never the Postgres path then.
func Resolve() (*Store, error) {
	if s := Current(); s != nil {
		return s, nil
	}
	if required.Load() {
		return nil, ErrNotInstalled
	}
	return nil, nil
}

// SiteLock runs fn while holding the site's events lock — database.Client.WithSiteEventsLock, bound
// to the site and a wait. Every rewrite window and every delete runs inside one, so a rewrite can
// never re-insert a row a delete masked (a lightweight DELETE masks only the rows that exist when it
// runs). It is a parameter rather than something this package takes itself so that it stays free of
// internal/database.
type SiteLock func(ctx context.Context, fn func(ctx context.Context) error) error

var errNoLock = errors.New("eventstore: a change to stored events needs the site's events lock")

func (l SiteLock) run(ctx context.Context, fn func(ctx context.Context) error) error {
	if l == nil {
		return errNoLock
	}
	return l(ctx, fn)
}

// Every statement goes through these three, which bound its deadline under the write identity's
// max_execution_time ceiling (180 s, a CONST-bounded profile setting): clickhouse-go sends the
// context's remaining time + 5 s as max_execution_time, and a caller's longer deadline (the retention
// worker's is 10 minutes) would otherwise make the server refuse every statement outright.
func (s *Store) exec(ctx context.Context, query string, args ...any) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	return s.conn.Exec(ctx, query, args...)
}

func (s *Store) queryRow(ctx context.Context, dest []any, query string, args ...any) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	return s.conn.QueryRow(ctx, query, args...).Scan(dest...)
}

// query runs a statement and hands each row to scan; the deadline covers the whole read.
func (s *Store) query(ctx context.Context, scan func(rows chdriver.Rows) error, query string, args ...any) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
