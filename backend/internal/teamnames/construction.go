// Package teamnames is the server's half of end-to-end encrypted team names
// (an internal note §4, §6): the formats the server validates
// before it stores anything, and the reference implementation of the construction the browsers run,
// which the tests check against RFC 9180's published vectors and against the browsers' own vectors.
//
// 🔑 THE SERVER HOLDS NO PRIVATE KEY AND OPENS NOTHING. Every seal and open in this package exists
// for the tests (and for the realistic rows the API tests store). What production code calls is
// validate.go: lengths, version bytes, points on the curve, and the key id the server computes
// itself. Nothing here logs, and no error carries a name, an address, row bytes or key material.
//
// Members' email addresses (design §16.2) are a second kind of row over the same identity keys, suite,
// mode, AAD, padded layout and wire format: only the info label ("pulse/team-emails/v1") and the tag
// label differ, and an address is sealed and shown only if CheckEmail passes it. A row is the same
// SealedLen bytes either way, so ValidateSealed serves both kinds and a row's size says nothing about
// which kind it is.
package teamnames

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// The wire format and its sizes (design §4.2).
const (
	// Version is the first byte of a sealed row, of the identity envelope and of its plaintext. It is
	// also the whole AAD of a sealed row, so a v1 body cannot be relabelled as another version.
	Version byte = 0x01

	// PublicKeyLen is an uncompressed SEC1 P-256 point: 0x04 || x || y.
	PublicKeyLen = 65
	// PrivateKeyLen is a P-256 scalar.
	PrivateKeyLen = 32
	// KeyIDLen is SHA-256(public key).
	KeyIDLen = 32
	// SealedHashLen is SHA-256(sealed row): what the directory serves for each of the caller's rows and
	// what the name tag binds.
	SealedHashLen = sha256.Size
	// NameTagLen is the truncated HMAC that lets a sender's browsers recognise their own current rows.
	NameTagLen = 16
	// TagSecretLen is the per-person HMAC key of the name tag, kept inside the identity envelope.
	TagSecretLen = 32

	// PaddedNameLen is the AEAD plaintext of every row: a two-byte length, the name, zeros.
	PaddedNameLen = 512
	// MaxNameBytes is the longest name, in UTF-8 bytes, a browser seals.
	MaxNameBytes = 400
	// SealedLen is a whole row: Version || enc || ciphertext (the padded name and the GCM tag).
	SealedLen = 1 + PublicKeyLen + PaddedNameLen + 16 // 594

	// IdentityPlaintextLen is the identity envelope's plaintext: Version || d || pub || tag_secret.
	IdentityPlaintextLen = 1 + PrivateKeyLen + PublicKeyLen + TagSecretLen // 130
	// SealedPrivateKeyLen is that plaintext sealed in a Tessera v1 envelope (89 bytes of overhead).
	SealedPrivateKeyLen = IdentityPlaintextLen + envelopeOverhead // 219

	// IdentityContext is the Tessera context the identity envelope is sealed under, so its KEK is
	// HKDF(VMK, "tessera/vault/v1/record/pulse/team-names/v1/identity"): a vault envelope ('vault')
	// cannot be opened as an identity envelope, nor the reverse.
	IdentityContext = "pulse/team-names/v1/identity"

	// MaxEmailBytes is the longest address, in UTF-8 bytes, a browser seals or shows (design §16.2). It is
	// below MaxNameBytes, so the name's padded layout takes an address as it is.
	MaxEmailBytes = 254

	infoLabel    = "pulse/team-names/v1"
	nameTagLabel = "pulse/team-names/v1/name-tag"

	emailInfoLabel = "pulse/team-emails/v1"
	emailTagLabel  = "pulse/team-emails/v1/email-tag"
)

// rowAAD is the AAD of every row: the version byte this code expects, never the one on the wire. A fresh
// slice per call, so nothing can write through a shared one.
func rowAAD() []byte { return []byte{Version} }

var (
	// ErrName is a name a browser would refuse to seal: empty, longer than MaxNameBytes, or not UTF-8.
	ErrName = errors.New("teamnames: the name cannot be sealed")
	// ErrPlaintext is an opened plaintext that is not a padded name.
	ErrPlaintext = errors.New("teamnames: the plaintext is not a padded name")
	// ErrIdentity is an identity plaintext that is malformed or whose d does not give its pub.
	ErrIdentity = errors.New("teamnames: the identity plaintext is malformed")
	// ErrSealedHashLength is a sealed hash that is not SealedHashLen bytes.
	ErrSealedHashLength = errors.New("teamnames: a sealed hash is 32 bytes")
	// ErrEmail is an address a browser refuses to seal: CheckEmail refuses it.
	ErrEmail = errors.New("teamnames: the address cannot be sealed")
	// ErrEmailPlaintext is an opened plaintext that is not a padded address a browser shows: the layout is
	// wrong, or CheckEmail refuses what it holds.
	ErrEmailPlaintext = errors.New("teamnames: the plaintext is not a padded address")
)

// rowInfo is label || 0x00 || team || sender || recipient: the info of a row of either kind.
func rowInfo(label string, teamID, senderID, recipientID uuid.UUID) []byte {
	out := make([]byte, 0, len(label)+1+3*16)
	out = append(out, label...)
	out = append(out, 0x00)
	out = append(out, teamID[:]...)
	out = append(out, senderID[:]...)
	return append(out, recipientID[:]...)
}

// Info is a row's HPKE info: "pulse/team-names/v1" || 0x00 || team || sender || recipient, the three
// ids as their 16 raw bytes (68 bytes). Binding them makes the AEAD key depend on them: a row moved to
// another team, another recipient or another sender derives a different key and does not open.
func Info(teamID, senderID, recipientID uuid.UUID) []byte {
	return rowInfo(infoLabel, teamID, senderID, recipientID)
}

// EmailInfo is an address row's HPKE info: "pulse/team-emails/v1" || 0x00 || team || sender || recipient
// (69 bytes). The label is the domain separation between the two kinds: a name row presented as an address
// row, or the reverse, derives another key schedule and does not open.
func EmailInfo(teamID, senderID, recipientID uuid.UUID) []byte {
	return rowInfo(emailInfoLabel, teamID, senderID, recipientID)
}

// PadName is the AEAD plaintext of a name: I2OSP(len, 2) || utf8(name) || zeros, 512 bytes always, so
// the stored row says nothing about the name's length.
func PadName(name string) ([]byte, error) {
	if name == "" || len(name) > MaxNameBytes || !utf8.ValidString(name) {
		return nil, ErrName
	}
	pt := make([]byte, PaddedNameLen)
	binary.BigEndian.PutUint16(pt, uint16(len(name)))
	copy(pt[2:], name)
	return pt, nil
}

// UnpadName reverses PadName, strictly: the length field within bounds, every padding byte zero, and
// valid UTF-8. The browser's opener cleans the name for display (design §4.2); this does not.
func UnpadName(pt []byte) (string, error) {
	if len(pt) != PaddedNameLen {
		return "", ErrPlaintext
	}
	n := int(binary.BigEndian.Uint16(pt))
	if n == 0 || n > MaxNameBytes {
		return "", ErrPlaintext
	}
	name, padding := pt[2:2+n], pt[2+n:]
	if !utf8.Valid(name) || !allZero(padding) {
		return "", ErrPlaintext
	}
	return string(name), nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// CheckEmail is the one check a browser runs on an address, before sealing it and after opening it
// (design §16.2): valid UTF-8 of at most MaxEmailBytes bytes, exactly one '@' (U+0040) with at least one
// character before it and one after it, and no whitespace (Unicode White_Space), separator (Z), control
// (Cc) or format character (Cf: the bidi controls, the zero-width characters). White_Space less its
// controls is exactly Z, so the two name one set; both are tested so neither reading of the design is
// missing. It folds, normalises and trims nothing: an address is sealed and shown exactly as the vault
// holds it.
func CheckEmail(email string) bool {
	if len(email) > MaxEmailBytes || !utf8.ValidString(email) || strings.Count(email, "@") != 1 {
		return false
	}
	if at := strings.IndexByte(email, '@'); at == 0 || at == len(email)-1 {
		return false
	}
	for _, r := range email {
		if unicode.Is(unicode.White_Space, r) || unicode.In(r, unicode.Z, unicode.Cc, unicode.Cf) {
			return false
		}
	}
	return true
}

// PadEmail is the AEAD plaintext of an address: the name's layout (PadName), after CheckEmail.
func PadEmail(email string) ([]byte, error) {
	if !CheckEmail(email) {
		return nil, ErrEmail
	}
	return PadName(email)
}

// UnpadEmail is the open side: UnpadName's strict decode, then CheckEmail. Every refusal is
// ErrEmailPlaintext, as the browser's opener answers null for each.
func UnpadEmail(pt []byte) (string, error) {
	email, err := UnpadName(pt)
	if err != nil || !CheckEmail(email) {
		return "", ErrEmailPlaintext
	}
	return email, nil
}

// SealName seals a name from a sender to a recipient in a team: HPKE auth mode, the production suite,
// a fresh ephemeral key, the version byte as AAD. The result is SealedLen bytes.
func SealName(teamID, senderID, recipientID uuid.UUID, recipient *ecdh.PublicKey, sender *ecdh.PrivateKey, name string) ([]byte, error) {
	eph, err := SuiteP256SHA256AES256.curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return sealName(teamID, senderID, recipientID, recipient, sender, eph, name)
}

// sealName is SealName with the ephemeral key given: the vectors' seam, which no input reaches.
func sealName(teamID, senderID, recipientID uuid.UUID, recipient *ecdh.PublicKey, sender, eph *ecdh.PrivateKey, name string) ([]byte, error) {
	pt, err := PadName(name)
	if err != nil {
		return nil, err
	}
	return sealRow(Info(teamID, senderID, recipientID), recipient, sender, eph, pt)
}

// sealRow seals a padded plaintext under a kind's info: HPKE auth mode, the production suite, the given
// ephemeral key, the version byte as AAD. The result is Version || enc || ciphertext.
func sealRow(info []byte, recipient *ecdh.PublicKey, sender, eph *ecdh.PrivateKey, pt []byte) ([]byte, error) {
	enc, ct, err := SuiteP256SHA256AES256.sealSingleShot(recipient, sender, eph, info, rowAAD(), pt)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, SealedLen)
	out = append(out, Version)
	out = append(out, enc...)
	return append(out, ct...), nil
}

// openRow opens a row of either kind to its padded plaintext under that kind's info. An unknown version
// byte (an empty body included) is ErrSealedVersion and a v1 body that is not exactly SealedLen bytes is
// ErrSealedLength, checked in that order and both before anything is derived; every cryptographic failure,
// a row of the other kind included, is ErrOpen.
func openRow(info []byte, recipient *ecdh.PrivateKey, sender *ecdh.PublicKey, sealed []byte) ([]byte, error) {
	if len(sealed) < 1 || sealed[0] != Version {
		return nil, ErrSealedVersion
	}
	if len(sealed) != SealedLen {
		return nil, ErrSealedLength
	}
	enc, ct := sealed[1:1+PublicKeyLen], sealed[1+PublicKeyLen:]
	return SuiteP256SHA256AES256.openSingleShot(enc, recipient, sender, info, rowAAD(), ct)
}

// OpenName opens a row sealed for recipient by sender. An unknown version byte (an empty body included)
// is ErrSealedVersion and a v1 body that is not exactly SealedLen bytes (an unpadded plaintext included)
// is ErrSealedLength, checked in that order, as the browser's opener checks them, and both before
// anything is derived; every cryptographic failure is ErrOpen; a plaintext that is not a padded name is
// ErrPlaintext.
func OpenName(teamID, senderID, recipientID uuid.UUID, recipient *ecdh.PrivateKey, sender *ecdh.PublicKey, sealed []byte) (string, error) {
	pt, err := openRow(Info(teamID, senderID, recipientID), recipient, sender, sealed)
	if err != nil {
		return "", err
	}
	return UnpadName(pt)
}

// SealEmail seals an address from a sender to one recipient in a team (design §16.2): SealName's
// construction under EmailInfo, refusing with ErrEmail an address CheckEmail refuses.
func SealEmail(teamID, senderID, recipientID uuid.UUID, recipient *ecdh.PublicKey, sender *ecdh.PrivateKey, email string) ([]byte, error) {
	eph, err := SuiteP256SHA256AES256.curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return sealEmail(teamID, senderID, recipientID, recipient, sender, eph, email)
}

// sealEmail is SealEmail with the ephemeral key given: the vectors' seam, which no input reaches.
func sealEmail(teamID, senderID, recipientID uuid.UUID, recipient *ecdh.PublicKey, sender, eph *ecdh.PrivateKey, email string) ([]byte, error) {
	pt, err := PadEmail(email)
	if err != nil {
		return nil, err
	}
	return sealRow(EmailInfo(teamID, senderID, recipientID), recipient, sender, eph, pt)
}

// OpenEmail opens an address row sealed for recipient by sender: OpenName's refusals in OpenName's order
// (a name row is ErrOpen), and ErrEmailPlaintext for a plaintext that is not a padded address a browser
// shows.
func OpenEmail(teamID, senderID, recipientID uuid.UUID, recipient *ecdh.PrivateKey, sender *ecdh.PublicKey, sealed []byte) (string, error) {
	pt, err := openRow(EmailInfo(teamID, senderID, recipientID), recipient, sender, sealed)
	if err != nil {
		return "", err
	}
	return UnpadEmail(pt)
}

// KeyID is SHA-256 of a public key's 65 bytes. The server computes it; browsers recompute it from the
// served bytes and never trust a served value.
func KeyID(publicKey []byte) []byte {
	sum := sha256.Sum256(publicKey)
	return sum[:]
}

// SealedHash is SHA-256 of a whole row: version byte, enc and ciphertext. The directory serves it for each
// row the caller sealed, computed by Postgres from the stored bytes, and the name tag binds it, so a row
// whose ciphertext was replaced behind a copied enc and tag no longer matches its tag.
func SealedHash(sealed []byte) []byte {
	sum := sha256.Sum256(sealed)
	return sum[:]
}

// NameTag is HMAC-SHA256(tag_secret, label || 0x00 || utf8(name) || team_id || recipient_key_id ||
// SHA-256(sealed)), first 16 bytes: bound to the name, the team, the recipient key and the whole stored
// row. It differs on every row, and a row the person's browsers did not write fails it, including a
// genuine row's metadata over another ciphertext and a genuine row copied into another team. The three
// fixed-length fields come last, so the encoding is unambiguous: the team id is 16 bytes by its type, and
// a key id or a sealed hash of any other length is refused.
func NameTag(tagSecret []byte, name string, teamID uuid.UUID, recipientKeyID, sealedHash []byte) ([]byte, error) {
	return rowTag(nameTagLabel, tagSecret, name, teamID, recipientKeyID, sealedHash)
}

// EmailTag is NameTag's binding over an address, byte for byte (nothing folds its case), under the email
// kind's own label ("pulse/team-emails/v1/email-tag"), so a tag of one kind never stands for the other.
// Same refusals as NameTag.
func EmailTag(tagSecret []byte, email string, teamID uuid.UUID, recipientKeyID, sealedHash []byte) ([]byte, error) {
	return rowTag(emailTagLabel, tagSecret, email, teamID, recipientKeyID, sealedHash)
}

// rowTag is HMAC-SHA256(tag_secret, label || 0x00 || value || team_id || recipient_key_id || sealed_hash),
// first 16 bytes, for a row of either kind.
func rowTag(label string, tagSecret []byte, value string, teamID uuid.UUID, recipientKeyID, sealedHash []byte) ([]byte, error) {
	if len(recipientKeyID) != KeyIDLen {
		return nil, ErrKeyIDLength
	}
	if len(sealedHash) != SealedHashLen {
		return nil, ErrSealedHashLength
	}
	m := hmac.New(sha256.New, tagSecret)
	m.Write([]byte(label))
	m.Write([]byte{0x00})
	m.Write([]byte(value))
	m.Write(teamID[:])
	m.Write(recipientKeyID)
	m.Write(sealedHash)
	return m.Sum(nil)[:NameTagLen], nil
}

// IdentityPlaintext is the identity envelope's plaintext: Version || d || pub || tag_secret.
func IdentityPlaintext(d, pub, tagSecret []byte) ([]byte, error) {
	if len(d) != PrivateKeyLen || len(pub) != PublicKeyLen || len(tagSecret) != TagSecretLen {
		return nil, ErrIdentity
	}
	out := make([]byte, 0, IdentityPlaintextLen)
	out = append(out, Version)
	out = append(out, d...)
	out = append(out, pub...)
	return append(out, tagSecret...), nil
}

// Identity is an opened identity envelope.
type Identity struct {
	Private   *ecdh.PrivateKey
	Public    []byte
	TagSecret []byte
}

// ParseIdentity reads an identity plaintext and checks that its d gives its pub: WebCrypto's JWK
// import does not, and a mismatched pair would make every seal and open fail while the own-key check
// passed (design §10.14).
func ParseIdentity(pt []byte) (Identity, error) {
	if len(pt) != IdentityPlaintextLen || pt[0] != Version {
		return Identity{}, ErrIdentity
	}
	d := pt[1 : 1+PrivateKeyLen]
	pub := pt[1+PrivateKeyLen : 1+PrivateKeyLen+PublicKeyLen]
	priv, err := SuiteP256SHA256AES256.curve.NewPrivateKey(d)
	if err != nil || !bytes.Equal(priv.PublicKey().Bytes(), pub) {
		return Identity{}, ErrIdentity
	}
	return Identity{
		Private:   priv,
		Public:    bytes.Clone(pub),
		TagSecret: bytes.Clone(pt[1+PrivateKeyLen+PublicKeyLen:]),
	}, nil
}

// The Tessera v1 envelope, byte-identical to tessera-ts's src/vault.ts and tessera-go's vault.go:
// Version || nonceW 12 || AES-256-GCM(KEK, DEK) 48 || nonceC 12 || AES-256-GCM(DEK, message), with
// KEK = HKDF-SHA256(VMK, 32 zero bytes, "tessera/vault/v1/record/" + context) and AAD
// Version || utf8(context) on both GCM operations. The context is not stored.
const (
	envelopeNonceLen = 12
	envelopeDEKLen   = 32
	envelopeOverhead = 1 + envelopeNonceLen + envelopeDEKLen + 16 + envelopeNonceLen + 16 // 89
	envelopeKEKInfo  = "tessera/vault/v1/record/"
)

// ErrEnvelope is every failure to open an envelope, as Tessera reports one.
var ErrEnvelope = errors.New("teamnames: the envelope does not open")

func envelopeKEK(vmk []byte, context string) (cipher.AEAD, error) {
	kek, err := hkdf.Key(sha256.New, vmk, make([]byte, sha256.Size), envelopeKEKInfo+context, 32)
	if err != nil {
		return nil, err
	}
	return gcm(kek)
}

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func envelopeAAD(context string) []byte { return append([]byte{Version}, context...) }

// SealEnvelope seals plaintext under vmk and context with a fresh DEK and fresh nonces.
func SealEnvelope(vmk []byte, context string, plaintext []byte) ([]byte, error) {
	dek, nonceW, nonceC := make([]byte, envelopeDEKLen), make([]byte, envelopeNonceLen), make([]byte, envelopeNonceLen)
	for _, b := range [][]byte{dek, nonceW, nonceC} {
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
	}
	return sealEnvelope(vmk, context, plaintext, dek, nonceW, nonceC)
}

// sealEnvelope is SealEnvelope with the DEK and nonces given: the vectors' seam.
func sealEnvelope(vmk []byte, context string, plaintext, dek, nonceW, nonceC []byte) ([]byte, error) {
	if len(vmk) == 0 || context == "" || len(dek) != envelopeDEKLen || len(nonceW) != envelopeNonceLen || len(nonceC) != envelopeNonceLen {
		return nil, ErrEnvelope
	}
	kek, err := envelopeKEK(vmk, context)
	if err != nil {
		return nil, err
	}
	dekAEAD, err := gcm(dek)
	if err != nil {
		return nil, err
	}
	aad := envelopeAAD(context)
	out := make([]byte, 0, envelopeOverhead+len(plaintext))
	out = append(out, Version)
	out = append(out, nonceW...)
	out = kek.Seal(out, nonceW, dek, aad)
	out = append(out, nonceC...)
	return dekAEAD.Seal(out, nonceC, plaintext, aad), nil
}

// OpenEnvelope opens a Tessera v1 envelope.
func OpenEnvelope(vmk []byte, context string, envelope []byte) ([]byte, error) {
	if len(vmk) == 0 || context == "" || len(envelope) < envelopeOverhead || envelope[0] != Version {
		return nil, ErrEnvelope
	}
	o := 1
	nonceW := envelope[o : o+envelopeNonceLen]
	o += envelopeNonceLen
	wrapped := envelope[o : o+envelopeDEKLen+16]
	o += envelopeDEKLen + 16
	nonceC := envelope[o : o+envelopeNonceLen]
	o += envelopeNonceLen
	kek, err := envelopeKEK(vmk, context)
	if err != nil {
		return nil, ErrEnvelope
	}
	aad := envelopeAAD(context)
	dek, err := kek.Open(nil, nonceW, wrapped, aad)
	if err != nil {
		return nil, ErrEnvelope
	}
	dekAEAD, err := gcm(dek)
	if err != nil {
		return nil, ErrEnvelope
	}
	pt, err := dekAEAD.Open(nil, nonceC, envelope[o:], aad)
	if err != nil {
		return nil, ErrEnvelope
	}
	return pt, nil
}
