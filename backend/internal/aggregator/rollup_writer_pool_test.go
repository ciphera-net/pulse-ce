package aggregator_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The rollup writer begins its transactions on its own pool (database/writer_pool.go, INFRA-110):
// the client below has a CLOSED primary pool, so the write can only succeed if it used the
// writer's pool. Reverting rollups.go to db.GetDB().BeginTx fails it with "sql: database is
// closed".
func TestRollupWriterBeginsOnItsOwnPool(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("partition: %v", err)
	}
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	start, end := day, day.AddDate(0, 0, 1)
	seedRollupEvent(t, c, site.ID, rollupEvent{
		sessionID: "writer-pool-s", visitorID: "writer-pool-v", path: "/pool", country: "DE", browser: "Chrome",
		ts: day.Add(30 * time.Second),
	})
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	dsn := os.Getenv("TEST_DATABASE_URL")
	writer, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open writer pool: %v", err)
	}
	defer writer.Close()
	closedPrimary, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open primary: %v", err)
	}
	closedPrimary.Close()

	client := database.NewClientFromDB(closedPrimary)
	client.SetWriterPool(writer)
	if _, err := aggregator.WriteKindRollupForDay(ctx, client, aggregator.RollupKindFunnels, site.ID, start, end, aggregator.DayKindToday); err != nil {
		t.Fatalf("WriteKindRollupForDay with a closed primary and an open writer pool: %v (the writer is not using its own pool)", err)
	}
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM rollup_state WHERE site_id = $1 AND kind = 'funnels' AND computed_at IS NOT NULL`, site.ID).Scan(&n); err != nil {
		t.Fatalf("read rollup_state: %v", err)
	}
	if n == 0 {
		t.Fatal("the write reported success but recorded no rollup_state row")
	}
}
