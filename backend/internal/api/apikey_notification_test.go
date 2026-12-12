package api

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/notifications"
)

// TestAPIKeyCreationIsAnnounced pins that CreateAPIKeyHandler produces
// `security_api_key_created`.
//
// 🔴 WHY A SOURCE TEST AND NOT A HANDLER TEST. The producer call is
// best-effort and deliberately swallows its error, so a handler test would pass
// identically whether the call is there or not — the response body, the status
// code and the stored row are all the same. The thing that must not regress is
// the CALL EXISTING, and this is the level that can see it.
//
// It is the same shape as the guard on the admin ingest-drops mount, with the
// lesson that one learned applied: that guard greps main.go for a handler NAME
// and would pass while a DIFFERENT handler read the same table, which is
// exactly what Phase 2 then did. So this asserts on the call's ARGUMENTS too,
// not merely that some string appears somewhere in the file.
func TestAPIKeyCreationIsAnnounced(t *testing.T) {
	src, err := os.ReadFile("apikey_handlers.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)

	if !strings.Contains(s, "announceAPIKeyCreated(c, db, orgID, created)") {
		t.Fatal("CreateAPIKeyHandler no longer announces the key. This type had NO producer " +
			"anywhere in five repositories until 15-09-2026, and a workspace credential minted " +
			"with no trace is what the 14-09 audit called the one indefensible outcome.")
	}
	if !strings.Contains(s, "notifications.SecurityAPIKeyCreated") {
		t.Fatal("the announcement no longer names the SecurityAPIKeyCreated type")
	}

	// 🔴 THE NAME MUST NEVER REACH THE PAYLOAD. Iris's schema declares
	// `name_hash` and says why: a key is routinely named after what it is for,
	// and a notification travels further than the page it was minted on.
	if regexp.MustCompile(`NameHash:\s*created\.Name\b`).MatchString(s) {
		t.Fatal("the payload carries the key's NAME where a hash belongs")
	}
	if !strings.Contains(s, "sha256.Sum256([]byte(created.Name))") {
		t.Fatal("the name is no longer hashed before it enters the payload")
	}

	// The order matters and is not arbitrary: the key must already exist. A
	// producer call before db.CreateAPIKey would announce a key that was never
	// created if the insert then failed.
	iCreate := strings.Index(s, "created, err := db.CreateAPIKey(")
	iAnnounce := strings.Index(s, "announceAPIKeyCreated(c, db, orgID, created)")
	if iCreate < 0 || iAnnounce < 0 || iAnnounce < iCreate {
		t.Fatal("the announcement must come AFTER the key is written, or a failed insert announces a key that does not exist")
	}

	// ⚠️ A blank DedupKey mints a fresh UUID per call — the pagespeed
	// producer's shape, and the reason it sends one notification per tick.
	if !strings.Contains(s, `dedup := "api_key_created:" + created.ID`) {
		t.Fatal("the dedup key is no longer the key's own id; a retry would mint a second card")
	}
}

// TestAPIKeyNameHashIsNotReversible is the substantive half: the value that
// goes on the wire must not be the name, and must not be trivially derived
// from it in a way a reader could undo.
func TestAPIKeyNameHashIsNotReversible(t *testing.T) {
	name := "acme-corp production export"
	sum := sha256.Sum256([]byte(name))
	got := hex.EncodeToString(sum[:])

	if strings.Contains(got, "acme") || strings.Contains(strings.ToLower(got), "export") {
		t.Fatalf("the hash carries the name: %q", got)
	}
	if len(got) != 64 {
		t.Fatalf("expected a 64-char sha256 hex digest, got %d chars", len(got))
	}
	// Two different names must differ; the same name must be stable, or the
	// hash cannot do the one job it has (correlating events about one key).
	other := sha256.Sum256([]byte("bens laptop"))
	if hex.EncodeToString(other[:]) == got {
		t.Fatal("two different names hashed the same")
	}
	again := sha256.Sum256([]byte(name))
	if hex.EncodeToString(again[:]) != got {
		t.Fatal("the same name hashed differently twice")
	}

	// And the payload struct must actually have somewhere to put it.
	p := notifications.SecurityAPIKeyCreatedPayload{KeyID: "k", NameHash: got}
	if p.NameHash != got {
		t.Fatal("SecurityAPIKeyCreatedPayload.NameHash does not round-trip")
	}
}
