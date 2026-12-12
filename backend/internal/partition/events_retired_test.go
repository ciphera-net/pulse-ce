package partition

import (
	"slices"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestPartitionManagerMaintainsEventsOnlyWithoutTheCut (Phase 4 §4A.15): without the ingest cut
// (staging and local development keep the Postgres engine and write `events`) the manager drops
// `events`' expired partitions and reports its headroom, as it creates them ahead (createUpcomingPartitions,
// on the same eventsPartitioned); under the cut Postgres `events` receives no row and is dropped whole
// after a backup-retention cycle, so it does none of the three. quarantined_events and the gsc tables
// are maintained in both modes. cmd/server's TestPartitionManagerMaintainsEventsWithoutTheCut runs both
// modes against a database, creation included.
//
// Mutation checks: eventsPartitioned answering true under the cut, or false without it, fails here.
func TestPartitionManagerMaintainsEventsOnlyWithoutTheCut(t *testing.T) {
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	labels := func() []string {
		var out []string
		for _, d := range dropTargets(12, 3) {
			out = append(out, d.label+":"+d.fn)
		}
		return out
	}
	for _, cut := range []bool{false, true} {
		database.SetPostgresEventsRetired(cut)
		if eventsPartitioned() == cut {
			t.Errorf("cut=%v: eventsPartitioned() = %v", cut, eventsPartitioned())
		}
		drops, parents := labels(), headroomParents()
		if got := slices.Contains(drops, "events:drop_expired_partitions"); got == cut {
			t.Errorf("cut=%v: drops events' expired partitions = %v; want %v (%v)", cut, got, !cut, drops)
		}
		if got := slices.Contains(parents, "events"); got == cut {
			t.Errorf("cut=%v: reports events' headroom = %v; want %v (%v)", cut, got, !cut, parents)
		}
		for _, want := range []string{"quarantine:drop_expired_partitions_quarantine", "gsc:drop_expired_partitions_gsc"} {
			if !slices.Contains(drops, want) {
				t.Errorf("cut=%v: %s is no longer dropped", cut, want)
			}
		}
		if !slices.Contains(parents, "quarantined_events") {
			t.Errorf("cut=%v: quarantined_events' headroom is no longer reported", cut)
		}
	}
}
