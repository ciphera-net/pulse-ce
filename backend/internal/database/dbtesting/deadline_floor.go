package dbtesting

import (
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// DeadlineFloor is the floor every DB-backed test process runs under: no query deadline that
// internal/database hands out (FastQueryTimeout, 3 s, through SlowQueryTimeout, 12 s) is shorter
// than this, unless the caller's own context carries a shorter one.
const DeadlineFloor = 30 * time.Second

// init switches the floor on for every test process that links this package AND runs DB-backed
// tests (TEST_DATABASE_URL set: CI's integration commands, or a local integration run). It is an init
// rather than a call inside OpenDB so it does not depend on test order: a test that opens its own
// pool with database.NewClientFromDB before any OpenDB call is covered too.
//
// WHY: CI's Postgres is shared by several pipelines on one node and is CPU-starved at times. Fixture
// and handler calls then ran past their ordinary 3-12 s budgets and failed with "context deadline
// exceeded" in code the change under test never touched (invite_links_test.go's seed,
// TestDataImportMatomoReconnect's "create data import", funnels created by FixtureCtx's callers), one
// new shape at a time. FixtureCtx fixed them call by call; this fixes the class.
//
// The floor is a test-process setting only. This package is imported by _test.go files and nothing
// else, and database.SetDeadlineFloorForTests is called from nowhere but here and _test.go files:
// TestNoBinaryRaisesTheDeadlineFloor (internal/database) fails the build of either rule, because a
// binary that raised its own floor would silently stretch every production query budget.
//
// Without TEST_DATABASE_URL (the `unit` step, `go test -short`) the floor stays off, so unit tests
// see production's deadlines exactly.
func init() {
	if os.Getenv("TEST_DATABASE_URL") != "" {
		database.SetDeadlineFloorForTests(DeadlineFloor)
	}
}

// WithoutDeadlineFloor turns the process-wide floor off for the rest of t and restores the previous
// value when t ends. It is for a test that ASSERTS a production deadline: that a query is cut off at
// FastQueryTimeout, or that a relaxed deadline is what lets it through. Under the floor such a test
// either fails or passes without proving anything.
//
// The floor is process-wide, so never call this from a test that runs in parallel with others
// (t.Parallel): top-level tests that do not call t.Parallel run one at a time, which is what makes
// turning it off for one of them safe.
func WithoutDeadlineFloor(t testing.TB) {
	t.Helper()
	previous := database.SetDeadlineFloorForTests(0)
	t.Cleanup(func() { database.SetDeadlineFloorForTests(previous) })
}
