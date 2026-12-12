package database

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestUptimeFivePlaces walks London and Singapore (migration 323, ruling R40: five places) through every table
// that names a place: a check that names them, a worker's work and staged results for London, a place state and a
// recorded check for Singapore. And the lists stay closed: an unknown place, or Geneva as a worker's place, is refused.
//
// MUST FAIL ON: a place list left at the three places of 306 and 320 (one of 323's constraint names wrong, so the old
// check stays); a constraint dropped and not put back (an unknown place taken).
func TestUptimeFivePlaces(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	site := seedSite(t, c, seedOrg(t, c))
	spec := uptimeCheckSpec("far away")
	spec.Places = []string{"lon", "sin"}
	m, err := c.CreateUptimeCheck(ctx, site.ID, spec, 10)
	if err != nil {
		t.Fatalf("a check from London and Singapore: %v", err)
	}

	work, err := c.ClaimUptimePlaceWork(ctx, "lon", 50)
	if err != nil {
		t.Fatalf("London's work: %v", err)
	}
	if len(work) != 1 || work[0].ID != m.ID {
		t.Fatalf("London's work %d checks, want the one check", len(work))
	}
	code := 200
	kept, err := c.StageUptimePlaceResults(ctx, "lon", []UptimePlaceResult{{MonitorID: m.ID, CheckedAt: time.Now(), Status: "up", StatusCode: &code}})
	if err != nil || kept != 1 {
		t.Fatalf("London's result: kept %d, %v", kept, err)
	}
	if err := c.SetUptimePlaceSettled(ctx, m.ID, "sin", "up", true); err != nil {
		t.Fatalf("Singapore's place state: %v", err)
	}
	if _, _, err := c.InsertUptimePlaceCheck(ctx, m.ID, site.ID, "sin", "up", "up", nil, nil, nil); err != nil {
		t.Fatalf("Singapore's recorded check: %v", err)
	}
	states, err := c.GetUptimePlaceStates(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	places := map[string]bool{}
	for _, s := range states {
		places[s.Place] = true
	}
	if !places["lon"] || !places["sin"] {
		t.Errorf("place states %v, want London and Singapore", places)
	}

	refused := func(what, q string, args ...any) {
		t.Helper()
		_, err := c.getDB().ExecContext(ctx, q, args...)
		if err == nil || !strings.Contains(err.Error(), "check") {
			t.Errorf("%s: %v, want a check constraint's refusal", what, err)
		}
	}
	refused("a check from an unknown place", `UPDATE uptime_monitors SET places = ARRAY['gva', 'sfo'] WHERE id = $1`, m.ID)
	refused("a recorded check from an unknown place", `UPDATE uptime_checks SET place = 'sfo' WHERE monitor_id = $1`, m.ID)
	refused("a place state for an unknown place", `INSERT INTO uptime_monitor_places (monitor_id, place) VALUES ($1, 'sfo')`, m.ID)
	refused("a staged result from Geneva", `INSERT INTO uptime_place_results (monitor_id, place, checked_at, status) VALUES ($1, 'gva', NOW(), 'up')`, m.ID)
}
