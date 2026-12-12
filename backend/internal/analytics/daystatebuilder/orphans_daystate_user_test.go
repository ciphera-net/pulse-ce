package daystatebuilder_test

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
)

// TestOrphanPassRunsAsTheDaystateUser runs the orphan pass, and the collector pass that calls it
// (GCPass), as the identity production runs them as — pulse_daystate with its production settings
// profile, whose max_execution_time is 60 MAX 180 (.woodpecker/cdc-test.yml creates it) — under the
// deadline production gives the orphan pass (orphanPassTimeout, 5 minutes).
//
// clickhouse-go sends a context deadline as max_execution_time = remaining seconds + 5, so that
// deadline reached the server as about 304 and the profile refused every statement before it ran:
// from 10-10-2026 15:45 UTC every production pass failed at its first listing with code 452
// (pulse_daystate_orphan_gc_failures_total, PulseDaystateGCStale), while every other orphan test
// passed, because they run as the admin user, whose profile has no ceiling.
//
// The test first proves its own premise: under the same deadline a bare SELECT 1 by this identity is
// refused with code 452. Without that control a CI user missing the profile would pass vacuously.
//
// Mutation checks: removing chdeadline.Within from stateSiteIDs fails the direct pass at its first
// listing with code 452; removing it from deleteWithCount fails every table's deletion (its count is
// refused) and the purge at the end.
//
// Env: TEST_CLICKHOUSE_ADDR, CLICKHOUSE_USERNAME / _PASSWORD (the admin: the scratch database and its
// grants), CLICKHOUSE_TEST_DAYSTATE_USERNAME / _PASSWORD, TEST_DATABASE_URL.
func TestOrphanPassRunsAsTheDaystateUser(t *testing.T) {
	user, pass := os.Getenv("CLICKHOUSE_TEST_DAYSTATE_USERNAME"), os.Getenv("CLICKHOUSE_TEST_DAYSTATE_PASSWORD")
	if user == "" {
		t.Skip("CLICKHOUSE_TEST_DAYSTATE_USERNAME not set; skipping the pulse_daystate identity test")
	}
	pg := pgTestDB(t)
	admin := orphanTestCH(t)
	ch := daystateUserCH(t, admin, user, pass)

	passCtx := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), daystatebuilder.OrphanPassTimeout)
		t.Cleanup(cancel)
		return ctx
	}

	// The premise: this identity carries the production ceiling, and the driver still sends the
	// deadline as a setting.
	var one uint8
	if err := ch.QueryRowContext(passCtx(t), `SELECT 1`).Scan(&one); err == nil || !strings.Contains(err.Error(), "452") {
		t.Fatalf("SELECT 1 as %s under a %v deadline: %v; want code 452 (the profile's max_execution_time MAX 180) — "+
			"without it this test proves nothing", user, daystatebuilder.OrphanPassTimeout, err)
	}

	live := insertTestSite(t, pg)
	gone := insertTestSite(t, pg)
	seedEveryTable(t, admin, live, gone)
	hardDeleteSite(t, pg, gone)

	// 1. The pass itself, under the pass's own deadline.
	res, err := daystatebuilder.DeleteOrphanSites(passCtx(t), ch, pg)
	if err != nil {
		t.Fatalf("DeleteOrphanSites as %s under a %v deadline: %v", user, daystatebuilder.OrphanPassTimeout, err)
	}
	if res.Orphans != 1 || res.Deleted != 1 {
		t.Fatalf("pass = %+v, want 1 orphan deleted", res)
	}
	assertRows(t, admin, "hard-deleted", gone, 0)
	assertRows(t, admin, "live", live, 1)

	// 2. The production call site: GCPass gives the orphan pass its deadline (gc.go). The pass must
	// complete without error — pulse_daystate_gc_last_success_timestamp_seconds is what
	// PulseDaystateGCStale reads — and count no orphan failure.
	again := insertTestSite(t, pg)
	seedEveryTable(t, admin, again)
	hardDeleteSite(t, pg, again)
	loop := &daystatebuilder.Loop{
		// RehomeAge so long that the seeded 1970 build times are never due (a rebuild would need
		// pulse.events, which the scratch database does not have).
		Cfg:     &daystatebuilder.Config{RehomeAge: 1_000_000 * time.Hour, GCInterval: time.Minute, OrphanGCEnabled: true},
		CH:      ch,
		PG:      pg,
		Builder: daystate.NewBuilder(ch),
		Ready:   daystatebuilder.NewReadinessState(),
	}
	daystatebuilder.GCLastSuccessTimestamp.Set(0)
	failuresBefore := orphanFailures()
	loop.GCPass(context.Background(), nil)
	if d := orphanFailures() - failuresBefore; d != 0 {
		t.Errorf("GCPass as %s: orphan failures moved by %v, want 0", user, d)
	}
	if testutil.ToFloat64(daystatebuilder.GCLastSuccessTimestamp) == 0 {
		t.Errorf("GCPass as %s did not complete without error (its log names the failing stage)", user)
	}
	assertRows(t, admin, "hard-deleted (GCPass)", again, 0)
	assertRows(t, admin, "live (GCPass)", live, 1)

	// 3. deleteWithCount is shared: the retention purge takes the same clamp, so a deadline given to
	// it cannot break it the same way.
	if _, err := daystatebuilder.PurgeSiteRetention(passCtx(t), ch, live, time.Now()); err != nil {
		t.Fatalf("PurgeSiteRetention as %s under a %v deadline: %v", user, daystatebuilder.OrphanPassTimeout, err)
	}
	assertRows(t, admin, "live (purged)", live, 0)
}

// daystateUserCH connects to admin's scratch database as the pulse_daystate identity, with the
// connection settings cmd/pulse-daystate uses, after granting it on that database what production
// grants it on pulse.ds_* (Infra workloads/clickhouse/clickhouse.yaml; the CI user holds the same
// lines on pulse.*). Revoked again when the test ends.
func daystateUserCH(t *testing.T, admin *sql.DB, user, pass string) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db := currentDatabase(t, admin)
	privileges := "SELECT, INSERT, CREATE TABLE, ALTER DELETE, ALTER UPDATE ON " + db + ".ds_*"
	if _, err := admin.ExecContext(ctx, "GRANT "+privileges+" TO "+user); err != nil {
		t.Fatalf("grant %s on %s: %v", user, db, err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "REVOKE "+privileges+" FROM "+user) })
	ch := chdriver.OpenDB(&chdriver.Options{
		Addr:     []string{os.Getenv("TEST_CLICKHOUSE_ADDR")},
		Auth:     chdriver.Auth{Database: db, Username: user, Password: pass},
		Settings: chdriver.Settings{"use_query_condition_cache": 0},
	})
	t.Cleanup(func() { _ = ch.Close() })
	if err := ch.PingContext(ctx); err != nil {
		t.Fatalf("ping as %s: %v", user, err)
	}
	return ch
}
