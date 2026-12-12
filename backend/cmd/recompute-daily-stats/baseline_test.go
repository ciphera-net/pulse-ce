package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ciphera/pulse-backend/internal/aggregator"
)

// TestBaselineGateFlagsOnlyNewSiteDays.
//
// This is the mechanical form of the step-8 procedure. Turning on storage inversion puts a
// conviction filter on every aggregate that counts events; a MISSED filter does not fail, it
// silently inflates a customer's numbers, and a daily_stats row written under it is frozen and
// does not follow the fix. The only way to see it is that a site-day which agreed before the flip
// starts disagreeing after.
//
// The gate must therefore be asymmetric, and the test pins both halves:
//
//   - a site-day that was ALREADY disagreeing is not news. There is a known, root-caused drift on
//     dates <= 2026-07-10 that was deliberately not backfilled, and a gate that fired on it would
//     be ignored inside a week.
//   - a NEW site-day is the whole signal.
func TestBaselineGateFlagsOnlyNewSiteDays(t *testing.T) {
	baseline := []aggregator.DayDiff{
		{SiteID: "site-a", Date: "2026-06-01", Stored: 10, Live: 12},
		{SiteID: "site-a", Date: "2026-06-02", Stored: 8, Live: 9},
	}
	path := filepath.Join(t.TempDir(), "baseline.txt")
	if err := writeBaseline(path, baseline); err != nil {
		t.Fatalf("writeBaseline: %v", err)
	}
	base, err := readBaseline(path)
	if err != nil {
		t.Fatalf("readBaseline: %v", err)
	}
	if len(base) != 2 {
		t.Fatalf("baseline round-trip lost rows: %v", base)
	}

	t.Run("unchanged is silent", func(t *testing.T) {
		added, removed := compareToBaseline(base, baseline)
		if len(added) != 0 || len(removed) != 0 {
			t.Fatalf("an unchanged diff set produced added=%v removed=%v", added, removed)
		}
	})

	t.Run("a changed COUNT on a known site-day is silent", func(t *testing.T) {
		// * The known drift moves as partitions age out. Keying on the counts would make the gate
		// * fire on that and train everyone to ignore it.
		moved := []aggregator.DayDiff{
			{SiteID: "site-a", Date: "2026-06-01", Stored: 10, Live: 99},
			{SiteID: "site-a", Date: "2026-06-02", Stored: 8, Live: 9},
		}
		added, _ := compareToBaseline(base, moved)
		if len(added) != 0 {
			t.Fatalf("a change in size on an already-known site-day was reported as new: %v", added)
		}
	})

	t.Run("a NEW site-day is reported", func(t *testing.T) {
		grown := append([]aggregator.DayDiff{}, baseline...)
		grown = append(grown, aggregator.DayDiff{SiteID: "site-b", Date: "2026-08-10", Stored: 5, Live: 40})
		added, _ := compareToBaseline(base, grown)
		if len(added) != 1 || added[0] != "site-b 2026-08-10" {
			t.Fatalf("added = %v, want exactly [site-b 2026-08-10] — this is the only signal that an aggregate missed the conviction filter", added)
		}
	})

	t.Run("a resolved site-day is reported but does not fail", func(t *testing.T) {
		shrunk := baseline[:1]
		added, removed := compareToBaseline(base, shrunk)
		if len(added) != 0 {
			t.Fatalf("added = %v, want none", added)
		}
		if len(removed) != 1 {
			t.Fatalf("removed = %v, want one", removed)
		}
	})

	_ = os.Remove(path)
}
