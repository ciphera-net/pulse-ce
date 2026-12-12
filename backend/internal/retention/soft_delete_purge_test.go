package retention

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/dataimporttest"
)

// * TestDataImportRevokeOnSoftDeletePurge: the purger's hard delete cascades data_imports away
// * but never reaches the SOURCE (analytics import M1, design 26-09-2026 §3.2). The purger calls
// * nothing for it: migration 195's delete trigger queues the credential in the purge's own
// * transaction, and the worker's drain revokes it. The soft delete normally released it
// * already; this is the path for a credential that survived it. DB-backed: the cascade and the
// * trigger are Postgres.
func TestDataImportRevokeOnSoftDeletePurge(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, db, dbtesting.SeedOrg(t, db))
	fake := &dataimporttest.Fake{Name: "fake-" + uuid.NewString()[:8]}
	imp := dataimporttest.SeedLiveImport(t, db, fake.Name, site.ID, nil, "grant-purged")
	if _, err := db.DB().Exec(`UPDATE sites SET deleted_at = now() - interval '8 days' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}

	p := NewSoftDeletePurger(db, time.Hour)
	if err := p.purgeSite(ctx, &database.Site{ID: site.ID, Domain: "purged.example.com"}); err != nil {
		t.Fatalf("purge: %v", err)
	}

	if got, err := db.GetDataImport(ctx, imp.ID); err != nil || got != nil {
		t.Fatalf("the import must cascade away with the purged site, got %+v %v", got, err)
	}
	if q := dataimporttest.Queued(t, db, imp.ID); len(q) != 1 || q[0] != "grant-purged" {
		t.Fatalf("the purge's cascade must queue the credential once, queued %d", len(q))
	}
	fake.Drain(db)
	if revoked := fake.Revoked(); len(revoked) != 1 || string(revoked[0]) != "grant-purged" {
		t.Fatalf("the drain revoked %d credentials, want the purged site's one, decrypted", len(revoked))
	}
}
