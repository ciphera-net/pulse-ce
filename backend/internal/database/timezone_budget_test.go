package database

import (
	"testing"
	"time"
)

// TestTimezoneListBudgetCoversAColdServer: reading pg_timezone_names loads every zone file Postgres has. On a fresh
// Community Edition server with 1 CPU that ran past the fast budget (3 s) and refused the first site saved after the
// account step (12-12-2026), so the read keeps the slow budget.
func TestTimezoneListBudgetCoversAColdServer(t *testing.T) {
	if timezoneListTimeout < 10*time.Second {
		t.Fatalf("timezoneListTimeout = %s; reading every zone file took over 3 s on a cold 1-CPU server, keep it at 10 s or more",
			timezoneListTimeout)
	}
}
