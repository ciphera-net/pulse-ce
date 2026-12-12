// Package apikey mints and validates the credentials Pulse issues for the public
// read API.
//
// Token shape: pulse_sk_live_<26 chars base32>_<6 chars base32 checksum>
//
// The prefix is a ONE-WAY DOOR. Changing it later invalidates every issued key and
// every secret-scanning rule ever trained on it, so it is fixed here and nowhere
// else. The live/test split is part of the prefix rather than a flag so a key
// pasted into a support ticket, a log, or a GitHub push is self-identifying — both
// to a scanner and to a human.
//
// The checksum is not a security control. It lets a client reject an obviously
// mistyped or truncated key without a network round trip, and — more usefully —
// gives an automated secret scanner a cheap way to tell a real Pulse key from any
// 26-character string that happens to follow the prefix, which is what keeps
// false-positive rates low enough for a scanning partnership to be worth running.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
)

const (
	// * PrefixLive marks a credential against real customer data.
	PrefixLive = "pulse_sk_live"
	// * PrefixTest marks a credential that must never reach production data.
	PrefixTest = "pulse_sk_test"

	// * 16 bytes of CSPRNG output. 128 bits is beyond brute force over a network
	// * and encodes to exactly 26 base32 characters with no padding, so the token
	// * is a fixed length and a truncated one is structurally detectable.
	secretBytes = 16
	secretChars = 26

	checksumChars = 6

	// * Display fragment length. Enough to tell keys apart in a list, far too
	// * little to narrow a brute force.
	last4Chars = 4
)

// * ErrMalformed is returned for anything that is not a structurally valid token.
// * Callers must translate this to a 401 without explaining which part failed —
// * distinguishing "bad checksum" from "unknown key" tells an attacker whether
// * they have the format right.
var ErrMalformed = errors.New("malformed api key")

// * lowercase base32, no padding — keeps the token to [a-z2-7_] so it survives
// * being pasted into a URL, a YAML file, or a shell variable without quoting.
var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// * checksum derives the trailing segment from the prefix and secret together, so
// * a valid secret transplanted onto the other environment's prefix fails to parse.
func checksum(prefix, secret string) string {
	sum := crc32.ChecksumIEEE([]byte(prefix + "_" + secret))
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], sum)
	return encoding.EncodeToString(buf[:])[:checksumChars]
}

// * Generate mints a new token. It returns the token — the only time it exists in
// * a readable form anywhere — along with the digest to store and the display
// * fragment. The caller must persist hash and last4 and hand token to the user
// * exactly once.
func Generate(prefix string) (token string, hash []byte, last4 string, err error) {
	if prefix != PrefixLive && prefix != PrefixTest {
		return "", nil, "", ErrMalformed
	}

	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, "", err
	}
	secret := encoding.EncodeToString(raw)

	token = prefix + "_" + secret + "_" + checksum(prefix, secret)
	digest := sha256.Sum256([]byte(token))
	return token, digest[:], secret[len(secret)-last4Chars:], nil
}

// * The MCP authorization server's credentials (an internal note
// * 24-09-2026-pulse-mcp-design.md §3.6) share the API key's shape — prefix,
// * 26 base32 characters of 128-bit CSPRNG output, a prefix-bound checksum —
// * so a secret scanner that knows one Pulse credential knows them all, and a
// * token transplanted onto another kind's prefix fails to parse. Each prefix is
// * as much a one-way door as PrefixLive: fixed here and nowhere else.
const (
	// * PrefixMCPAccess marks a 1-hour MCP access token, accepted only at /mcp.
	PrefixMCPAccess = "pulse_at"
	// * PrefixMCPRefresh marks a 30-day MCP refresh token, accepted only at
	// * /oauth/token and /oauth/revoke, and rotated on every use.
	PrefixMCPRefresh = "pulse_rt"
	// * PrefixMCPCode marks a 120-second, single-use authorization code.
	PrefixMCPCode = "pulse_ac"
)

// * GenerateMCP mints an MCP credential of the given kind. Like Generate, the
// * token is readable only in the return value; the caller stores the hash.
func GenerateMCP(prefix string) (token string, hash []byte, err error) {
	if !isMCPPrefix(prefix) {
		return "", nil, ErrMalformed
	}
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	secret := encoding.EncodeToString(raw)
	token = prefix + "_" + secret + "_" + checksum(prefix, secret)
	return token, Hash(token), nil
}

// * ParseMCP is Parse for MCP credentials: a structural pre-filter that
// * accepts exactly one prefix, so an access token presented where a refresh
// * token is expected is junk before it costs a database round trip. Not
// * authentication.
func ParseMCP(token, prefix string) error {
	if !isMCPPrefix(prefix) {
		return ErrMalformed
	}
	got, secret, sum, ok := split(token)
	if !ok || got != prefix || len(secret) != secretChars || len(sum) != checksumChars {
		return ErrMalformed
	}
	if _, err := encoding.DecodeString(secret); err != nil {
		return ErrMalformed
	}
	if subtle.ConstantTimeCompare([]byte(sum), []byte(checksum(prefix, secret))) != 1 {
		return ErrMalformed
	}
	return nil
}

func isMCPPrefix(p string) bool {
	return p == PrefixMCPAccess || p == PrefixMCPRefresh || p == PrefixMCPCode
}

// * The WordPress plugin's "Connect to Pulse" credentials (an internal note
// * 08-12-2026-wordpress-connect-build-design.md §2.11): the same shape as every
// * Pulse credential, so a secret scanner that knows one knows these, and a
// * prefix-bound checksum, so neither parses under any other kind's prefix (nor
// * any other kind under these). Each is a one-way door, fixed here and nowhere
// * else.
const (
	// * PrefixWordPressCode marks the single-use code an approval hands the
	// * plugin's admin page (10 minutes), swapped at /oauth/wordpress/token.
	PrefixWordPressCode = "pulse_wc"
	// * PrefixWordPressStatus marks a connection's status token: it reads one
	// * site's install status at /oauth/wordpress/status and ends its own
	// * connection at /oauth/wordpress/revoke, and nothing else anywhere.
	PrefixWordPressStatus = "pulse_ws"
)

// * GenerateWordPress mints a WordPress-connect credential of the given kind.
// * The token is readable only in the return value; the caller stores the hash.
func GenerateWordPress(prefix string) (token string, hash []byte, err error) {
	if !isWordPressPrefix(prefix) {
		return "", nil, ErrMalformed
	}
	raw := make([]byte, secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	secret := encoding.EncodeToString(raw)
	token = prefix + "_" + secret + "_" + checksum(prefix, secret)
	return token, Hash(token), nil
}

// * ParseWordPress is the structural pre-filter for one WordPress-connect
// * kind: a code where a status token is expected (or anything else) is junk
// * before it costs a Redis or database round trip. Not authentication.
func ParseWordPress(token, prefix string) error {
	if !isWordPressPrefix(prefix) {
		return ErrMalformed
	}
	got, secret, sum, ok := split(token)
	if !ok || got != prefix || len(secret) != secretChars || len(sum) != checksumChars {
		return ErrMalformed
	}
	if _, err := encoding.DecodeString(secret); err != nil {
		return ErrMalformed
	}
	if subtle.ConstantTimeCompare([]byte(sum), []byte(checksum(prefix, secret))) != 1 {
		return ErrMalformed
	}
	return nil
}

func isWordPressPrefix(p string) bool {
	return p == PrefixWordPressCode || p == PrefixWordPressStatus
}

// * split cuts prefix_secret_checksum from the right: a prefix contains
// * underscores, so the last two separators are the meaningful ones.
func split(token string) (prefix, secret, sum string, ok bool) {
	lastSep := strings.LastIndexByte(token, '_')
	if lastSep < 0 {
		return "", "", "", false
	}
	secretSep := strings.LastIndexByte(token[:lastSep], '_')
	if secretSep < 0 {
		return "", "", "", false
	}
	return token[:secretSep], token[secretSep+1 : lastSep], token[lastSep+1:], true
}

// * Hash returns the stored digest for a presented token.
// *
// * Unsalted on purpose: the input is 128 bits of CSPRNG output, so there is no
// * dictionary to precompute against and salt would buy nothing — while costing
// * the single indexed lookup the auth path depends on. See migration 112.
func Hash(token string) []byte {
	digest := sha256.Sum256([]byte(token))
	return digest[:]
}

// * Parse validates a token's structure and checksum and returns its prefix.
// *
// * This is a cheap pre-filter, not authentication: it rejects junk before it
// * reaches the database, so unauthenticated traffic cannot turn into index probes.
// * A token that parses is still completely unauthenticated until its digest
// * matches a live row.
func Parse(token string) (prefix string, err error) {
	prefix, secret, sum, ok := split(token)
	if !ok {
		return "", ErrMalformed
	}

	if prefix != PrefixLive && prefix != PrefixTest {
		return "", ErrMalformed
	}
	if len(secret) != secretChars || len(sum) != checksumChars {
		return "", ErrMalformed
	}
	if _, decodeErr := encoding.DecodeString(secret); decodeErr != nil {
		return "", ErrMalformed
	}
	// * Constant-time so the checksum cannot be used as an oracle to discover the
	// * encoding by timing partial matches.
	if subtle.ConstantTimeCompare([]byte(sum), []byte(checksum(prefix, secret))) != 1 {
		return "", ErrMalformed
	}
	return prefix, nil
}
