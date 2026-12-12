// Package chwriter is pulse-backend's ClickHouse WRITE identity (CLICKHOUSE_WRITER_USERNAME /
// CLICKHOUSE_WRITER_PASSWORD), separate from the dashboard engine's read-only one (chdash,
// pulse_dashboard: readonly=2, which ClickHouse refuses every INSERT and DDL whatever is granted).
//
// It writes the tables pulse-backend itself derives and nothing else; today those are
// pulse.page_daily (PUL-17 Phase 2, page_daily.go) and pulse.funnel_daily (funnel_daily.go). The
// ClickHouse user behind it is granted SELECT, INSERT, ALTER DELETE and CREATE TABLE on exactly
// those tables (Infra/Kubernetes/workloads/clickhouse/clickhouse.yaml), the per-table scoping the
// pulse_cdc and pulse_daystate identities already use.
//
// Like chdash, this package owns no SQL text: the statements are database.PageDailyCH*SQL and
// database.FunnelDailyCH*SQL, next to the Postgres twins they must agree with. This package is the driver plumbing: the native-protocol
// pool, parameter binding (clickhouse.Named, never interpolation) and the batch insert.
package chwriter

import (
	"context"
	_ "embed"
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

//go:embed funnel_daily_schema.sql
var funnelDailySchemaSQL string

// tableSchema is one table's DDL. Each is applied, and remembered as applied, ON ITS OWN: a writer
// user that lacks one table's grant (a rollout that deployed before the grant) fails that table's
// writes and never the other's.
type tableSchema struct {
	name string
	sql  string
}

var (
	pageDailySchema   = tableSchema{name: "page_daily", sql: schemaSQL}
	funnelDailySchema = tableSchema{name: "funnel_daily", sql: funnelDailySchemaSQL}
	allSchemas        = []tableSchema{pageDailySchema, funnelDailySchema}
)

// Config is the writer's connection configuration. Addr and Database are the dashboard engine's
// (CLICKHOUSE_ADDR, CLICKHOUSE_DATABASE): one ClickHouse, two identities.
type Config struct {
	Addr               []string
	Database           string
	Username, Password string
	DialTimeout        time.Duration
	// MaxOpenConns bounds the pool. The aggregator writes from up to 10 workers at once
	// (WorkerPoolConfig.MaxWorkers), each one day at a time.
	MaxOpenConns int
}

// Client is the writer's pool. Open dials lazily, so a ClickHouse outage at boot costs the first
// write an error (the day stays due) and never the process.
type Client struct {
	conn chdriver.Conn

	// schemaMu/schemaApplied: a table's schema is applied on its first write and again after a
	// failure, never after it once succeeded — a boot-time apply against an unreachable server
	// would otherwise leave the table missing until the next restart. Keyed by table.
	schemaMu      sync.Mutex
	schemaApplied map[string]bool
}

// Open builds the pool without contacting ClickHouse.
func Open(cfg Config) (*Client, error) {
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
	})
	if err != nil {
		return nil, fmt.Errorf("chwriter: open: %w", err)
	}
	return &Client{conn: conn, schemaApplied: map[string]bool{}}, nil
}

// Close releases the pool.
func (c *Client) Close() error { return c.conn.Close() }

// Ping checks that ClickHouse answers to this identity.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	return c.conn.Ping(ctx)
}

// ApplySchema runs every table's DDL (CREATE TABLE IF NOT EXISTS pulse.page_daily and
// pulse.funnel_daily), each on its own: one table's failure does not stop the next, and the error
// names every table that failed. Idempotent.
func (c *Client) ApplySchema(ctx context.Context) error {
	var errs []error
	for _, s := range allSchemas {
		if err := c.ensure(ctx, s); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Client) applyOne(ctx context.Context, s tableSchema) error {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	for _, stmt := range splitSQLStatements(s.sql) {
		if err := c.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("chwriter: apply %s schema statement %q: %w", s.name, firstLine(stmt), err)
		}
	}
	return nil
}

// ensure applies one table's schema once per process, retrying on the next call after a failure.
func (c *Client) ensure(ctx context.Context, s tableSchema) error {
	c.schemaMu.Lock()
	defer c.schemaMu.Unlock()
	if c.schemaApplied[s.name] {
		return nil
	}
	if err := c.applyOne(ctx, s); err != nil {
		return err
	}
	c.schemaApplied[s.name] = true
	return nil
}

// ensureSchema is page_daily's schema (the table every page_daily method touches).
func (c *Client) ensureSchema(ctx context.Context) error { return c.ensure(ctx, pageDailySchema) }

// ensureFunnelDailySchema is funnel_daily's schema (the table every funnel_daily method touches).
func (c *Client) ensureFunnelDailySchema(ctx context.Context) error {
	return c.ensure(ctx, funnelDailySchema)
}

// splitSQLStatements/firstLine: a third small copy of internal/cdc's and daystate's helpers of the
// same name, for the reason daystate's copy gives — the schema files share no lifecycle, and four
// lines of comment stripping do not justify an import edge between unrelated packages.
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
