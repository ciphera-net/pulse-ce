package botfiltersettle

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
)

// A named session with no stored event in the window is missing; every other one is a target, the hold already on
// it named by who wrote it, and only an unheld one is written (WriteManual skips the rest).
func TestManualTargetsNameWhoHoldsEachSession(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC)
	spans := map[string]SessionSpan{
		"free":     {First: t0.Add(2 * time.Hour), Last: t0.Add(3 * time.Hour), Events: 4},
		"by-rule":  {First: t0, Last: t0, Events: 1},
		"by-hand":  {First: t0.Add(time.Hour), Last: t0.Add(time.Hour), Events: 2},
		"previous": {First: t0.Add(30 * time.Minute), Last: t0.Add(31 * time.Minute), Events: 3},
	}
	holds := map[string]string{
		"by-rule":  botfilter.NoSignOfLife.VerdictID(),
		"by-hand":  botfilter.ManualVerdictID(),
		"previous": "6f0a7c1e-1111-4222-8333-944455556666",
	}
	found, missing := manualTargets([]string{"free", "gone", "by-rule", "by-hand", "previous"}, spans, holds)
	if len(missing) != 1 || missing[0] != "gone" {
		t.Fatalf("missing %v, want [gone]", missing)
	}
	want := []struct{ session, heldBy string }{
		{"by-rule", "no_sign_of_life"}, {"previous", HeldByPrevious}, {"by-hand", HeldByHand}, {"free", HeldByNobody},
	}
	if len(found) != len(want) {
		t.Fatalf("found %d targets, want %d: %+v", len(found), len(want), found)
	}
	for i, w := range want {
		if found[i].SessionID != w.session || found[i].HeldBy != w.heldBy {
			t.Errorf("target %d: got %s held by %q, want %s held by %q", i, found[i].SessionID, found[i].HeldBy, w.session, w.heldBy)
		}
	}
	if f := found[3]; !f.First.Equal(t0.Add(2*time.Hour)) || !f.Last.Equal(t0.Add(3*time.Hour)) || f.Events != 4 {
		t.Errorf("the free session keeps its span: %+v", f)
	}
}
