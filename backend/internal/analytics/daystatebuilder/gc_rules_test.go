package daystatebuilder

import (
	"testing"
	"time"
)

// The collector's drop rule (gc.go, "Grace"), one condition per case. Mutation check: deleting
// any one of settlingPartitionDroppable's conditions (prev nil, prev live, cur live, the hour +
// margin bound, the parse round-trip) makes exactly the case named for it fail.
func TestSettlingPartitionDroppable(t *testing.T) {
	prevAt := time.Date(2026, 10, 5, 14, 30, 0, 0, time.UTC)
	snap := func(at time.Time, live ...string) *SettlingSnapshot {
		s := &SettlingSnapshot{At: at, LiveHours: map[string]bool{}}
		for _, h := range live {
			s.LiveHours[h] = true
		}
		return s
	}
	prev := snap(prevAt, "2026-10-05 09:00:00")
	cur := snap(prevAt.Add(10*time.Minute), "2026-10-05 12:00:00")

	cases := []struct {
		name      string
		partition string
		prev      *SettlingSnapshot
		want      bool
	}{
		{"dead in both passes and old enough", "2026-10-05 11:00:00", prev, true},
		{"first pass after start drops nothing", "2026-10-05 11:00:00", nil, false},
		{"live in the previous pass", "2026-10-05 09:00:00", prev, false},
		{"live now (a re-home or a late meta row)", "2026-10-05 12:00:00", prev, false},
		// 13:00 ends 14:00; + 15 min margin = 14:15 <= 14:30: droppable.
		{"hour ended exactly a margin before the previous pass", "2026-10-05 13:00:00", snap(time.Date(2026, 10, 5, 14, 15, 0, 0, time.UTC)), true},
		// 14:00 ends 15:00 > 14:30: a build that started in it may still be writing.
		{"the previous pass's own hour", "2026-10-05 14:00:00", prev, false},
		// 13:00 ends 14:00; 14:00 + 15 min = 14:15 > 14:14: inside the margin.
		{"inside the margin", "2026-10-05 13:00:00", snap(time.Date(2026, 10, 5, 14, 14, 0, 0, time.UTC)), false},
		{"not a build-hour partition id", "202610", prev, false},
		{"not on the hour", "2026-10-05 11:30:00", prev, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := settlingPartitionDroppable(tc.partition, tc.prev, cur); got != tc.want {
				t.Fatalf("settlingPartitionDroppable(%q) = %v, want %v", tc.partition, got, tc.want)
			}
		})
	}
}

// A deleted site's pin never keeps a partition alive (nothing reads its state), and a nil site
// list (the list could not be loaded) keeps every pin alive. Mutation check: dropping the
// orphan skip keeps 10:00 live; treating nil like an empty map drops 09:00.
func TestLiveHoursSkipsDeletedSitesButNotAnUnknownList(t *testing.T) {
	pins := []LivePin{
		{SiteID: "a", BuiltAt: time.Date(2026, 10, 5, 9, 12, 0, 0, time.UTC)},
		{SiteID: "gone", BuiltAt: time.Date(2026, 10, 5, 10, 59, 0, 0, time.UTC)},
	}
	got := liveHours(pins, map[string]SiteSchedulingInput{"a": {SiteID: "a"}})
	if !got["2026-10-05 09:00:00"] || got["2026-10-05 10:00:00"] || len(got) != 1 {
		t.Fatalf("liveHours with a site list = %v, want only 09:00", got)
	}
	got = liveHours(pins, nil)
	if !got["2026-10-05 09:00:00"] || !got["2026-10-05 10:00:00"] {
		t.Fatalf("liveHours without a site list = %v, want both hours", got)
	}
}

// Re-home picks pins older than the age, oldest first, existing sites only, capped.
func TestRehomeDueOldestFirstCappedExistingSitesOnly(t *testing.T) {
	at := time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC)
	snap := &SettlingSnapshot{At: at, Pins: []LivePin{
		{SiteID: "a", BuiltAt: at.Add(-3 * time.Hour)},
		{SiteID: "b", BuiltAt: at.Add(-5 * time.Hour)},
		{SiteID: "gone", BuiltAt: at.Add(-9 * time.Hour)},
		{SiteID: "c", BuiltAt: at.Add(-90 * time.Minute)}, // younger than 2h
		{SiteID: "d", BuiltAt: at.Add(-4 * time.Hour)},
	}}
	sites := map[string]SiteSchedulingInput{"a": {}, "b": {}, "c": {}, "d": {}}
	due := rehomeDue(snap, sites, 2*time.Hour, 2)
	if len(due) != 2 || due[0].SiteID != "b" || due[1].SiteID != "d" {
		t.Fatalf("rehomeDue = %+v, want b then d", due)
	}
	if all := rehomeDue(snap, sites, 2*time.Hour, 10); len(all) != 3 {
		t.Fatalf("rehomeDue uncapped = %d pins, want 3 (a, b, d)", len(all))
	}
}
