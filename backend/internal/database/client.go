package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XSAM/otelsql"
	_ "github.com/lib/pq" // PostgreSQL driver

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// * Client wraps database connection with atomic pool swapping for
// * zero-downtime Vault credential rotation.
type Client struct {
	dbPtr  atomic.Pointer[sql.DB]
	config *config.Config

	// * The read replica (replica.go): nil when DATABASE_READ_URL is unset; replicaHealthy is
	// * the last health check's verdict and gates every routed read.
	replicaPtr      atomic.Pointer[sql.DB]
	replicaHealthy  atomic.Bool
	replicaURL      atomic.Pointer[string]
	replicaReopenAt atomic.Int64

	// * replicaRecheckInFlight dedupes the immediate health re-check a fallback triggers
	// * (PULSE-223): a dashboard fan-out can push many reads through the same dying replica
	// * in the same instant, and only one of their re-checks needs to actually run.
	replicaRecheckInFlight atomic.Bool

	// * recheckWG tracks the nudgeReplicaHealth background goroutine (review follow-up,
	// * PULSE-223): Close() waits on it so the goroutine never outlives the Client (and, in a
	// * test, never outlives the test) — see closeContext's comment.
	recheckWG sync.WaitGroup

	// * closed, closeMu, closeCtx and closeCancel back closeContext(): the context
	// * nudgeReplicaHealth's background check runs under, cancelled by Close() so a fallback
	// * triggered right before shutdown does not keep probing a replica nobody is routing to
	// * any more. Lazily created (not set by a constructor) because several tests build a
	// * Client with a bare &Client{} literal rather than NewClient/NewClientFromDB.
	closed      atomic.Bool
	closeMu     sync.Mutex
	closeCtx    context.Context
	closeCancel context.CancelFunc

	// * fallbackSemOnce/fallbackSemCh back the pod-wide replica-fallback budget
	// * (replicaFallbackBudget, replica.go): lazily created for the same &Client{}-literal
	// * reason as closeContext above.
	fallbackSemOnce sync.Once
	fallbackSemCh   chan struct{}

	// * The rollup writer's own small pool (writer_pool.go): nil means the writer uses the primary.
	writerPtr atomic.Pointer[sql.DB]

	// * draining is set by BeginDrain (drain.go) when shutdown starts: from then on no pool keeps
	// * idle connections, including a pool a credential rotation opens during the drain.
	draining atomic.Bool

	// irisProducer is the Phase 2 producer client (spec §4) — the chokepoint
	// produces to Iris instead of writing local notification tables. Set at
	// boot via SetIrisProducer. Nil (the Community Edition until it has a
	// sender of its own) spools every notification to the outbox.
	irisProducer messaging.Producer

	// dittofeedRouter decides which messages go through Dittofeed (notifications_events.go). Nil: none do.
	dittofeedRouter DittofeedRouter

	// routedSenders deliver the routed sends Dittofeed hands back, by send key (dittofeed_sends.go). Set at boot
	// via SetRoutedSender and never written while the client serves.
	routedSenders map[notifications.NotificationType]RoutedSender

	// mcpExcludedSources are the import sources the MCP surface withholds (config
	// MCP_EXCLUDED_IMPORT_SOURCES; imported.go, ReadSurface). Set at construction and never
	// written while the client serves reads.
	mcpExcludedSources map[string]bool

	// * Pool health tracking: rate-based wait metric instead of cumulative counter
	poolMu        sync.Mutex
	lastWaitCount int64
	lastCheckTime time.Time
}

// * getDB returns the primary pool wrapped so a plain read made under a WithReadReplica
// * context can be served by the healthy replica (replica.go). Everything else, and every
// * read when no replica is configured, goes to the primary exactly as before.
func (c *Client) getDB() dbHandle {
	return dbHandle{primary: c.dbPtr.Load(), c: c}
}

// * primaryDB is the raw primary pool, for callers that need a *sql.DB.
func (c *Client) primaryDB() *sql.DB {
	return c.dbPtr.Load()
}

// * NewClient creates a new database client using PostgreSQL connection
func NewClient(cfg *config.Config) (*Client, error) {
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL environment variable is required")
	}

	db, err := otelsql.Open("postgres", cfg.DatabaseURL, otelsqlOptions()...)
	if err != nil {
		return nil, fmt.Errorf("failed to open database connection: %w", err)
	}

	configurePool(db, cfg.DBMaxOpenConns, cfg.DBMaxIdleConns)

	// * Set statement_timeout via the connection string so it applies to ALL pooled connections.
	// * The previous approach (db.Exec("SET statement_timeout")) only affected the first connection,
	// * leaving other connections in the pool without the safety net.
	// * NOTE: For this to apply pool-wide, set it at the PostgreSQL role level:
	// *   ALTER ROLE <pulse_user> SET statement_timeout = '15s';
	// * The Exec below is a best-effort fallback for the initial connection.
	if _, err := db.Exec("SET statement_timeout = '15s'"); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to set statement_timeout: %w", err)
	}

	// * Verify the timeout is applied by checking it (this also tests connectivity)
	var timeout string
	if err := db.QueryRow("SHOW statement_timeout").Scan(&timeout); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to verify statement_timeout: %w", err)
	}

	// * Test connection
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	slog.Info("database connected",
		"max_open_conns", cfg.DBMaxOpenConns,
		"max_idle_conns", cfg.DBMaxIdleConns,
		"statement_timeout", timeout,
		"note", "ensure ALTER ROLE <user> SET statement_timeout = '15s' is applied for pool-wide coverage",
	)

	client := &Client{
		config:        cfg,
		lastCheckTime: time.Now(),
	}
	client.dbPtr.Store(db)
	client.SetMCPExcludedImportSources(cfg.MCPExcludedImportSources)
	// * Process-wide, like the Today single-pass config below: every statement renderer reads it
	// * (holds_visibility.go).
	SetHoldsVisibility(!cfg.CerberusHoldsVisibilityOff)
	if cfg.CerberusHoldsVisibilityOff {
		slog.Warn("CERBERUS_HOLDS_VISIBILITY=off: analytics reads show the unmarked rows of convicted sessions (rollback state)")
	}
	client.reopenWriterPool(cfg.DatabaseURL)
	// * PULSE-224: install the Today single-pass runtime config from the validated
	// * TODAY_SINGLE_PASS_* fields. A package-level setting (not a Client field) because the
	// * semaphore it sizes is pod-wide, not per-Client — see today_single_pass.go.
	SetTodaySinglePassConfig(TodaySinglePassConfig{
		Mode: cfg.TodaySinglePass, WorkMem: cfg.TodaySinglePassWorkMem, Timeout: cfg.TodaySinglePassTimeout,
		Concurrency: cfg.TodaySinglePassConcurrency, Statements: cfg.TodaySinglePassStatements,
		ShadowSample: cfg.TodaySinglePassShadowSample,
	})
	// * Asynchronous: a replica that is down must not delay boot; reads use the primary until it is up.
	go client.SetReadReplica(cfg.DatabaseReadURL)
	return client, nil
}

// Reconnect swaps the underlying connection pool with a new one using the
// given database URL. Active queries on the old pool finish normally; the old
// pool is closed after a 10-second grace period.
func (c *Client) Reconnect(databaseURL string) error {
	newDB, err := openPool(databaseURL, c.config.DBMaxOpenConns, c.config.DBMaxIdleConns)
	if err != nil {
		return fmt.Errorf("reconnect: failed to open new pool: %w", err)
	}
	oldDB := c.dbPtr.Swap(newDB)
	// * After the swap, so a drain that began at any point before or during this rotation reaches
	// * the new pool too (BeginDrain sets its flag first, then reads the pool pointers).
	c.applyDrain(newDB)
	c.reopenWriterPool(databaseURL)
	go func() {
		time.Sleep(10 * time.Second)
		oldDB.Close()
		slog.Info("old database pool closed after grace period")
	}()
	slog.Info("database connection pool swapped for credential rotation")
	return nil
}

// openPool creates a new *sql.DB with the same pool settings NewClient uses. INFRA-52: this path
// runs on every Vault credential rotation, and it used to hard-code 60 open / 30 idle, so a pod
// went back to the oversized pool after its first rotation.
func openPool(databaseURL string, maxOpen, maxIdle int) (*sql.DB, error) {
	db, err := otelsql.Open("postgres", databaseURL, otelsqlOptions()...)
	if err != nil {
		return nil, err
	}
	configurePool(db, maxOpen, maxIdle)
	// * db.Exec runs this SET on exactly ONE connection out of the pool — database/sql
	// * does not expose "run this on every connection", and Postgres session settings do
	// * not persist across a pooled connection being returned and re-borrowed. So most
	// * pooled connections carry NO statement_timeout from here and are bounded only by
	// * the caller's ctx (withTimeout's deadline, raised to 25s for the dashboard warmer
	// * via WithRelaxedDeadline — PULSE-201) and, where it is applied, the role-level
	// * `ALTER ROLE … SET statement_timeout` noted above. This is a pre-existing gap, not
	// * something the warmer introduces; it is noted here because the warmer is the first
	// * caller to deliberately run a query past 15s and needed this understood, not fixed.
	if _, err := db.Exec("SET statement_timeout = '15s'"); err != nil {
		db.Close()
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// * NewTestClient creates a Client with a non-nil sql.DB for use in tests
// * that never execute actual queries. Unlike &Client{}, this prevents
// * nil-pointer panics if test code accidentally reaches a database call:
// * every query fails with ErrNoTestDatabase instead of panicking.
// *
// * 🔴 IT MUST NEVER DIAL. It used to open postgres://test:test@localhost/test,
// * i.e. whatever listens on localhost:5432 — and on an operator's machine that
// * is often a `kubectl port-forward` to the production primary. On 02-10-2026
// * local unit-test runs logged 8 `password authentication failed for user
// * "test"` on postgres-main-1 that way. A connector that refuses without any
// * network is the only form that is safe on every machine.
func NewTestClient() *Client {
	db := sql.OpenDB(noDatabaseConnector{})
	c := &Client{lastCheckTime: time.Now()}
	c.dbPtr.Store(db)
	return c
}

// ErrNoTestDatabase is what every query through NewTestClient's handle returns.
var ErrNoTestDatabase = errors.New("database.NewTestClient has no database (use dbtesting.OpenDB for a DB-backed test)")

// noDatabaseConnector is a driver.Connector whose every connection attempt fails
// at once, before any network I/O.
type noDatabaseConnector struct{}

func (noDatabaseConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, ErrNoTestDatabase
}
func (noDatabaseConnector) Driver() driver.Driver { return noDatabaseDriver{} }

type noDatabaseDriver struct{}

func (noDatabaseDriver) Open(string) (driver.Conn, error) { return nil, ErrNoTestDatabase }

// * NewClientFromDB wraps an existing *sql.DB in a Client. Intended for use
// * in test helpers that open their own connections (e.g. dbtesting.OpenDB).
func NewClientFromDB(db *sql.DB) *Client {
	c := &Client{lastCheckTime: time.Now()}
	c.dbPtr.Store(db)
	return c
}

// * GetDB returns the underlying database connection
func (c *Client) GetDB() *sql.DB {
	return c.primaryDB()
}

// * DB returns the underlying *sql.DB for use in cross-package tests and jobs.
func (c *Client) DB() *sql.DB {
	return c.primaryDB()
}

// * HealthCheck checks if the database connection is healthy
// * Also verifies connection pool utilization (Fix 8.2)
func (c *Client) HealthCheck(ctx context.Context) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if err := c.getDB().PingContext(ctx); err != nil {
		return fmt.Errorf("database ping failed: %w", err)
	}
	return nil
}

// * PoolStats holds connection pool statistics for monitoring (Fix 8.2)
type PoolStats struct {
	OpenConnections    int     // * Total open connections (in-use + idle)
	InUseConnections   int     // * Currently executing queries
	IdleConnections    int     // * Idle connections waiting in pool
	WaitCount          int64   // * Total connections waited for
	WaitDuration       float64 // * Total time blocked waiting for connection (seconds)
	MaxOpenConnections int     // * Configured max open connections
}

// * GetPoolStats returns current connection pool statistics for monitoring
// * Use this to track pool utilization and detect exhaustion (Fix 8.2)
func (c *Client) GetPoolStats() PoolStats {
	stats := c.getDB().Stats()
	return PoolStats{
		OpenConnections:    stats.OpenConnections,
		InUseConnections:   stats.InUse,
		IdleConnections:    stats.Idle,
		WaitCount:          stats.WaitCount,
		WaitDuration:       stats.WaitDuration.Seconds(),
		MaxOpenConnections: stats.MaxOpenConnections,
	}
}

// * IsPoolHealthy checks if the connection pool is healthy
// * Returns true if utilization is below 80% and no excessive wait rate
// * Uses rate-based wait metric (waits/sec) instead of cumulative counter
// * which would inevitably exceed any threshold and permanently fail
func (c *Client) IsPoolHealthy() bool {
	stats := c.GetPoolStats()

	// * Check if pool is near exhaustion: connections IN USE above 80% of the ceiling. Open counts
	// * idle ones too, which are capacity, not pressure; with a small ceiling (INFRA-52) a pool
	// * holding its idle connections would read as exhausted while serving nothing.
	if poolNearExhaustion(stats.InUseConnections, stats.MaxOpenConnections) {
		return false
	}

	// * Check wait rate instead of cumulative count
	// * WaitCount is a lifetime counter that never resets, so comparing
	// * against a fixed threshold would eventually always fail
	c.poolMu.Lock()
	now := time.Now()
	elapsed := now.Sub(c.lastCheckTime).Seconds()
	waitDelta := stats.WaitCount - c.lastWaitCount
	c.lastWaitCount = stats.WaitCount
	c.lastCheckTime = now
	c.poolMu.Unlock()

	// * Only check rate if enough time has passed (avoid division by tiny intervals)
	if elapsed >= 1.0 && waitDelta > 0 {
		waitRate := float64(waitDelta) / elapsed
		// * More than 10 new waits per second indicates sustained pool pressure
		if waitRate > 10 {
			return false
		}
	}

	return true
}

// * configurePool applies the pool limits to a new pool. It is the ONE place they are set, used both
// * at boot (NewClient) and on credential rotation (openPool via Reconnect), so the two cannot drift.
// * Pool limits come from config (INFRA-52): postgres-main's 97 usable connections are shared by
// * every service, so a per-pod ceiling must leave room for a rollout's extra pod. A query that finds
// * the pool full waits for a connection inside this process instead of opening one more on the
// * server.
func configurePool(db *sql.DB, maxOpen, maxIdle int) {
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(10 * time.Minute)
}

// * poolNearExhaustion reports whether more than 80% of the pool's ceiling is in use. A ceiling of
// * 0 means unlimited, which is never exhausted.
func poolNearExhaustion(inUse, maxOpen int) bool {
	return maxOpen > 0 && float64(inUse)/float64(maxOpen) > 0.8
}

// * closeContext lazily creates (once) the context nudgeReplicaHealth's background goroutine
// * runs under, so Close() can cancel it promptly instead of letting it run out checkReplica's
// * own 2s timeout after the Client (and, in a test, the test itself) is gone. Safe to call on
// * a Client built with a bare &Client{} literal — several tests do, never going through
// * NewClient/NewClientFromDB — and safe to call AFTER Close(): a goroutine that starts a nudge
// * post-Close gets a context that is already cancelled, never a live one Close() never learns
// * about.
func (c *Client) closeContext() context.Context {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closeCtx == nil {
		c.closeCtx, c.closeCancel = context.WithCancel(context.Background())
		if c.closed.Load() {
			c.closeCancel()
		}
	}
	return c.closeCtx
}

// * Close closes the database connection. It also cancels any in-flight replica-health nudge
// * (nudgeReplicaHealth, replica.go) and WAITS for it to actually exit before returning — a test
// * that calls Close() in t.Cleanup is then guaranteed the goroutine is gone, not merely told to
// * stop, so it cannot still be running (and logging, or touching a pool the test just closed)
// * after the test function has returned.
func (c *Client) Close() error {
	c.closed.Store(true)
	c.closeMu.Lock()
	cancel := c.closeCancel
	c.closeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.recheckWG.Wait()

	if w := c.writerPtr.Swap(nil); w != nil {
		w.Close()
	}
	return c.getDB().Close()
}
