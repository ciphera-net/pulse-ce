package partition

import (
	"os"
	"strings"
	"testing"
)

// reportHeadroom must stamp the freshness gauge ONLY on a pass that read rows cleanly, and
// must bail out before stamping if iteration failed. Stamping unconditionally would make the
// gauge say "headroom is fresh" after a pass that computed nothing — which is the exact
// failure it exists to detect, with a green light on it.
//
// Placement is the whole content of this guard, so it is checked in the source: the stamp has
// to come AFTER the rows.Err() check, and that check has to return rather than fall through.
func TestReportHeadroomStampsFreshnessOnlyAfterACleanPass(t *testing.T) {
	b, err := os.ReadFile("partition_manager.go")
	if err != nil {
		t.Fatalf("read partition_manager.go: %v", err)
	}
	src := string(b)

	const marker = "func (m *Manager) reportHeadroom(ctx context.Context) {"
	i := strings.Index(src, marker)
	if i < 0 {
		t.Fatalf("reportHeadroom not found — was it renamed? Update this guard rather than deleting it.")
	}
	rest := src[i:]
	j := strings.Index(rest, "\n}")
	if j < 0 {
		t.Fatalf("could not find the end of reportHeadroom")
	}
	body := rest[:j]

	const stamp = "metrics.PartitionHeadroomLastSuccess.SetToCurrentTime()"
	const errCheck = "if err := rows.Err(); err != nil {"

	if !strings.Contains(body, stamp) {
		t.Fatalf("reportHeadroom no longer stamps the freshness gauge (%s).\n"+
			"Without it, PulsePartitionMaintenanceStale can never fire and "+
			"pulse_partition_headroom_months is unfalsifiable: a live pod with a dead manager "+
			"exports its last healthy value forever.", stamp)
	}

	si, ei := strings.Index(body, stamp), strings.Index(body, errCheck)
	if ei < 0 {
		t.Fatalf("reportHeadroom no longer checks rows.Err() — the stamp would then claim a clean "+
			"pass after a failed iteration")
	}
	if si < ei {
		t.Errorf("the freshness stamp appears BEFORE the rows.Err() check. It must come after, or a "+
			"pass that failed halfway through iteration still reports itself fresh.")
	}

	// The rows.Err() branch must return, not merely log: falling through would stamp.
	between := body[ei:]
	if k := strings.Index(between, "}"); k > 0 {
		if !strings.Contains(between[:k], "return") {
			t.Errorf("the rows.Err() branch does not return, so a failed iteration falls through to "+
				"the freshness stamp and reports itself as a clean pass.")
		}
	}
}
