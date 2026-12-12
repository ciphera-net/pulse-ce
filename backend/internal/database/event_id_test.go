package database

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestNewEventIDIsAUUIDv7CarryingItsMintingInstant pins what Phase 4's by-id lookups rely on
// (NewEventID's doc comment): the id is version 7 and its embedded Unix millisecond is the minting
// instant, so a reader can bound a lookup to the id's own millisecond onward.
func TestNewEventIDIsAUUIDv7CarryingItsMintingInstant(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	id, err := uuid.Parse(NewEventID())
	after := time.Now()
	if err != nil {
		t.Fatalf("NewEventID is not a UUID: %v", err)
	}
	if id.Version() != 7 {
		t.Fatalf("NewEventID version = %d, want 7", id.Version())
	}
	sec, nsec := id.Time().UnixTime()
	minted := time.Unix(sec, nsec)
	if minted.Before(before) || minted.After(after) {
		t.Fatalf("embedded instant %s outside [%s, %s]", minted, before, after)
	}
	if a, b := NewEventID(), NewEventID(); a == b {
		t.Fatal("two ids minted back to back are equal")
	}
}
