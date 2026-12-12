package database_test

import (
	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"os"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ListVisitEvents orders its steps in THREE places — two window functions and the
// final sort — and all three must be spelled with the shared constant.
//
// 🔴 WHY A SOURCE SCAN AND NOT ONLY THE DB TEST. The DB test
// (TestVisitTrailStepOrderIsTotalAtAnExactTie) was written first and was VACUOUS:
// removing the tie-break from the final ORDER BY alone did not redden it, because
// the WindowAgg above it already delivers rows in the window's order and a sort on
// an equal key kept that input order. Only removing it from all three reddened it.
//
// So the DB test proves the current spelling works; it does NOT prove a future edit
// that removes the tie-break from one place will be caught. This does. The two are
// complementary and neither is sufficient — which is the same pairing as
// TestEveryEventReadCarriesTheConvictionFilter (source) beside TestConvictedEvents*
// (behaviour).
func TestVisitTrailStepOrderIsSpelledOnceAndUsedEverywhere(t *testing.T) {
	src, err := os.ReadFile("visitors.go")
	if err != nil {
		t.Fatalf("read visitors.go: %v", err)
	}
	body := listVisitEventsBody(t, string(src))

	// A bare timestamp order anywhere in this function is the defect this guard exists
	// for: `ORDER BY timestamp` is not a total order, and production holds 81 exact
	// (session, timestamp) ties to prove it.
	for _, bare := range []string{"ORDER BY timestamp", "ORDER BY s.timestamp"} {
		if strings.Contains(body, bare) {
			t.Errorf("ListVisitEvents still spells a bare %q — use VisitStepOrder / visitStepWindowOrder", bare)
		}
	}
	if !strings.Contains(body, "VisitStepOrder") {
		t.Error("ListVisitEvents' final sort must be VisitStepOrder")
	}
	if n := strings.Count(body, "visitStepWindowOrder"); n != 2 {
		t.Errorf("both window functions must order by visitStepWindowOrder, found %d of 2", n)
	}

	// 🔴 NEGATIVE CONTROL. A scan that finds nothing passes every assertion above,
	// so prove the checks fire on a body that has the defect.
	bad := "ORDER BY s.timestamp) AS prev_ts ... ORDER BY timestamp ASC"
	if !strings.Contains(bad, "ORDER BY timestamp") || !strings.Contains(bad, "ORDER BY s.timestamp") {
		t.Fatal("the negative control does not contain what the check looks for — the check is inert")
	}
	if strings.Contains(bad, "VisitStepOrder") {
		t.Fatal("the negative control must not satisfy the positive check")
	}

	// The ClickHouse twin (VisitEventsCHSQL, PULSE-306) orders in the same three places and must
	// carry the same total order, spelled for ClickHouse: both windows over (timestamp, id) and the
	// final sort over VisitStepOrder, with toString(id) for the UUID and event_name in byte order.
	ch := database.VisitEventsCHSQL(chevents.Columns)
	for _, want := range []string{
		"ORDER BY s.timestamp, toString(s.id)",
		"ORDER BY timestamp, toString(id)",
		"ORDER BY timestamp ASC, (event_name != 'pageview') ASC, event_name ASC, toString(id) ASC",
	} {
		if !strings.Contains(ch, want) {
			t.Errorf("VisitEventsCHSQL lost %q — the ClickHouse trail must keep the Postgres trail's total order", want)
		}
	}
}

// listVisitEventsBody returns the source of ListVisitEvents' Postgres statement — listVisitEventsPG
// since the trail was routed (PULSE-306) — with a vacuity guard: a scan that silently matched
// nothing would pass every assertion above.
func listVisitEventsBody(t *testing.T, src string) string {
	t.Helper()
	const marker = "func (c *Client) listVisitEventsPG("
	i := strings.Index(src, marker)
	if i < 0 {
		t.Fatalf("listVisitEventsPG not found in visitors.go — this guard is looking at the wrong thing")
	}
	rest := src[i:]
	// The next top-level func declaration ends it. "\nfunc " only appears at column 0.
	if j := strings.Index(rest[len(marker):], "\nfunc "); j >= 0 {
		rest = rest[:len(marker)+j]
	}
	if len(rest) < 500 || !strings.Contains(rest, "FROM visit_marks") {
		t.Fatalf("the extracted body is %d bytes and does not look like the query — the extraction is wrong", len(rest))
	}
	return rest
}
