package aggregator

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// failingPageDailyCHWriter is a ClickHouse page_daily writer that is down: every write fails.
type failingPageDailyCHWriter struct{ calls int }

func (w *failingPageDailyCHWriter) WriteDay(context.Context, string, time.Time, uint64, []database.PageDailyRow) (database.PageDailyCHWrite, error) {
	w.calls++
	return database.PageDailyCHWrite{}, errors.New("clickhouse unavailable")
}

func (w *failingPageDailyCHWriter) DeleteSite(context.Context, string) (int64, error) {
	return 0, errors.New("clickhouse unavailable")
}

func (w *failingPageDailyCHWriter) Sites(context.Context) ([]string, error) {
	return nil, errors.New("clickhouse unavailable")
}

// TestPageDailyCHWriteFailureKeepsTheDayDue (PUL-17 Phase 2): when the page_daily write to
// ClickHouse — its only store — fails, the day is NOT stamped in legacy_aggregator_state, so the
// closed-day throttle keeps it due and the next cycle retries the write — a dropped write would
// leave pulse.page_daily frozen with no signal.
//
// MUTATION CHECK: return nil instead of the error in WritePageDailyDayCH → aggregateSite succeeds,
// the day is stamped as written, and this test fails.
func TestPageDailyCHWriteFailureKeepsTheDayDue(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensureLegacyAggregatorPartitions(t, c)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, site.ID)
	})
	w := &failingPageDailyCHWriter{}
	database.SetPageDailyCHWriter(w)
	t.Cleanup(func() { database.SetPageDailyCHWriter(nil) })

	day := time.Now().UTC().Truncate(24 * time.Hour)
	insertLegacyAggregatorPageview(t, c, site.ID, day.Add(9*time.Hour))

	err := NewAggregator(c, time.Hour).aggregateSite(context.Background(), site.ID, day, day.AddDate(0, 0, 1))
	if err == nil {
		t.Fatal("aggregateSite succeeded although the ClickHouse write failed")
	}
	if w.calls != 1 {
		t.Fatalf("ClickHouse writer called %d times, want 1", w.calls)
	}
	var computedAt time.Time
	err = c.DB().QueryRow(`SELECT computed_at FROM legacy_aggregator_state WHERE site_id = $1 AND date = $2`,
		site.ID, day.Format("2006-01-02")).Scan(&computedAt)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("legacy_aggregator_state stamped (%v, err %v): a failed ClickHouse write must leave the day due", computedAt, err)
	}
}
