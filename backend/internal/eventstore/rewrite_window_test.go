package eventstore_test

import (
	"os"
	"regexp"
	"strconv"
	"testing"

	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// rewriteWindowMeasuredOK is the largest rewrite window measured to fit pulse_backend_writer's 100 MB
// per-query cap on production data (11-10-2026, scripts/measure-events-delete-cost.sh E8 on a hard-linked
// copy of partition 202610, the largest site, every triple mapped): 30 k rows failed with
// MEMORY_LIMIT_EXCEEDED (98.2 MiB wanted), 15 k took 76.6 MiB, 10 k took 60.7 MiB.
const rewriteWindowMeasuredOK = 10_000

// TestRewriteWindowFitsTheWritersMemoryCap keeps the production window bound at or under the largest
// window measured to fit, and the measurement script's default equal to it, so a re-run of the script
// measures the window the Store actually uses.
func TestRewriteWindowFitsTheWritersMemoryCap(t *testing.T) {
	if eventstore.DefaultMaxWindowRows > rewriteWindowMeasuredOK {
		t.Fatalf("defaultMaxWindowRows = %d, over the %d rows measured to fit the writer's 100 MB cap on production data "+
			"(30 k failed with MEMORY_LIMIT_EXCEEDED); measure a larger window with scripts/measure-events-delete-cost.sh first",
			eventstore.DefaultMaxWindowRows, rewriteWindowMeasuredOK)
	}
	if eventstore.DefaultMaxWindowRows < 1_000 {
		t.Fatalf("defaultMaxWindowRows = %d: a window that small turns one rewrite into thousands of round trips", eventstore.DefaultMaxWindowRows)
	}
	src, err := os.ReadFile("../../scripts/measure-events-delete-cost.sh")
	if err != nil {
		t.Fatalf("read the measurement script: %v", err)
	}
	m := regexp.MustCompile(`(?m)^E8_ROWS="\$\{E8_ROWS:-([0-9]+)\}"$`).FindSubmatch(src)
	if m == nil {
		t.Fatal(`the measurement script has no E8_ROWS="${E8_ROWS:-<n>}" default line`)
	}
	n, _ := strconv.Atoi(string(m[1]))
	if uint64(n) != uint64(eventstore.DefaultMaxWindowRows) {
		t.Fatalf("the script's E8_ROWS default is %d, the Store's window is %d: keep them equal so the script measures the real window",
			n, eventstore.DefaultMaxWindowRows)
	}
}
