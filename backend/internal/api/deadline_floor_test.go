package api

import (
	"os"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestAPITestProcessRunsUnderTheDeadlineFloor is internal/database's
// TestDBBackedTestProcessesRunUnderTheDeadlineFloor for this package's test binary: the handler
// tests here call production *database.Client methods, under production's 3-12 s budgets, against
// CI's shared Postgres, so the floor must be on in this process too (dbtesting's init, linked by every
// DB-backed test of this package).
//
// MUTATION CHECK: delete dbtesting's init and this fails in CI.
func TestAPITestProcessRunsUnderTheDeadlineFloor(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; the floor is only switched on for DB-backed test processes")
	}
	if got := database.DeadlineFloorForTests(); got != dbtesting.DeadlineFloor {
		t.Fatalf("deadline floor = %v in a DB-backed test process, want dbtesting.DeadlineFloor (%v)", got, dbtesting.DeadlineFloor)
	}
}
