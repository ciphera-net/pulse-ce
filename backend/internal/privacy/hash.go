// Package privacy provides primitives for handling personally identifiable
// data (IP addresses, user agents) in a way that honours Ciphera's
// no-IP-storage policy. Raw values may transit memory for the duration of
// a request, but anything persisted to Redis, Postgres, or log sinks must
// go through the hashing helpers below.
package privacy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// * hmacKey is the HMAC secret used to pseudonymize identifiers. When set
// * (via SetHMACKey at startup), HashIdentifier produces HMAC-SHA256 hashes
// * that cannot be reversed without the key — true pseudonymization per
// * GDPR. When unset, HashIdentifier falls back to plain SHA-256 which is
// * rainbow-table reversible. Production must always set this via HMAC_KEY.
var hmacKey []byte

// * SetHMACKey initializes the HMAC secret. Call once at startup from an
// * environment variable (HMAC_KEY). Changing the key invalidates all
// * historical hashes for correlation purposes.
func SetHMACKey(key []byte) {
	hmacKey = key
}

// * HashIdentifier returns an irreversible hash of the identifier (typically
// * a client IP or session ID). When SetHMACKey has been called with a
// * non-empty key, uses HMAC-SHA256 — output cannot be reversed even with
// * full DB access. Falls back to plain SHA-256 when unset.
func HashIdentifier(identifier string) string {
	if identifier == "" {
		return ""
	}
	if len(hmacKey) > 0 {
		mac := hmac.New(sha256.New, hmacKey)
		mac.Write([]byte(identifier))
		return hex.EncodeToString(mac.Sum(nil))
	}
	h := sha256.Sum256([]byte(identifier))
	return hex.EncodeToString(h[:])
}
