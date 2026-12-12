package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PreviewFunnelStats is the modal's live preview: the same engine as
// GetFunnelStats over an UNSAVED definition. Its numbers must be identical to
// what the funnel would report once created — a preview that disagrees with
// the funnel it previews is worse than none.
//
// A live database is required: the equivalence of the two paths is the subject.
func TestFunnelPreviewMatchesCreatedFunnel(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)

	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}

	base := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	from := base.Add(-time.Hour)
	to := base.Add(2 * time.Hour)

	insertFunnelPageview(t, c, site.ID, "pv-s1", "/", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "pv-s1", "/pricing", "desktop", base.Add(3*time.Minute))
	insertFunnelPageview(t, c, site.ID, "pv-s2", "/", "mobile", base)

	preview, err := c.PreviewFunnelStats(ctx, site.ID, steps, from, to)
	if err != nil {
		t.Fatalf("preview funnel stats: %v", err)
	}

	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "preview-equiv", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}
	real, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel stats: %v", err)
	}

	if len(preview.Steps) != len(real.Steps) {
		t.Fatalf("preview has %d steps, real has %d", len(preview.Steps), len(real.Steps))
	}
	for i := range real.Steps {
		p, r := preview.Steps[i], real.Steps[i]
		if p.Visitors != r.Visitors {
			t.Errorf("step %d: preview visitors %d, real %d", i+1, p.Visitors, r.Visitors)
		}
		if !floatPtrEq(p.Conversion, r.Conversion) {
			t.Errorf("step %d: preview conversion %v, real %v", i+1, p.Conversion, r.Conversion)
		}
		if !floatPtrEq(p.Dropoff, r.Dropoff) {
			t.Errorf("step %d: preview dropoff %v, real %v", i+1, p.Dropoff, r.Dropoff)
		}
	}
	if !floatPtrEq(preview.MedianConvertSeconds, real.MedianConvertSeconds) {
		t.Errorf("preview median %v, real %v", preview.MedianConvertSeconds, real.MedianConvertSeconds)
	}
}
