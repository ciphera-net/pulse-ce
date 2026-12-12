package reprocess_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
)

func ensurePartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

func seedPageview(t *testing.T, c *database.Client, siteID, path string, ts time.Time) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, false)`,
		id, siteID, uuid.New().String(), path, ts,
	)
	if err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

// TestTriggerRewritesEventsAndRebuildsPageDaily proves Trigger's two effects together: the
// reprocessor rewrites the stored path per the (learned-parent) rules, and page_daily is rebuilt
// for the same window so the Pages table agrees with events immediately, without waiting for the
// next scheduled aggregation cycle.
func TestTriggerRewritesEventsAndRebuildsPageDaily(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	now := time.Now().UTC()
	eventID := seedPageview(t, c, site.ID, "/sites/abcdefgh/visitors/YmlnZ2VzdC", now)

	learned := []pagerules.LearnedDynamicParent{
		{Template: "/sites/abcdefgh/visitors", Children: 10, Share: 1.0, LearnedAt: now},
	}
	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, learned, true, 6, &now); err != nil {
		t.Fatalf("Trigger: %v", err)
	} else if !ran {
		t.Fatal("Trigger: ran = false, want true (the lock was free)")
	}

	var path string
	var rawPath *string
	if err := c.DB().QueryRow(`SELECT path, raw_path FROM events WHERE id = $1`, eventID).Scan(&path, &rawPath); err != nil {
		t.Fatalf("read event: %v", err)
	}
	if path != "/sites/abcdefgh/visitors/:id" {
		t.Errorf("path = %q, want /sites/abcdefgh/visitors/:id", path)
	}
	if rawPath != nil {
		t.Errorf("raw_path = %q, want nil (learned-parent grouping never keeps the raw child)", *rawPath)
	}

	row, ok := pd.Day(site.ID, now.Format("2006-01-02"))["/sites/abcdefgh/visitors/:id"]
	if !ok {
		t.Fatal("page_daily was not rebuilt for the grouped path")
	}
	pageviews := row.Pageviews
	if pageviews != 1 {
		t.Errorf("page_daily pageviews = %d, want 1", pageviews)
	}
}

// TestTriggerSkipsWhileAnotherReprocessHoldsTheSiteLock pins the "no concurrent runs" contract
// (design §3.3): while another caller holds this site's reprocess lock, Trigger returns nil
// without rewriting anything, rather than blocking or erroring.
func TestTriggerSkipsWhileAnotherReprocessHoldsTheSiteLock(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)

	now := time.Now().UTC()
	eventID := seedPageview(t, c, site.ID, "/sites/abcdefgh/visitors/YmlnZ2VzdC", now)

	release, acquired, err := c.TryPageRulesReprocessLock(ctx, site.ID)
	if err != nil || !acquired {
		t.Fatalf("setup: acquire lock: acquired=%v err=%v", acquired, err)
	}

	learned := []pagerules.LearnedDynamicParent{
		{Template: "/sites/abcdefgh/visitors", Children: 10, Share: 1.0, LearnedAt: now},
	}
	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, learned, true, 6, &now); err != nil {
		t.Fatalf("Trigger while locked must return nil, not an error: %v", err)
	} else if ran {
		t.Fatal("Trigger while locked: ran = true, want false — the lock was held")
	}

	var path string
	if err := c.DB().QueryRow(`SELECT path FROM events WHERE id = $1`, eventID).Scan(&path); err != nil {
		t.Fatalf("read event: %v", err)
	}
	if path != "/sites/abcdefgh/visitors/YmlnZ2VzdC" {
		t.Errorf("path changed while the lock was held: got %q", path)
	}

	release()

	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, learned, true, 6, &now); err != nil {
		t.Fatalf("Trigger after release: %v", err)
	} else if !ran {
		t.Fatal("Trigger after release: ran = false, want true — the lock was free")
	}
	if err := c.DB().QueryRow(`SELECT path FROM events WHERE id = $1`, eventID).Scan(&path); err != nil {
		t.Fatalf("read event after release: %v", err)
	}
	if path != "/sites/abcdefgh/visitors/:id" {
		t.Errorf("path after release = %q, want /sites/abcdefgh/visitors/:id", path)
	}
}

// TestTriggerKeepForeverRebuildsPageDailyFromFirstEvent pins PULSE-128 adversarial review
// finding #1's other half: Trigger's own page_daily rebuild for a "keep forever"
// (data_retention_months == 0) site must reach all the way back to the site's actual first
// event — 18 months old here — not silently rebuild only today (the pre-fix behaviour, when the
// rebuild's cutoff was computed the same broken way as the reprocessor's) and not hang trying to
// walk day-by-day from the zero time.Time (year 1) either.
func TestTriggerKeepForeverRebuildsPageDailyFromFirstEvent(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, -18); err != nil {
		t.Fatalf("create 18-months-ago partition: %v", err)
	}
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	if _, err := c.DB().Exec(`UPDATE sites SET data_retention_months = 0 WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set retention to keep-forever: %v", err)
	}

	firstEvent := time.Now().UTC().AddDate(0, -18, 0)
	seedPageview(t, c, site.ID, "/pricing", firstEvent)

	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, nil, false /* autoGroup */, 0 /* keep forever */, &firstEvent); err != nil {
		t.Fatalf("Trigger: %v", err)
	} else if !ran {
		t.Fatal("Trigger: ran = false, want true (the lock was free)")
	}

	row, ok := pd.Day(site.ID, firstEvent.Format("2006-01-02"))["/pricing"]
	if !ok {
		t.Fatal("page_daily was not rebuilt for the 18-month-old day")
	}
	pageviews := row.Pageviews
	if pageviews != 1 {
		t.Errorf("page_daily pageviews = %d, want 1", pageviews)
	}
}

// TestTriggerKeepForeverWithNoEventsYetSkipsTheRebuildCleanly is the edge case
// firstEventAt == nil covers: an install that has never sent an event has nothing for page_daily
// to rebuild, and Trigger must say so (ran=true, no error) rather than dereference a nil pointer
// or hand RecomputeRange a zero time.Time "from".
func TestTriggerKeepForeverWithNoEventsYetSkipsTheRebuildCleanly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensurePartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	if _, err := c.DB().Exec(`UPDATE sites SET data_retention_months = 0 WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set retention to keep-forever: %v", err)
	}

	if ran, err := reprocess.Trigger(ctx, c, site.ID, nil, nil, false, 0, nil /* firstEventAt */); err != nil {
		t.Fatalf("Trigger: %v", err)
	} else if !ran {
		t.Fatal("Trigger: ran = false, want true")
	}
}
