package daystate

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDefHashDoesNotMoveWithTheEngagementReadMode (Phase 4 step 4): the builder's SQL fingerprints
// are rendered in Columns mode whatever CH_ENGAGEMENT_READ says, because Join reads the same values
// (internal/analytics/chevents; proven by internal/database's engagement equivalence suite). A
// fingerprint that followed the mode would mark every built day stale the moment the mode is
// switched, and rebuild the estate's whole per-day state for nothing.
func TestDefHashDoesNotMoveWithTheEngagementReadMode(t *testing.T) {
	defer chevents.SetCurrent(chevents.Current())
	chevents.SetCurrent(chevents.Columns)
	columns := strings.Join(sqlFingerprints(), "\x00")
	chevents.SetCurrent(chevents.Join)
	join := strings.Join(sqlFingerprints(), "\x00")
	if columns != join {
		t.Fatal("a DefHash fingerprint follows the engagement read mode")
	}
	if strings.Contains(columns, chevents.EngagementTable) {
		t.Fatal("a fingerprint was rendered in Join mode")
	}
	// …while the statements the builder RUNS do follow it.
	if !strings.Contains(SetupSQL()[0], chevents.EngagementTable) || !strings.Contains(InsertVisitSQL(Settled), chevents.EngagementTable) {
		t.Fatal("the builder's own statements ignore the engagement read mode")
	}
}

// TestPageTimeIsTheSharedDefinition: the builder's page_time is database.CHPageTimeExpr — the one
// ClickHouse definition of PageTimeExpr — not a copy of it.
func TestPageTimeIsTheSharedDefinition(t *testing.T) {
	if !strings.Contains(buildMarksSQL(chevents.Columns), database.CHPageTimeExpr()+" AS page_time") {
		t.Fatal("dstate_marks' page_time is not database.CHPageTimeExpr")
	}
}
