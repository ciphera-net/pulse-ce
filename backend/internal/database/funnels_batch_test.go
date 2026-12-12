package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// GetAllFunnelStats is the list surface: one call for every funnel on the
// site, skipping only the exit-page queries. Its numbers must be IDENTICAL to
// what per-funnel GetFunnelStats returns — the list and the detail page
// describing the same funnel with different counts is the breakdown-divergence
// bug all over again.
//
// A live database is required: equivalence of two SQL paths is the subject.
//
// MUTATION CHECK: make GetAllFunnelStats pass a hardcoded window (e.g. 1 hour)
// instead of funnelWindow(funnel), or drop assembleFunnelStats in favor of a
// local loop with a different nullability rule, and the equivalence assertions
// go red.
func TestFunnelBatchStatsMatchPerFunnel(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)

	ctx := context.Background()

	twoStep := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	emptySteps := []database.FunnelStep{
		{Order: 0, Name: "Nothing", Value: "/nothing", Type: "exact"},
	}
	active, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "batch-active", "", twoStep)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}
	empty, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "batch-empty", "", emptySteps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	base := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	from := base.Add(-time.Hour)
	to := base.Add(2 * time.Hour)

	insertFunnelPageview(t, c, site.ID, "batch-s1", "/", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "batch-s1", "/pricing", "desktop", base.Add(3*time.Minute))
	insertFunnelPageview(t, c, site.ID, "batch-s2", "/", "mobile", base)
	// s3 completes 90 minutes after entry — inside the 7-day window but
	// outside a 1-hour one, so a batch path that stops honouring the
	// funnel's own window diverges from the single path here.
	insertFunnelPageview(t, c, site.ID, "batch-s3", "/", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "batch-s3", "/pricing", "desktop", base.Add(90*time.Minute))

	batch, err := c.GetAllFunnelStats(ctx, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get all funnel stats: %v", err)
	}
	if len(batch) != 2 {
		t.Fatalf("got %d funnels in batch, want 2", len(batch))
	}

	for _, funnelID := range []string{active.ID, empty.ID} {
		single, err := c.GetFunnelStats(ctx, funnelID, site.ID, from, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("get funnel stats %s: %v", funnelID, err)
		}
		got, ok := batch[funnelID]
		if !ok {
			t.Fatalf("funnel %s missing from batch", funnelID)
		}
		if len(got.Steps) != len(single.Steps) {
			t.Fatalf("funnel %s: batch has %d steps, single has %d", funnelID, len(got.Steps), len(single.Steps))
		}
		for i := range single.Steps {
			b, s := got.Steps[i], single.Steps[i]
			if b.Visitors != s.Visitors {
				t.Errorf("funnel %s step %d: batch visitors %d, single %d", funnelID, i+1, b.Visitors, s.Visitors)
			}
			if !floatPtrEq(b.Conversion, s.Conversion) {
				t.Errorf("funnel %s step %d: batch conversion %v, single %v", funnelID, i+1, b.Conversion, s.Conversion)
			}
			if !floatPtrEq(b.Dropoff, s.Dropoff) {
				t.Errorf("funnel %s step %d: batch dropoff %v, single %v", funnelID, i+1, b.Dropoff, s.Dropoff)
			}
			if !floatPtrEq(b.MedianStepSeconds, s.MedianStepSeconds) {
				t.Errorf("funnel %s step %d: batch median %v, single %v", funnelID, i+1, b.MedianStepSeconds, s.MedianStepSeconds)
			}
			// The batch deliberately never computes exit pages.
			if len(b.ExitPages) != 0 {
				t.Errorf("funnel %s step %d: batch carries %d exit pages, want none", funnelID, i+1, len(b.ExitPages))
			}
		}
		if !floatPtrEq(got.MedianConvertSeconds, single.MedianConvertSeconds) {
			t.Errorf("funnel %s: batch overall median %v, single %v", funnelID, got.MedianConvertSeconds, single.MedianConvertSeconds)
		}
	}
}

func floatPtrEq(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
