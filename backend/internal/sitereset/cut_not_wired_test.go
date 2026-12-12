package sitereset

import (
	"context"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventstore"
)

// TestResetRefusesWhenTheStoreIsNotInstalled: an analytics reset with ClickHouse declared the system
// of record and no event store installed used to run the Postgres reset of a table frozen at the cut.
// Now it is refused before any database call (a nil db would panic on the Postgres path).
func TestResetRefusesWhenTheStoreIsNotInstalled(t *testing.T) {
	eventstore.SetTarget(nil)
	eventstore.Require(true)
	t.Cleanup(func() { eventstore.Require(false) })
	if _, err := ResetSiteData(context.Background(), nil, "site", []database.ResetModule{database.ResetModuleAnalytics}); !errors.Is(err, eventstore.ErrNotInstalled) {
		t.Fatalf("ResetSiteData = %v; want eventstore.ErrNotInstalled", err)
	}
}
