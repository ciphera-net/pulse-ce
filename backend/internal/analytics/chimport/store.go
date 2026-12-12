package chimport

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/database"
)

// Generation states, as stored in pulse_imported.generations.state.
const (
	StateCopying = "copying"
	StateReady   = "ready"
	StateRetired = "retired"
)

// Generation is one pulse_imported.generations row (its newest version, read with FINAL).
type Generation struct {
	ImportID string
	SiteID   string
	// Through is the copied bound (YYYY-MM-DD) and Version the copied mirror_version: with
	// ImportID, the triple this generation is a copy of.
	Through string
	Version int64
	Gen     string
	State   string
	Rows    uint64
	Stamp   database.ImportedMirrorStamp
	// CopiedAt is when the copy started; CheckedAt the last drift check that found it equal (zero
	// until the first); UpdatedAt the newest row version's instant (the state change).
	CopiedAt  time.Time
	CheckedAt time.Time
	UpdatedAt time.Time
}

// Key is the generation's triple as a database.ImportMirrorKey.
func (g Generation) Key() database.ImportMirrorKey {
	return database.ImportMirrorKey{ImportID: g.ImportID, SiteID: g.SiteID, Through: g.Through, Version: g.Version}
}

// StoreConfig is the writer's connection: pulse-backend's ClickHouse write identity
// (CLICKHOUSE_WRITER_USERNAME / _PASSWORD) on the server's CLICKHOUSE_ADDR.
type StoreConfig struct {
	Addr               []string
	Username, Password string
	DialTimeout        time.Duration
}

// Store writes and reads the mirror as the writer identity. It is never on a request path: the
// reconciler is its only caller.
type Store struct {
	conn chdriver.Conn

	// schemaMu/schemaApplied: every pass ensures the tables exist first, once per process — and
	// again after any failed pass (ResetSchema), so a table dropped by hand, or the whole
	// pulse_imported database dropped, is recreated by the next pass instead of
	// failing every pass until a restart.
	schemaMu      sync.Mutex
	schemaApplied bool
}

// Open builds the pool without contacting ClickHouse (clickhouse-go dials lazily).
func Open(cfg StoreConfig) (*Store, error) {
	dial := cfg.DialTimeout
	if dial <= 0 {
		dial = 5 * time.Second
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: cfg.Addr,
		Auth: clickhouse.Auth{Database: "pulse", Username: cfg.Username, Password: cfg.Password},
		// * One reconciler pass at a time per replica (the Redis lock admits one replica), and
		// * a pass runs its statements in sequence.
		DialTimeout:  dial,
		MaxOpenConns: 2,
		MaxIdleConns: 1,
		// * The query condition cache is keyed on the literal text and every statement here binds
		// * a different import and generation, so it can only miss and grow (chjourneys' reason).
		Settings: clickhouse.Settings{"use_query_condition_cache": 0},
	})
	if err != nil {
		return nil, fmt.Errorf("chimport: open: %w", err)
	}
	return &Store{conn: conn}, nil
}

// NewStore wraps an already-open connection (tests).
func NewStore(conn chdriver.Conn) *Store { return &Store{conn: conn} }

// Close releases the pool.
func (s *Store) Close() error { return s.conn.Close() }

// ApplySchema creates the six tables (Schema). Idempotent.
func (s *Store) ApplySchema(ctx context.Context) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	for _, stmt := range Schema() {
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("chimport: apply schema: %w", err)
		}
	}
	s.schemaApplied = true
	return nil
}

// EnsureSchema applies the schema unless this process already has since the last ResetSchema.
func (s *Store) EnsureSchema(ctx context.Context) error {
	s.schemaMu.Lock()
	applied := s.schemaApplied
	s.schemaMu.Unlock()
	if applied {
		return nil
	}
	return s.ApplySchema(ctx)
}

// ResetSchema makes the next EnsureSchema apply the schema again.
func (s *Store) ResetSchema() {
	s.schemaMu.Lock()
	s.schemaApplied = false
	s.schemaMu.Unlock()
}

// Generations returns every generation's newest row version that is not collected.
func (s *Store) Generations(ctx context.Context) ([]Generation, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows, err := s.conn.Query(ctx, `
		SELECT toString(import_id), toString(site_id), toString(through), version, toString(gen),
		       toString(state), rows, stamp, copied_at, checked_at, updated_at
		FROM pulse_imported.generations FINAL
		ORDER BY import_id, copied_at`)
	if err != nil {
		return nil, fmt.Errorf("chimport: list generations: %w", err)
	}
	defer rows.Close()
	var out []Generation
	for rows.Next() {
		var g Generation
		var stamp map[string]int64
		if err := rows.Scan(&g.ImportID, &g.SiteID, &g.Through, &g.Version, &g.Gen, &g.State, &g.Rows, &stamp,
			&g.CopiedAt, &g.CheckedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("chimport: list generations: scan: %w", err)
		}
		g.Stamp = database.ImportedMirrorStamp(stamp)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chimport: list generations: %w", err)
	}
	return out, nil
}

// PutGeneration inserts a new row version of g, stamped updated_at = now (or the instant after the
// newest version it replaces, whichever is later, so a state change always wins under FINAL even
// against a skewed clock). deleted marks the generation collected. now is the reconciler's clock.
func (s *Store) PutGeneration(ctx context.Context, g Generation, deleted bool, now time.Time) (Generation, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	now = now.UTC().Truncate(time.Microsecond)
	if !now.After(g.UpdatedAt) {
		now = g.UpdatedAt.Add(time.Microsecond)
	}
	g.UpdatedAt = now
	through, err := database.ParseMirrorDate(g.Through)
	if err != nil {
		return g, fmt.Errorf("chimport: put generation: through: %w", err)
	}
	stamp := map[string]int64(g.Stamp)
	if stamp == nil {
		stamp = map[string]int64{}
	}
	var del uint8
	if deleted {
		del = 1
	}
	batch, err := s.conn.PrepareBatch(ctx, `INSERT INTO pulse_imported.generations
		(import_id, site_id, through, version, gen, state, rows, stamp, copied_at, checked_at, updated_at, deleted)`)
	if err != nil {
		return g, fmt.Errorf("chimport: put generation: prepare: %w", err)
	}
	if err := batch.Append(g.ImportID, g.SiteID, through, g.Version, g.Gen, g.State, g.Rows, stamp,
		g.CopiedAt.UTC(), g.CheckedAt.UTC(), g.UpdatedAt, del); err != nil {
		_ = batch.Abort()
		return g, fmt.Errorf("chimport: put generation: append: %w", err)
	}
	if err := batch.Send(); err != nil {
		return g, fmt.Errorf("chimport: put generation: send: %w", err)
	}
	return g, nil
}

// InsertRows inserts one page of table's rows for generation gen of key, as ONE block.
func (s *Store) InsertRows(ctx context.Context, table database.ImportedMirrorTable, key database.ImportMirrorKey, gen string, rows []database.ImportedMirrorRow) error {
	if len(rows) == 0 {
		return nil
	}
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	batch, err := s.conn.PrepareBatch(ctx, insertSQL(table))
	if err != nil {
		return fmt.Errorf("chimport: insert %s: prepare: %w", table.Name, err)
	}
	vals := make([]any, 3+len(table.Columns))
	for _, r := range rows {
		vals[0], vals[1], vals[2] = key.ImportID, key.SiteID, gen
		for i, col := range table.Columns {
			v := r.Values[i]
			if col.Kind == database.MirrorDate {
				d, err := database.ParseMirrorDate(v.(string))
				if err != nil {
					_ = batch.Abort()
					return fmt.Errorf("chimport: insert %s: %s: %w", table.Name, col.Name, err)
				}
				v = d
			}
			vals[3+i] = v
		}
		if err := batch.Append(vals...); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("chimport: insert %s: append: %w", table.Name, err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("chimport: insert %s: send: %w", table.Name, err)
	}
	return nil
}

// StampOf reads generation gen's row counts and count sums from ClickHouse, in
// database.ImportedMirrorStamp's keys (no `.hash`).
func (s *Store) StampOf(ctx context.Context, importID, gen string) (database.ImportedMirrorStamp, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	out := database.ImportedMirrorStamp{}
	for _, t := range database.ImportedMirrorTables {
		q, keys := stampSQL(t)
		vals := make([]int64, len(keys))
		dest := make([]any, len(keys))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := s.conn.QueryRow(ctx, q, clickhouse.Named("import_id", importID), clickhouse.Named("gen", gen)).Scan(dest...); err != nil {
			return nil, fmt.Errorf("chimport: stamp %s: %w", t.Name, err)
		}
		for i, k := range keys {
			out[k] = vals[i]
		}
	}
	return out, nil
}

// DropGeneration removes generation gen's rows from every data table: one partition each
// (TableDDL's PARTITION BY gen). Dropping a partition that does not exist is a no-op, so a
// collection interrupted part-way is simply repeated.
func (s *Store) DropGeneration(ctx context.Context, gen string) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	for _, t := range database.ImportedMirrorTables {
		if err := s.conn.Exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s DROP PARTITION {gen:UUID}", Database, t.Name),
			clickhouse.Named("gen", gen)); err != nil {
			return fmt.Errorf("chimport: drop generation from %s: %w", t.Name, err)
		}
	}
	return nil
}

// DataGenerations returns every generation id that still has rows in any data table, with its
// import id. The orphan
// sweep compares it with the markers: a generation with rows and no marker at all lost its marker
// (the marker table was dropped by hand, or with the whole pulse_imported database) and nothing will ever
// read or collect it otherwise. A marker is always written before a generation's first row, so a
// live copy never looks like an orphan.
func (s *Store) DataGenerations(ctx context.Context) (map[string]string, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	out := map[string]string{}
	for _, t := range database.ImportedMirrorTables {
		rows, err := s.conn.Query(ctx, fmt.Sprintf("SELECT DISTINCT toString(gen), toString(import_id) FROM %s.%s", Database, t.Name))
		if err != nil {
			return nil, fmt.Errorf("chimport: data generations of %s: %w", t.Name, err)
		}
		for rows.Next() {
			var g, imp string
			if err := rows.Scan(&g, &imp); err != nil {
				rows.Close()
				return nil, fmt.Errorf("chimport: data generations of %s: scan: %w", t.Name, err)
			}
			out[g] = imp
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("chimport: data generations of %s: %w", t.Name, err)
		}
	}
	return out, nil
}

// MarkedGenerations returns every generation id with a marker row in any state, deleted ones
// included (read without FINAL: a collected generation's rows are already dropped, so its marker
// versions do not make it an orphan, and an in-flight copy is never an orphan).
func (s *Store) MarkedGenerations(ctx context.Context) (map[string]bool, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	rows, err := s.conn.Query(ctx, "SELECT DISTINCT toString(gen) FROM pulse_imported.generations")
	if err != nil {
		return nil, fmt.Errorf("chimport: marked generations: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, fmt.Errorf("chimport: marked generations: scan: %w", err)
		}
		out[g] = true
	}
	return out, rows.Err()
}
