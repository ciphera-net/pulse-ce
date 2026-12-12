// * Package partition manages time-series table partitions for efficient data retention
package partition

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/lib/pq"
)

// * Manager handles partition creation and cleanup for time-series tables
type Manager struct {
	db                        *database.Client
	alerter                   *alerts.Alerter
	interval                  time.Duration
	lock                      *distributed.Lock
	quarantineRetentionMonths int
}

// * NewManager creates a new partition manager
func NewManager(db *database.Client, checkInterval time.Duration, alerter *alerts.Alerter, quarantineRetentionMonths int) *Manager {
	return &Manager{
		db:                        db,
		alerter:                   alerter,
		interval:                  checkInterval,
		quarantineRetentionMonths: quarantineRetentionMonths,
	}
}

// * NewManagerWithLock creates a new partition manager with distributed locking for horizontal scaling
func NewManagerWithLock(db *database.Client, checkInterval time.Duration, alerter *alerts.Alerter, lock *distributed.Lock, quarantineRetentionMonths int) *Manager {
	return &Manager{
		db:                        db,
		alerter:                   alerter,
		interval:                  checkInterval,
		lock:                      lock,
		quarantineRetentionMonths: quarantineRetentionMonths,
	}
}

// RunOnce runs one maintenance pass, as Start does at boot and on every tick (distributed lock
// included).
func (m *Manager) RunOnce(ctx context.Context) { m.runWithLock(ctx) }

// * Start begins the partition maintenance loop
func (m *Manager) Start(ctx context.Context) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	// * Run immediately on start
	m.runWithLock(ctx)

	// * Then run on interval
	for {
		select {
		case <-ctx.Done():
			slog.Info("partition manager stopped")
			return
		case <-ticker.C:
			m.runWithLock(ctx)
		}
	}
}

// * runWithLock runs partition maintenance with distributed locking if configured
func (m *Manager) runWithLock(ctx context.Context) {
	if m.lock == nil {
		m.maintainPartitions(ctx)
		return
	}

	err := m.lock.WithLock(ctx, "partition-manager", 30*time.Minute, func() error {
		m.maintainPartitions(ctx)
		return nil
	})
	if err != nil {
		slog.Error("partition manager lock error", "error", err)
	}
}

// * maintainPartitions creates new partitions and drops expired ones
func (m *Manager) maintainPartitions(ctx context.Context) {
	slog.Info("starting partition maintenance")

	// * Step 1: Create partitions for upcoming months
	if err := m.createUpcomingPartitions(ctx); err != nil {
		slog.Error("failed to create upcoming partitions", "error", err)
		m.alerter.Fire(alerts.Alert{
			Type:     alerts.PartitionCreationFailed,
			Severity: alerts.Critical,
			Title:    "Partition creation failed",
			Details:  fmt.Sprintf("Failed to create upcoming monthly partition: %v", err),
		})
	}

	// * Step 2: Drop expired partitions based on site retention policies
	if err := m.dropExpiredPartitions(ctx); err != nil {
		slog.Error("failed to drop expired partitions", "error", err)
		m.alerter.Fire(alerts.Alert{
			Type:     alerts.PartitionDropFailed,
			Severity: alerts.Error,
			Title:    "Partition drop failed",
			Details:  fmt.Sprintf("Failed to drop expired partitions: %v", err),
		})
	}

	slog.Info("partition maintenance completed")
	m.reportHeadroom(ctx)
}

// eventsPartitioned reports whether this process maintains Postgres `events`' partitions — creates
// them ahead, drops them past retention, reports their headroom. Only while Postgres is its system of
// record: without the ingest cut (staging, local development, which keep the Postgres engine and
// write `events`). Under the cut (Phase 4 §4A.15) ClickHouse pulse.events is the system of record,
// Postgres `events` receives no row and is dropped by hand after a backup-retention cycle, so the
// manager leaves it alone: creating partitions for a table nothing writes only grows its catalogue,
// and after the drop every statement on it would fail. (R2 had removed `events` from the manager
// outright, which left a process without the cut writing `events` until its last partition ran out.)
func eventsPartitioned() bool { return !database.PostgresEventsRetired() }

// * createUpcomingPartitions creates partitions for the next 3 months (`events`: only without the
// * ingest cut, eventsPartitioned).
func (m *Manager) createUpcomingPartitions(ctx context.Context) error {
	if eventsPartitioned() {
		query := `SELECT create_monthly_partition($1)`
		for i := 1; i <= 3; i++ {
			if _, err := m.db.GetDB().ExecContext(ctx, query, i); err != nil {
				return fmt.Errorf("failed to create partition %d months ahead: %w", i, err)
			}
		}
	}

	// * Create GSC data partitions: 16 months back + 3 months ahead
	queryGSC := `SELECT create_monthly_partition_gsc($1)`
	for i := -16; i <= 3; i++ {
		if _, err := m.db.GetDB().ExecContext(ctx, queryGSC, i); err != nil {
			return fmt.Errorf("failed to create gsc partition %d months offset: %w", i, err)
		}
	}

	// * Create GSC countries partitions
	queryGSCCountries := `SELECT create_monthly_partition_gsc_countries($1)`
	for i := -16; i <= 3; i++ {
		if _, err := m.db.GetDB().ExecContext(ctx, queryGSCCountries, i); err != nil {
			return fmt.Errorf("failed to create gsc_countries partition %d months offset: %w", i, err)
		}
	}

	// * Create GSC devices partitions
	queryGSCDevices := `SELECT create_monthly_partition_gsc_devices($1)`
	for i := -16; i <= 3; i++ {
		if _, err := m.db.GetDB().ExecContext(ctx, queryGSCDevices, i); err != nil {
			return fmt.Errorf("failed to create gsc_devices partition %d months offset: %w", i, err)
		}
	}

	// * Create GSC daily-totals partitions
	queryGSCDaily := `SELECT create_monthly_partition_gsc_daily($1)`
	for i := -16; i <= 3; i++ {
		if _, err := m.db.GetDB().ExecContext(ctx, queryGSCDaily, i); err != nil {
			return fmt.Errorf("failed to create gsc_daily partition %d months offset: %w", i, err)
		}
	}

	// * The finer Search Console tables (migration 294): rows by keyword, page, country and device, and exact totals
	// * by country and device, for each kind of result. The same window as the other Search tables.
	for _, fn := range []string{"create_monthly_partition_gsc_totals", "create_monthly_partition_gsc_rows"} {
		for i := -16; i <= 3; i++ {
			if _, err := m.db.GetDB().ExecContext(ctx, `SELECT `+fn+`($1)`, i); err != nil {
				return fmt.Errorf("failed to create %s partition %d months offset: %w", strings.TrimPrefix(fn, "create_monthly_partition_"), i, err)
			}
		}
	}

	// * Create quarantined_events partitions (forensic/bot-detection data, short window)
	queryQuarantine := `SELECT create_monthly_partition_quarantine($1)`
	for i := 1; i <= 3; i++ {
		if _, err := m.db.GetDB().ExecContext(ctx, queryQuarantine, i); err != nil {
			return fmt.Errorf("failed to create quarantine partition %d months ahead: %w", i, err)
		}
	}

	return nil
}

// dropExpiredPartitions drops partitions past retention, for every partitioned table.
//
// ⚠️ IT DOES NOT STOP AT THE FIRST FAILURE, deliberately. Until 04-08-2026 each table's
// error returned immediately, so a single broken drop_expired_partitions_* function meant
// every table after it was silently skipped for that day — and the day after, and so on.
// The tables are independent; one failing is no reason to retain data in the others past
// its window. Each failure is counted against its own `table` label and the errors are
// joined, so the alert names every table that failed rather than only the first.
//
// This is the one behaviour worth keeping from internal/retention's duplicate copy of this
// logic, which was removed the same day (see the note in retention/purge.go's purgeAll).
func (m *Manager) dropExpiredPartitions(ctx context.Context) error {
	sites, err := m.db.ListSitesWithRetention(ctx)
	if err != nil {
		return err
	}
	if len(sites) == 0 {
		return nil
	}

	// * Keep data at least as long as the site with the LONGEST retention.
	var maxRetention int
	for _, s := range sites {
		if s.DataRetentionMonths > maxRetention {
			maxRetention = s.DataRetentionMonths
		}
	}

	var errs []error
	for _, t := range dropTargets(maxRetention, m.quarantineRetentionMonths) {
		var dropped int
		q := fmt.Sprintf("SELECT %s($1)", t.fn)
		if err := m.db.GetDB().QueryRowContext(ctx, q, t.retention).Scan(&dropped); err != nil {
			metrics.PartitionDropFailures.WithLabelValues("partition_manager", t.label).Inc()
			slog.Error("failed to drop expired partitions",
				"table", t.label, "retention_months", t.retention, "error", err)
			errs = append(errs, fmt.Errorf("%s: %w", t.label, err))
			continue // keep going — the other tables are independent
		}
		if dropped > 0 {
			slog.Info("dropped expired partitions",
				"table", t.label, "count", dropped, "retention_months", t.retention)
		}
	}

	return errors.Join(errs...)
}

// dropTarget is one partitioned table's retention drop.
type dropTarget struct {
	label     string // the `table` label on pulse_partition_drop_failures_total
	fn        string
	retention int
}

// dropTargets are the tables whose expired partitions a pass drops. Analytics tables share
// maxRetention. Quarantine has its own, shorter window: forensic data lives as long as it is
// operationally useful, not as long as analytics. `events` only without the ingest cut
// (eventsPartitioned): under it retention of the events is ClickHouse's (eventstore,
// internal/retention).
func dropTargets(maxRetention, quarantineRetentionMonths int) []dropTarget {
	var out []dropTarget
	if eventsPartitioned() {
		out = append(out, dropTarget{"events", "drop_expired_partitions", maxRetention})
	}
	return append(out,
		dropTarget{"gsc", "drop_expired_partitions_gsc", maxRetention},
		dropTarget{"gsc_countries", "drop_expired_partitions_gsc_countries", maxRetention},
		dropTarget{"gsc_devices", "drop_expired_partitions_gsc_devices", maxRetention},
		dropTarget{"gsc_daily", "drop_expired_partitions_gsc_daily", maxRetention},
		dropTarget{"gsc_totals", "drop_expired_partitions_gsc_totals", maxRetention},
		dropTarget{"gsc_rows", "drop_expired_partitions_gsc_rows", maxRetention},
		dropTarget{"quarantine", "drop_expired_partitions_quarantine", quarantineRetentionMonths},
	)
}

// headroomParents are the partitioned parents whose headroom a pass reports (`events` only without
// the ingest cut, eventsPartitioned).
func headroomParents() []string {
	var out []string
	if eventsPartitioned() {
		out = append(out, "events")
	}
	return append(out, "quarantined_events", "gsc_data", "gsc_countries", "gsc_devices", "gsc_daily", "gsc_totals", "gsc_rows")
}

// * reportHeadroom sets the headroom gauge for each partitioned parent.
func (m *Manager) reportHeadroom(ctx context.Context) {
	const q = `
      SELECT parent, max(upper_bound) AS furthest FROM (
        SELECT inhparent::regclass::text AS parent,
               (regexp_match(pg_get_expr(c.relpartbound, c.oid), 'TO \(''([0-9-]+)'))[1]::date AS upper_bound
        FROM pg_inherits i JOIN pg_class c ON c.oid=i.inhrelid
        WHERE inhparent::regclass::text = ANY($1)
      ) s GROUP BY parent`
	rows, err := m.db.GetDB().QueryContext(ctx, q, pq.Array(headroomParents()))
	if err != nil {
		slog.Error("failed to compute partition headroom", "error", err)
		return
	}
	defer rows.Close()
	now := time.Now().UTC()
	for rows.Next() {
		var parent string
		var furthest time.Time
		if err := rows.Scan(&parent, &furthest); err != nil {
			slog.Error("headroom scan failed", "error", err)
			continue
		}
		metrics.PartitionHeadroomMonths.WithLabelValues(parent).Set(float64(monthsBetween(now, furthest)))
	}
	if err := rows.Err(); err != nil {
		slog.Error("headroom rows iteration failed", "error", err)
		return
	}
	// Freshness for the gauge above: stamped only on a pass that read rows cleanly, so
	// `time() - this` detects both a stopped manager (gauge frozen at its last healthy
	// value) and a pass that never completed. See the metric's own comment for why it is a
	// plain Gauge rather than a Vec.
	metrics.PartitionHeadroomLastSuccess.SetToCurrentTime()
}
