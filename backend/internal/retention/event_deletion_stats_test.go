package retention

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PublishStats copies the queue into the gauges and stamps the read. It needs Postgres only: CI's
// database holds other tests' open records, so the figures are compared with >=.
func TestPublishStatsSetsTheGaugesFromTheTable(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	forgetDeletions(t, c, site.ID)
	if err := c.DeleteSite(ctx, site.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE event_deletions SET recorded_at = now() - interval '90 minutes', attempts = 4, last_error = 'boom' WHERE site_id = $1 AND completed_at IS NULL`, site.ID); err != nil {
		t.Fatal(err)
	}

	if err := testWorker(c, site.ID).PublishStats(ctx); err != nil {
		t.Fatalf("PublishStats: %v", err)
	}
	if got := testutil.ToFloat64(metrics.EventDeletionsOpen.WithLabelValues("site_deleted")); got < 1 {
		t.Errorf("open = %v, want at least 1", got)
	}
	if got := testutil.ToFloat64(metrics.EventDeletionsFailing.WithLabelValues("site_deleted")); got < 1 {
		t.Errorf("failing = %v, want at least 1", got)
	}
	if got := testutil.ToFloat64(metrics.EventDeletionsOldestOpenSeconds.WithLabelValues("site_deleted")); got < 5400 {
		t.Errorf("oldest open = %v s, want at least 5400", got)
	}
	if got := testutil.ToFloat64(metrics.EventDeletionsMaxAttempts.WithLabelValues("site_deleted")); got < 4 {
		t.Errorf("max attempts = %v, want at least 4", got)
	}
	stamp := testutil.ToFloat64(metrics.EventDeletionsStatsLastSuccess)
	if d := time.Since(time.Unix(int64(stamp), 0)); d < 0 || d > 5*time.Second {
		t.Errorf("last success = %v (%v ago), want within the last 5 s", stamp, d)
	}
}
