package partition

import (
	"sort"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestEveryDropTargetHasAWarmedCell ties the `table` labels dropExpiredPartitions can EMIT to the
// cells internal/metrics warms in init(). It is the regression test for an 85-day blind spot in a
// GDPR-exposure alert.
//
// WHAT IT PROTECTS. dropExpiredPartitions increments
// pulse_partition_drop_failures_total{worker="partition_manager",table=<target.label>} for every
// target whose SQL function fails. A CounterVec cell does not exist until something touches it, and
// increase() takes a series' FIRST OBSERVED SAMPLE as its baseline — so an unwarmed cell born at 1
// by a real failure carries no rise, and PulsePartitionDropFailing stays silent through that
// table's first failed day. Expired partitions accumulating is customer data retained past its
// configured window, so a day of silence is a day of unreported GDPR exposure.
//
// WHY IT LIVES HERE AND NOT IN internal/metrics. dropTargets() is the authority on which labels can
// be emitted, and internal/metrics cannot consult it: partition imports metrics, so the dependency
// only runs one way. internal/metrics' warming_test.go writes its expected sets out longhand on
// purpose — "a test that ranges over the same list it is testing asserts only that a list equals
// itself" — but PulsePartitionDropFailing carries no `table` selector, so for this one metric there
// was no rule to transcribe a table list FROM and the expected set was copied from the warming loop
// it tests. When gsc_daily joined dropTargets() on 12-08-2026 the two lists agreed with each other
// and both stayed wrong until 05-11-2026. Comparing against the producer is the check that cannot
// agree with itself.
//
// MUTATION-VERIFIED: removing any table from internal/metrics' warming loop, and adding a target to
// dropTargets() without warming it, each fail here naming that table.
func TestEveryDropTargetHasAWarmedCell(t *testing.T) {
	warmed := warmedDropTables(t)

	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })

	// Under the ingest cut — production's mode, and the only one PulsePartitionDropFailing
	// evaluates (it selects job="pulse-backend"). The warmed set must match the target set
	// EXACTLY: this metric's convention is that the two move together, which is why `events` was
	// removed from the warming loop when the cut retired it rather than left behind at 0.
	database.SetPostgresEventsRetired(true)
	underCut := targetLabels()
	if diff := notIn(underCut, warmed); len(diff) > 0 {
		t.Errorf("dropTargets() emits table=%v with no warmed cell — add each to internal/metrics'\n"+
			"PartitionDropFailures warming loop, or PulsePartitionDropFailing is silent on that\n"+
			"table's FIRST failure (the cell is born at 1 and increase() sees no rise).", diff)
	}
	if diff := notIn(keys(warmed), setOf(underCut)); len(diff) > 0 {
		t.Errorf("warmed cells exist for table=%v which dropTargets() no longer emits — remove them\n"+
			"from internal/metrics' warming loop, or they stay at 0 forever and read as a healthy\n"+
			"table that is in fact no longer being dropped.", diff)
	}

	// Without the cut (local development and any environment still writing Postgres `events`) the
	// loop gains exactly one target, `events`, and it is deliberately NOT warmed: under the cut
	// Postgres `events` takes no row and is dropped whole after a backup-retention cycle. Pinned so
	// that un-retiring Postgres `events` fails here rather than silently reintroducing the blind
	// spot this test exists for.
	database.SetPostgresEventsRetired(false)
	if extra := notIn(targetLabels(), setOf(underCut)); len(extra) != 1 || extra[0] != "events" {
		t.Errorf("without the ingest cut dropTargets() adds %v; want exactly [events]", extra)
	}
	if warmed["events"] {
		t.Error("table=\"events\" is warmed again — it was removed with the ingest cut (Phase 4 §4A.15).\n" +
			"If Postgres `events` is being dropped once more, warm it and say so here; if not, un-warm it.")
	}
}

// targetLabels is the `table` label of every target dropExpiredPartitions would attempt, in the
// mode the process is currently in. The retention arguments are representative: dropTargets()
// chooses its targets by mode, never by the month counts.
func targetLabels() []string {
	var out []string
	for _, d := range dropTargets(12, 3) {
		out = append(out, d.label)
	}
	sort.Strings(out)
	return out
}

// warmedDropTables reads the `table` values of pulse_partition_drop_failures_total that exist in
// the default registry. Nothing in this package increments the counter without a database, so in a
// unit-test binary a present cell can only have come from internal/metrics' warming loop.
func warmedDropTables(t *testing.T) map[string]bool {
	t.Helper()
	got, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := map[string]bool{}
	for _, mf := range got {
		if mf.GetName() != "pulse_partition_drop_failures_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var worker, table string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "worker":
					worker = lp.GetValue()
				case "table":
					table = lp.GetValue()
				}
			}
			// internal/partition is the sole worker since 04-08-2026; a cell under any other
			// worker is not this loop's and must not satisfy its warming.
			if worker == "partition_manager" && table != "" {
				out[table] = true
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("pulse_partition_drop_failures_total has no warmed partition_manager cell at all — " +
			"internal/metrics' init() no longer warms it, so PulsePartitionDropFailing cannot fire")
	}
	return out
}

// notIn returns the members of want that set does not contain, sorted.
func notIn(want []string, set map[string]bool) []string {
	var out []string
	for _, s := range want {
		if !set[s] {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func keys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func setOf(ss []string) map[string]bool {
	out := make(map[string]bool, len(ss))
	for _, s := range ss {
		out[s] = true
	}
	return out
}
