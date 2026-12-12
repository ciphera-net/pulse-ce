package database_test

import (
	"os"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestDBBackedTestProcessesRunUnderTheDeadlineFloor proves the switch is on where it is meant to be:
// in a process that runs DB-backed tests (TEST_DATABASE_URL set), dbtesting's init has installed the
// floor before any test runs. Without TEST_DATABASE_URL it skips: the unit step must see production
// deadlines, and TestWithTimeoutFloorOffLeavesEveryDeadlineAlone pins withTimeout there.
//
// MUTATION CHECK: delete dbtesting's init (or its SetDeadlineFloorForTests call) and this fails in CI.
func TestDBBackedTestProcessesRunUnderTheDeadlineFloor(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; the floor is only switched on for DB-backed test processes")
	}
	if got := database.DeadlineFloorForTests(); got != dbtesting.DeadlineFloor {
		t.Fatalf("deadline floor = %v in a DB-backed test process, want dbtesting.DeadlineFloor (%v)", got, dbtesting.DeadlineFloor)
	}
}
