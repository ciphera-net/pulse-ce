package api

import "testing"

// R63 (16-11-2026): the member export reads its lists from ClickHouse up to its own ceiling, one row more than "All
// rows" (it asks every table for one row more than the reader's choice, to tell a complete table from a cut one).
// Every other surface keeps the 1,000-row cap.
func TestListLimitEligibleForTheExport(t *testing.T) {
	cases := []struct {
		surface string
		limit   int
		want    bool
	}{
		{CHExportSurface, 101, true},
		{CHExportSurface, 1001, true},
		{CHExportSurface, exportRowCap + 1, true},
		{CHExportSurface, exportRowCap + 2, false},
		{CHListsSurface, LimitMaxPages, true},
		{CHListsSurface, LimitMaxPages + 1, false},
		{CHPublicAPISurface, LimitMaxPages + 1, false},
		{CHMCPSurface, LimitMaxPages + 1, false},
		{CHReportsSurface, LimitMaxPages + 1, false},
		{CHCampaignsSurface, LimitMaxPages + 1, false},
	}
	for _, c := range cases {
		if got := chListLimitEligibleFor(c.surface, c.limit); got != c.want {
			t.Errorf("chListLimitEligibleFor(%q, %d) = %v, want %v", c.surface, c.limit, got, c.want)
		}
	}
}
