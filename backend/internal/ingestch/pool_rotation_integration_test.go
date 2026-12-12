package ingestch

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestPGStoresFollowAPoolSwap: the spool, the accepted counter's store and the drift store keep
// working across a Vault credential rotation (database.Client.Reconnect: a new pool, the old one
// closed ten seconds later). In production on 11-10-2026 every pod's spool, accepted counter and
// freshness row failed with `sql: database is closed` from its first rotation (~53 minutes after
// boot) because cmd/server handed them the boot-time *sql.DB. The control proves the test sees that
// failure: a store on a snapshot of the old pool fails after the swap, the stores on the client's
// GetDB method value do not.
func TestPGStoresFollowAPoolSwap(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	seed := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, seed, dbtesting.SeedOrg(t, seed)).ID

	c, err := database.NewClient(&config.Config{DatabaseURL: dsn, DBMaxOpenConns: 4, DBMaxIdleConns: 2})
	if err != nil {
		t.Fatalf("database.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx := context.Background()
	target := "pool-rotation-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		_, _ = seed.DB().Exec(`DELETE FROM ingest_spool WHERE target = $1`, target)
		_, _ = seed.DB().Exec(`DELETE FROM ingest_drift_days WHERE target = $1`, target)
	})

	spool := NewPGSpool(c.GetDB, "pool-rotation")
	accepted := NewPGAcceptedStore(c.GetDB)
	drift := pgDriftStore{pool: c.GetDB}
	before := c.GetDB()
	snapshot := NewPGSpool(func() *sql.DB { return before }, "pool-rotation-snapshot")

	day := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(time.Now().UnixNano()%8000))
	writer := uuid.NewString()
	exercise := func(stage string, seq int64) {
		t.Helper()
		b := NewBatch(rowsOf(newEvents(site, 1)), time.Now())
		if err := spool.Put(ctx, target, b); err != nil {
			t.Fatalf("%s: spool Put: %v", stage, err)
		}
		if _, err := spool.Stats(ctx, target); err != nil {
			t.Fatalf("%s: spool Stats: %v", stage, err)
		}
		if _, err := spool.OldestVersion(ctx, target); err != nil {
			t.Fatalf("%s: spool OldestVersion (the freshness row's input): %v", stage, err)
		}
		got, err := spool.Claim(ctx, target, "drainer", 10, 1_000_000, time.Minute)
		if err != nil {
			t.Fatalf("%s: spool Claim: %v", stage, err)
		}
		ids := make([]int64, 0, len(got))
		for _, g := range got {
			ids = append(ids, g.SpoolID)
		}
		if err := spool.Delete(ctx, ids); err != nil {
			t.Fatalf("%s: spool Delete: %v", stage, err)
		}
		if _, err := accepted.AddAccepted(ctx, AcceptedFlush{Writer: writer, Seq: seq,
			Counts: []AcceptedCount{{SiteID: site, Day: day, N: 1}}}); err != nil {
			t.Fatalf("%s: AddAccepted: %v", stage, err)
		}
		if _, err := drift.Accepted(ctx, day, day.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("%s: drift Accepted: %v", stage, err)
		}
		if _, err := drift.Spooled(ctx, target, day, day.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("%s: drift Spooled: %v", stage, err)
		}
	}

	exercise("before the rotation", 1)
	if _, err := snapshot.OldestVersion(ctx, target); err != nil {
		t.Fatalf("control before the rotation: %v", err)
	}

	if err := c.Reconnect(dsn); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	// Reconnect closes the old pool after its grace period (10 s); wait until it really is closed.
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := before.PingContext(ctx)
		if err != nil && strings.Contains(err.Error(), "database is closed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the old pool was not closed 30 s after Reconnect (last ping: %v)", err)
		}
		time.Sleep(250 * time.Millisecond)
	}

	// The control: a store holding the boot-time pool is broken now, exactly as in production.
	if _, err := snapshot.OldestVersion(ctx, target); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("control: a store on the pre-rotation snapshot answered %v, want sql: database is closed", err)
	}
	if c.GetDB() == before {
		t.Fatal("Reconnect did not swap the client's pool")
	}

	exercise("after the rotation", 2)

	var n int64
	if err := seed.DB().QueryRow(`SELECT accepted FROM ingest_accepted_daily WHERE site_id = $1 AND day = $2::date`,
		site, day.Format("2006-01-02")).Scan(&n); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("ingest_accepted_daily = %d after one flush on each side of the rotation, want 2", n)
	}
}
