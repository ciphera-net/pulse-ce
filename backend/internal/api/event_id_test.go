package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestResolveEventIDMintsV7AndHonoursAKey: with no idempotency key the ingest path mints a UUIDv7
// (database.NewEventID); a key that parses as a UUID — of any version — is still the id, so a
// retried request does not duplicate. Mutation check: minting uuid.New() in resolveEventID fails the
// first assertion.
func TestResolveEventIDMintsV7AndHonoursAKey(t *testing.T) {
	id, err := uuid.Parse(resolveEventID(""))
	if err != nil || id.Version() != 7 {
		t.Fatalf("resolveEventID(\"\") = %v (err %v), want a UUIDv7", id, err)
	}
	key := uuid.New().String() // a v4 key
	if got := resolveEventID(key); got != key {
		t.Fatalf("resolveEventID(key) = %s, want the key %s", got, key)
	}
	if got, err := uuid.Parse(resolveEventID("not-a-uuid")); err != nil || got.Version() != 7 {
		t.Fatalf("an unparseable key must be replaced by a minted v7, got %v (err %v)", got, err)
	}
	if got, err := uuid.Parse(make404Event(&database.Event{SiteID: "s", EventName: "pageview"}).ID); err != nil || got.Version() != 7 {
		t.Fatalf("make404Event id = %v (err %v), want a UUIDv7", got, err)
	}
}
