package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/partition"
)

// TestPartitionManagerMaintainsEventsWithoutTheCut runs one partition-maintenance pass in each mode
// against a migrated database of its own (Phase 4 §4A.15; staging keeps the Postgres engine and writes
// `events`). Without the cut the pass creates `events`' partition three months ahead, drops its expired
// ones and reports its headroom; with the cut declared it does none of the three — no statement names
// the table or its partition functions, the partition is not created and the gauge is not touched —
// while quarantined_events is maintained in both. TestCutTouchesNoPostgresEvents runs the cut's pass
// against a database with the table dropped.
//
// Mutation checks: the manager leaving `events` alone without the cut, or maintaining it under the
// cut (eventsPartitioned either way round), fails here.
func TestPartitionManagerMaintainsEventsWithoutTheCut(t *testing.T) {
	if testing.Short() {
		t.Skip("migrates a database of its own; not in -short")
	}
	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("DATABASE_URL not set; skipping the partition manager's two modes")
	}
	dsn := freshDatabase(t, base, false)
	recDB, rec := openRecordedPostgres(t, dsn)
	db := database.NewClientFromDB(recDB)
	plain, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	ctx := context.Background()

	// * A site, so the pass has a retention to drop by.
	org, site := uuid.NewString(), uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'P', $2, now(), now())`, []any{org, org}},
		{`INSERT INTO sites (id, user_id, domain, name, slug, organization_id) VALUES ($1, $2, $3, 'P', $3, $4)`, []any{site, uuid.NewString(), "p-" + site[:8] + ".example", org}},
	} {
		if _, err := plain.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	// * Three whole months from the first of this month, as create_monthly_partition counts them. AddDate from today
	// * normalises a day the target month lacks: on 29 November, three months ahead is "29 February 2027", which is
	// * 1 March, and the test expected a March partition the pass never makes (red on 29 and 30 November 2026).
	now := time.Now().UTC()
	ahead := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 3, 0)
	partitionName := fmt.Sprintf("events_y%04dm%02d", ahead.Year(), int(ahead.Month()))
	quarantineName := fmt.Sprintf("quarantined_events_y%04dm%02d", ahead.Year(), int(ahead.Month()))
	exists := func(name string) bool {
		var ok bool
		if err := plain.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	reset := func() {
		// * The partitions three months ahead are what a pass creates; start each mode without them.
		for _, n := range []string{partitionName, quarantineName} {
			if _, err := plain.Exec(`DROP TABLE IF EXISTS ` + n); err != nil {
				t.Fatalf("drop %s: %v", n, err)
			}
		}
		metrics.PartitionHeadroomMonths.WithLabelValues("events").Set(-1)
	}
	pass := func() []string {
		s0, _ := rec.mark()
		partition.NewManager(db, time.Hour, alerts.New(nil, &config.Config{}), 3).RunOnce(ctx)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return append([]string(nil), rec.stmts[s0:]...)
	}
	has := func(stmts []string, sub string) bool {
		for _, q := range stmts {
			if strings.Contains(q, sub) {
				return true
			}
		}
		return false
	}

	// ── Without the cut: `events` is maintained. ──
	reset()
	database.SetPostgresEventsRetired(false)
	s0, e0 := rec.mark()
	stmts := pass()
	if !exists(partitionName) {
		t.Errorf("without the cut the pass did not create %s", partitionName)
	}
	if !has(stmts, "drop_expired_partitions(") {
		t.Error("without the cut the pass did not drop events' expired partitions")
	}
	if g := testutil.ToFloat64(metrics.PartitionHeadroomMonths.WithLabelValues("events")); g < 3 {
		t.Errorf("without the cut events' headroom = %v; want at least 3 months", g)
	}
	if !exists(quarantineName) {
		t.Errorf("without the cut the pass did not create %s", quarantineName)
	}
	if _, errs := rec.mark(); errs != e0 {
		t.Errorf("the pass without the cut failed a statement: %v", rec.touches(s0, e0))
	}

	// ── With the cut declared: `events` is left alone. ──
	reset()
	database.SetPostgresEventsRetired(true)
	s0, e0 = rec.mark()
	pass()
	rec.assertNoTouch(t, "the partition pass under the cut", s0, e0)
	if exists(partitionName) {
		t.Errorf("under the cut the pass created %s", partitionName)
	}
	if g := testutil.ToFloat64(metrics.PartitionHeadroomMonths.WithLabelValues("events")); g != -1 {
		t.Errorf("under the cut the pass reported events' headroom (%v)", g)
	}
	if !exists(quarantineName) {
		t.Errorf("under the cut the pass did not create %s: quarantined_events is still maintained", quarantineName)
	}
}
