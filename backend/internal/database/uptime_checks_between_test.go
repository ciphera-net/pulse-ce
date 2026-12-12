package database

import (
	"context"
	"testing"
	"time"
)

// The checks a monitor made inside a window, oldest first (the Uptime module's "Checks during it", phase 1 of
// an internal note). Self-skips without the test database (testDB); CI selects
// it by the TestUptime prefix in the database baseline.

func TestUptimeChecksBetween(t *testing.T) {
	c := testDB(t)
	site := seedSite(t, c, seedOrg(t, c))
	m := seedUptimeMonitor(t, c, site.ID)
	other := seedUptimeMonitor(t, c, site.ID)
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Minute).Add(-2 * time.Hour)
	for i := 0; i < 10; i++ {
		insertCheckAt(t, c, m.ID, base.Add(time.Duration(i)*time.Minute), "up", "up", intPtr(100+i))
	}
	insertCheckAt(t, c, other.ID, base.Add(3*time.Minute), "down", "down", nil)

	got, err := c.GetUptimeChecksBetween(ctx, m.ID, base.Add(2*time.Minute), base.Add(6*time.Minute), 50)
	if err != nil {
		t.Fatalf("between: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("checks in minutes 2 to 6, both ends included: %d, want 5", len(got))
	}
	for i, ch := range got {
		if ch.MonitorID != m.ID {
			t.Errorf("check %d is another monitor's", i)
		}
		if want := base.Add(time.Duration(2+i) * time.Minute); !ch.CheckedAt.Equal(want) {
			t.Errorf("check %d at %v, want %v (oldest first)", i, ch.CheckedAt, want)
		}
	}

	limited, err := c.GetUptimeChecksBetween(ctx, m.ID, base, base.Add(time.Hour), 3)
	if err != nil || len(limited) != 3 || !limited[0].CheckedAt.Equal(base) {
		t.Errorf("limit 3: %d checks (%v), the first at %v", len(limited), err, limited[0].CheckedAt)
	}

	none, err := c.GetUptimeChecksBetween(ctx, m.ID, base.Add(-48*time.Hour), base.Add(-47*time.Hour), 50)
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("an empty window: %v (%v), want an empty list", none, err)
	}
}
