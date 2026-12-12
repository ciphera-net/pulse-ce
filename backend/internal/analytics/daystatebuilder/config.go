package daystatebuilder

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// Config is cmd/pulse-daystate's whole configuration surface — deliberately its own
// small struct, not internal/config.Config, the same reasoning internal/cdc/config.go
// gives for CDC's Config: this binary needs a Postgres DSN (site timezones/retention —
// never mirrored to ClickHouse) and a ClickHouse address, and nothing else the server's
// loader requires.
type Config struct {
	DatabaseURL string

	ClickHouseAddr     string
	ClickHouseUser     string
	ClickHousePassword string
	ClickHouseDatabase string

	// OpenDayEnabled is DAYSTATE_OPEN_DAY=off|on (strict-parsed like
	// internal/cdc's CDC_DIRTY_MARKERS, default/unset=off — the shared contract's own
	// wording). off: TierOpenDay never fires, and no row is ever read from or written to
	// daystate_site_views by this process either (RecordSiteView is the read path's own
	// call, not gated by this flag — see viewed.go).
	OpenDayEnabled bool
	// OpenDayWindow is how far back "recently viewed" looks (design §4.9 Phase 4: "a
	// dashboard view in the last 30 min").
	OpenDayWindow time.Duration

	// RecentClosedDays/BackfillDays feed SchedulingParams (scheduler.go) directly.
	RecentClosedDays int
	BackfillDays     int

	// RowBudget overrides daystate.DefaultRowBudget when set (0 = use the default).
	RowBudget uint64

	// TickInterval is how often an idle loop (no stale work found) polls again.
	TickInterval time.Duration
	// RetentionInterval is how often the retention + GC pass (retention.go) runs.
	RetentionInterval time.Duration
	// RetentionEnabled is DAYSTATE_RETENTION_ENABLED=off|on (strict-parsed, same convention
	// and default as CDC_DIRTY_MARKERS/DAYSTATE_OPEN_DAY — unset/off, never a silent "on").
	// off: Loop's retention branch is a complete no-op, every tick, forever — see its own
	// comment. Review finding: Loop used to run RunRetention unconditionally, and its
	// lastRetention zero-value means the VERY FIRST tick always qualifies ("time since the
	// zero time" is always >= any RetentionInterval) — so bringing this binary up at all,
	// regardless of DASHBOARD_CH_DAYSTATE/DAYSTATE_OPEN_DAY, ran a synchronous, real DELETE
	// against every site's state (and, until 11-10-2026, against the shared production CDC
	// mirror pulse.events too — that DELETE is gone: events have one deletion path,
	// internal/retention) for every site with a non-zero data_retention_months within seconds
	// of the pod starting. This flag makes a first deploy (backfill only) genuinely inert on
	// that front, exactly like every other destructive-by-default surface in this estate gates
	// itself.
	RetentionEnabled bool

	// GCInterval is how often the superseded-generation collector (gc.go) runs:
	// DAYSTATE_GC_INTERVAL, default 10m. Independent of RetentionEnabled on purpose — the GC
	// removes only state no read can still be pinning (gc.go's grace rule), never a mirror row,
	// and without it every rebuild of an open day (~33 s) adds a generation that stays on disk
	// and in every merge's scan forever (PULSE-296). Must be > 0.
	GCInterval time.Duration
	// CensusInterval is how often the staleness census (census.go) reads every site's days and sets
	// pulse_daystate_stale_days / pulse_daystate_oldest_stale_seconds: DAYSTATE_CENSUS_INTERVAL,
	// default 1m. A census costs what one idle sweep costs (an idle sweep runs every TickInterval).
	// Must be > 0.
	CensusInterval time.Duration
	// RehomeAge is how old a (site, day)'s live settling generation may get before the GC
	// rebuilds it so it stops pinning an old build-hour partition: DAYSTATE_REHOME_AGE, default
	// 2h. Must be > 0.
	RehomeAge time.Duration
	// OrphanGCEnabled is DAYSTATE_ORPHAN_GC=on|off: whether each collector pass also removes the
	// per-day state of sites that no longer exist in Postgres (orphans.go). DEFAULT ON, unlike
	// DAYSTATE_RETENTION_ENABLED and DAYSTATE_OPEN_DAY: it deletes only state no read can reach (a
	// deleted site has no dashboard), never a mirror row and never a site Postgres still has,
	// soft-deleted ones included, and it is the only path that erases a deleted site's state at all;
	// `off` is the kill switch. The zero value is false, so a Config built by hand (every test)
	// never runs it against a shared ClickHouse by accident; Load sets the default.
	OrphanGCEnabled bool

	// IngestCut is INGEST_TARGET=clickhouse (Phase 4 step 7, design §4A.9 item 3, §4A.14): the same
	// variable and values as pulse-backend's, strict. Set, every build reads the ingest writer's
	// watermark (daystate.IngestWatermark: nanoseconds) instead of pulse-cdc's (a WAL LSN), because
	// the rows and their dirty markers now come from the ingest writer. It must be switched together
	// with pulse-backend's, after it (the order is in the design's rollout).
	IngestCut bool

	HealthAddr string
}

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// Load reads the environment into a Config. DATABASE_URL and CLICKHOUSE_URL are the only
// two required values, mirroring internal/cdc.Load's "everything else has a workable
// default" contract.
func Load() (*Config, error) {
	cfg := &Config{
		DatabaseURL:        getEnv("DATABASE_URL", ""),
		ClickHouseAddr:     getEnv("CLICKHOUSE_URL", ""),
		ClickHouseUser:     getEnv("CLICKHOUSE_DAYSTATE_USER", getEnv("CLICKHOUSE_USER", "pulse_daystate")),
		ClickHousePassword: getEnv("CLICKHOUSE_DAYSTATE_PASSWORD", getEnv("CLICKHOUSE_PASSWORD", "")),
		ClickHouseDatabase: getEnv("CLICKHOUSE_DATABASE", "pulse"),
		HealthAddr:         getEnv("DAYSTATE_HEALTH_ADDR", ":8090"),
	}
	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("FATAL: DATABASE_URL is required")
	}
	if cfg.ClickHouseAddr == "" {
		return nil, fmt.Errorf("FATAL: CLICKHOUSE_URL is required")
	}
	return withSettings(cfg)
}

// ForServer is the configuration of the builder the Community Edition runs inside its server
// (cmd/server/community.go): the server's own Postgres and ClickHouse connection, given here, and every
// DAYSTATE_* setting read as Load reads it. It has no health listener of its own: the server answers for the
// process.
func ForServer(databaseURL, clickHouseAddr, clickHouseUser, clickHousePassword, clickHouseDatabase string) (*Config, error) {
	cfg := &Config{
		DatabaseURL:        databaseURL,
		ClickHouseAddr:     clickHouseAddr,
		ClickHouseUser:     clickHouseUser,
		ClickHousePassword: clickHousePassword,
		ClickHouseDatabase: clickHouseDatabase,
	}
	if cfg.DatabaseURL == "" || cfg.ClickHouseAddr == "" {
		return nil, fmt.Errorf("FATAL: the day-state builder needs the server's DATABASE_URL and CLICKHOUSE_ADDR")
	}
	if cfg.ClickHouseDatabase == "" {
		cfg.ClickHouseDatabase = "pulse"
	}
	return withSettings(cfg)
}

// byEdition is an unset setting's value: Cloud's code default, or in the Community Edition the value Cloud's own
// builder runs with in production (its pulse-daystate-config, read 08-12-2026), so a self-hosted server starts
// from the measured configuration instead of the cautious first-deploy defaults (open day and retention off).
func byEdition[T any](cloud, community T) T {
	if edition.IsCommunity() {
		return community
	}
	return cloud
}

// withSettings reads every DAYSTATE_* setting (and INGEST_TARGET) into cfg.
func withSettings(cfg *Config) (*Config, error) {
	// * The schedule's three settings are read by ScheduleFromEnv, the one reader the API server uses too, so the
	// * builder and the server's view of it cannot parse them differently.
	sched, err := ScheduleFromEnv()
	if err != nil {
		return nil, err
	}
	cfg.OpenDayEnabled, cfg.RecentClosedDays, cfg.BackfillDays = sched.OpenDayEnabled, sched.RecentClosedDays, sched.BackfillDays
	cfg.OpenDayWindow, err = parseDuration("DAYSTATE_OPEN_DAY_WINDOW", byEdition(30*time.Minute, 24*time.Hour))
	if err != nil {
		return nil, err
	}
	rowBudget, err := parseNonNegativeInt("DAYSTATE_ROW_BUDGET", byEdition(0, 600_000))
	if err != nil {
		return nil, err
	}
	cfg.RowBudget = uint64(rowBudget)
	cfg.TickInterval, err = parseDuration("DAYSTATE_TICK_INTERVAL", 5*time.Second)
	if err != nil {
		return nil, err
	}
	cfg.RetentionInterval, err = parseDuration("DAYSTATE_RETENTION_INTERVAL", 24*time.Hour)
	if err != nil {
		return nil, err
	}
	cfg.RetentionEnabled, err = parseRetentionEnabledFlag(getEnv("DAYSTATE_RETENTION_ENABLED", byEdition("", "on")))
	if err != nil {
		return nil, err
	}
	cfg.GCInterval, err = parseDuration("DAYSTATE_GC_INTERVAL", 10*time.Minute)
	if err != nil {
		return nil, err
	}
	if cfg.GCInterval <= 0 {
		return nil, fmt.Errorf("FATAL: DAYSTATE_GC_INTERVAL must be > 0, got %s", cfg.GCInterval)
	}
	cfg.CensusInterval, err = parseDuration("DAYSTATE_CENSUS_INTERVAL", time.Minute)
	if err != nil {
		return nil, err
	}
	if cfg.CensusInterval <= 0 {
		return nil, fmt.Errorf("FATAL: DAYSTATE_CENSUS_INTERVAL must be > 0, got %s", cfg.CensusInterval)
	}
	cfg.RehomeAge, err = parseDuration("DAYSTATE_REHOME_AGE", byEdition(2*time.Hour, time.Hour))
	if err != nil {
		return nil, err
	}
	if cfg.RehomeAge <= 0 {
		return nil, fmt.Errorf("FATAL: DAYSTATE_REHOME_AGE must be > 0, got %s", cfg.RehomeAge)
	}
	cfg.OrphanGCEnabled, err = parseOrphanGCFlag(getEnv("DAYSTATE_ORPHAN_GC", ""))
	if err != nil {
		return nil, err
	}
	cfg.IngestCut, err = parseIngestTarget(getEnv("INGEST_TARGET", ""))
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

// parseIngestTarget strict-parses INGEST_TARGET exactly as pulse-backend's config.ParseIngestTarget
// does: "postgres" is before the cut, "clickhouse" after it, anything else refuses to start. Unset is
// before the cut in Cloud and after it in the Community Edition, whose analytics live in ClickHouse from
// the first event.
func parseIngestTarget(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "":
		return edition.IsCommunity(), nil
	case "postgres":
		return false, nil
	case "clickhouse":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: INGEST_TARGET must be exactly \"postgres\", \"clickhouse\" or empty, got %q", raw)
	}
}

// parseRetentionEnabledFlag strict-parses DAYSTATE_RETENTION_ENABLED exactly like
// parseOpenDayFlag parses DAYSTATE_OPEN_DAY: "off", "on" or empty (unset, meaning off) are the
// only accepted values; anything else is a startup error, never a silent fallback.
func parseRetentionEnabledFlag(raw string) (bool, error) {
	switch raw {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: DAYSTATE_RETENTION_ENABLED must be exactly \"off\", \"on\" or empty, got %q", raw)
	}
}

// parseOrphanGCFlag strict-parses DAYSTATE_ORPHAN_GC: "on", "off" or empty (unset, meaning ON —
// see OrphanGCEnabled) are the only accepted values; anything else is a startup error, never a
// silent fallback.
func parseOrphanGCFlag(raw string) (bool, error) {
	switch raw {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("FATAL: DAYSTATE_ORPHAN_GC must be exactly \"on\", \"off\" or empty, got %q", raw)
	}
}

// parseOpenDayFlag strict-parses DAYSTATE_OPEN_DAY exactly like
// internal/cdc.parseDirtyMarkersFlag parses CDC_DIRTY_MARKERS: "off", "on" or empty
// (unset, meaning off) are the only accepted values; anything else is a startup error,
// never a silent fallback.
func parseOpenDayFlag(raw string) (bool, error) {
	switch raw {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("FATAL: DAYSTATE_OPEN_DAY must be exactly \"off\", \"on\" or empty, got %q", raw)
	}
}

func parseNonNegativeInt(key string, def int) (int, error) {
	v := getEnv(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("FATAL: %s must be a non-negative integer, got %q", key, v)
	}
	return n, nil
}

func parseDuration(key string, def time.Duration) (time.Duration, error) {
	v := getEnv(key, "")
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("FATAL: %s is not a duration (%q): %w", key, v, err)
	}
	return d, nil
}
