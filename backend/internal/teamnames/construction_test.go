package teamnames

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The construction's own properties, independent of the shared vectors (vectors_test.go): every binding
// of design §8.2's negative list, the padding bounds, the envelope, and a cross-check of the production
// suite against the standard library's own HPKE (base mode, the only mode crypto/hpke implements).

type party struct {
	id  uuid.UUID
	key *ecdh.PrivateKey
}

func newParty(t *testing.T) party {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return party{id: uuid.New(), key: k}
}

func TestInfoBindsTheTeamAndBothPeopleInOrder(t *testing.T) {
	team, sender, recipient := uuid.New(), uuid.New(), uuid.New()
	info := Info(team, sender, recipient)
	want := append(append(append(append([]byte("pulse/team-names/v1"), 0x00), team[:]...), sender[:]...), recipient[:]...)
	if !bytes.Equal(info, want) || len(info) != 68 {
		t.Fatalf("info = %x (%d bytes), want %x (68)", info, len(info), want)
	}
	if bytes.Equal(info, Info(team, recipient, sender)) {
		t.Error("swapping sender and recipient leaves info unchanged")
	}
}

func TestPadNameBounds(t *testing.T) {
	for _, name := range []string{"", strings.Repeat("a", MaxNameBytes+1), "\xff\xfe", strings.Repeat("é", 201)} {
		if _, err := PadName(name); !errors.Is(err, ErrName) {
			t.Errorf("PadName(%d bytes) = %v, want ErrName", len(name), err)
		}
	}
	for _, name := range []string{"A", "Ada Lovelace", strings.Repeat("a", MaxNameBytes), "名前"} {
		pt, err := PadName(name)
		if err != nil || len(pt) != PaddedNameLen {
			t.Fatalf("PadName(%q) = %d bytes, %v", name, len(pt), err)
		}
		if int(pt[0])<<8|int(pt[1]) != len(name) || string(pt[2:2+len(name)]) != name || !allZero(pt[2+len(name):]) {
			t.Errorf("PadName(%q) is not I2OSP(len, 2) || name || zeros", name)
		}
		if got, err := UnpadName(pt); err != nil || got != name {
			t.Errorf("UnpadName(PadName(%q)) = %q, %v", name, got, err)
		}
	}
}

func TestUnpadNameRefusesWhatNoBrowserSeals(t *testing.T) {
	good, _ := PadName("Ada")
	cases := map[string]func([]byte) []byte{
		"length 0":           func(p []byte) []byte { p[0], p[1] = 0, 0; return p },
		"length 401":         func(p []byte) []byte { p[0], p[1] = 0x01, 0x91; return p },
		"length past block":  func(p []byte) []byte { p[0], p[1] = 0x01, 0xff; return p },
		"non-zero padding":   func(p []byte) []byte { p[100] = 1; return p },
		"invalid UTF-8":      func(p []byte) []byte { p[2] = 0xff; return p },
		"short plaintext":    func(p []byte) []byte { return p[:PaddedNameLen-1] },
		"unpadded plaintext": func(p []byte) []byte { return p[:5] },
	}
	for name, mutate := range cases {
		if got, err := UnpadName(mutate(bytes.Clone(good))); !errors.Is(err, ErrPlaintext) {
			t.Errorf("%s: UnpadName = %q, %v; want ErrPlaintext", name, got, err)
		}
	}
}

func TestSealNameOpensOnlyForItsRecipientFromItsSender(t *testing.T) {
	a, b, c := newParty(t), newParty(t), newParty(t)
	team := uuid.New()
	sealed, err := SealName(team, a.id, b.id, b.key.PublicKey(), a.key, "Ada")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if len(sealed) != SealedLen || sealed[0] != Version || ValidateSealed(sealed) != nil {
		t.Fatalf("sealed row: %d bytes, version %#x, valid %v", len(sealed), sealed[0], ValidateSealed(sealed))
	}
	again, _ := SealName(team, a.id, b.id, b.key.PublicKey(), a.key, "Ada")
	if bytes.Equal(sealed[1:1+PublicKeyLen], again[1:1+PublicKeyLen]) || bytes.Equal(sealed, again) {
		t.Error("two seals share an ephemeral key")
	}
	if name, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), sealed); err != nil || name != "Ada" {
		t.Fatalf("open = %q, %v", name, err)
	}

	// Design §8.2's negative list: every binding must fail to open.
	flipped := bytes.Clone(sealed)
	flipped[len(flipped)-20] ^= 0x01
	for what, open := range map[string]func() (string, error){
		"another team id":              func() (string, error) { return OpenName(uuid.New(), a.id, b.id, b.key, a.key.PublicKey(), sealed) },
		"sender and recipient swapped": func() (string, error) { return OpenName(team, b.id, a.id, b.key, a.key.PublicKey(), sealed) },
		"another recipient key":        func() (string, error) { return OpenName(team, a.id, b.id, c.key, a.key.PublicKey(), sealed) },
		"another sender key":           func() (string, error) { return OpenName(team, a.id, b.id, b.key, c.key.PublicKey(), sealed) },
		"another recipient id":         func() (string, error) { return OpenName(team, a.id, c.id, b.key, a.key.PublicKey(), sealed) },
		"one flipped ciphertext byte":  func() (string, error) { return OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), flipped) },
	} {
		if name, err := open(); !errors.Is(err, ErrOpen) {
			t.Errorf("%s: open = %q, %v; want ErrOpen", what, name, err)
		}
	}

	// aad 0x02: a body sealed under another version's aad does not open as v1, even relabelled.
	pt, _ := PadName("Ada")
	eph, _ := ecdh.P256().GenerateKey(rand.Reader)
	enc, ct, err := SuiteP256SHA256AES256.sealSingleShot(b.key.PublicKey(), a.key, eph, Info(team, a.id, b.id), []byte{0x02}, pt)
	if err != nil {
		t.Fatalf("seal with aad 0x02: %v", err)
	}
	relabelled := append(append([]byte{Version}, enc...), ct...)
	if name, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), relabelled); !errors.Is(err, ErrOpen) {
		t.Errorf("aad 0x02 under wire version 0x01: open = %q, %v; want ErrOpen", name, err)
	}

	// Refused before anything is derived: an unknown version even when the enc is not a point, a body of
	// the wrong length, and an unpadded plaintext (whose body is short).
	v2 := bytes.Clone(sealed)
	v2[0] = 0x02
	for i := 1; i <= PublicKeyLen; i++ {
		v2[i] = 0xff
	}
	if _, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), v2); !errors.Is(err, ErrSealedVersion) {
		t.Errorf("version 0x02: %v, want ErrSealedVersion", err)
	}
	if _, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), sealed[:SealedLen-1]); !errors.Is(err, ErrSealedLength) {
		t.Errorf("truncated: %v, want ErrSealedLength", err)
	}
	enc, ct, _ = SuiteP256SHA256AES256.sealSingleShot(b.key.PublicKey(), a.key, eph, Info(team, a.id, b.id), rowAAD(), []byte("Ada"))
	unpadded := append(append([]byte{Version}, enc...), ct...)
	if _, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), unpadded); !errors.Is(err, ErrSealedLength) {
		t.Errorf("unpadded plaintext: %v, want ErrSealedLength", err)
	}
	if ValidateSealed(unpadded) == nil {
		t.Error("the server would store an unpadded row")
	}
}

// TestOpenNameRefusesTheVersionBeforeTheLength: the browser's order (review I4), so a short body with an
// unknown version is the same refusal on both sides and a future vector need not choose.
func TestOpenNameRefusesTheVersionBeforeTheLength(t *testing.T) {
	a, b := newParty(t), newParty(t)
	team := uuid.New()
	for what, body := range map[string][]byte{
		"100 bytes starting 0x02": append([]byte{0x02}, make([]byte, 99)...),
		"an empty body":           nil,
	} {
		if _, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), body); !errors.Is(err, ErrSealedVersion) {
			t.Errorf("%s: %v, want ErrSealedVersion", what, err)
		}
	}
	if _, err := OpenName(team, a.id, b.id, b.key, a.key.PublicKey(), append([]byte{Version}, make([]byte, 99)...)); !errors.Is(err, ErrSealedLength) {
		t.Errorf("100 bytes starting 0x01: %v, want ErrSealedLength", err)
	}
}

func mustTag(t *testing.T, secret []byte, name string, team uuid.UUID, recipientKeyID, sealedHash []byte) []byte {
	t.Helper()
	tag, err := NameTag(secret, name, team, recipientKeyID, sealedHash)
	if err != nil {
		t.Fatalf("name tag: %v", err)
	}
	return tag
}

// TestNameTagIsBoundToTheTeamAndTheWholeRow: review M1. The tag covers the team and the hash of the whole
// row, so a genuine row's metadata over another ciphertext behind the same enc, or a genuine row copied into
// another team, fails it; and it refuses a key id or sealed hash of the wrong length (review I2).
func TestNameTagIsBoundToTheTeamAndTheWholeRow(t *testing.T) {
	a, b := newParty(t), newParty(t)
	team, otherTeam := uuid.New(), uuid.New()
	secret, other := bytes.Repeat([]byte{1}, TagSecretLen), bytes.Repeat([]byte{2}, TagSecretLen)
	keyID := KeyID(b.key.PublicKey().Bytes())
	row, err := SealName(team, a.id, b.id, b.key.PublicKey(), a.key, "Ada")
	if err != nil {
		t.Fatal(err)
	}
	replaced := bytes.Clone(row) // the same version byte and enc, another ciphertext: still a row the server stores
	replaced[1+PublicKeyLen+100] ^= 0x01
	if ValidateSealed(replaced) != nil {
		t.Fatal("the replaced row would be refused by the server; the replay needs one it stores")
	}
	tag := mustTag(t, secret, "Ada", team, keyID, SealedHash(row))
	if len(tag) != NameTagLen || !bytes.Equal(tag, mustTag(t, secret, "Ada", team, keyID, SealedHash(row))) {
		t.Fatalf("tag = %x: want %d deterministic bytes", tag, NameTagLen)
	}
	otherKeyID := bytes.Clone(keyID)
	otherKeyID[0] ^= 0x01
	for what, got := range map[string][]byte{
		"another name":                           mustTag(t, secret, "Ada ", team, keyID, SealedHash(row)),
		"another team":                           mustTag(t, secret, "Ada", otherTeam, keyID, SealedHash(row)),
		"another recipient key":                  mustTag(t, secret, "Ada", team, otherKeyID, SealedHash(row)),
		"another ciphertext behind the same enc": mustTag(t, secret, "Ada", team, keyID, SealedHash(replaced)),
		"another person's secret":                mustTag(t, other, "Ada", team, keyID, SealedHash(row)),
	} {
		if bytes.Equal(got, tag) {
			t.Errorf("%s gives the same tag", what)
		}
	}
	for what, c := range map[string]struct {
		keyID, hash []byte
		want        error
	}{
		"a 31-byte key id":                  {keyID[:KeyIDLen-1], SealedHash(row), ErrKeyIDLength},
		"a 33-byte key id":                  {append(bytes.Clone(keyID), 0), SealedHash(row), ErrKeyIDLength},
		"a 31-byte sealed hash":             {keyID, SealedHash(row)[:SealedHashLen-1], ErrSealedHashLength},
		"a 33-byte sealed hash":             {keyID, append(SealedHash(row), 0), ErrSealedHashLength},
		"the row's enc in the hash's place": {keyID, row[1 : 1+PublicKeyLen], ErrSealedHashLength},
	} {
		if got, err := NameTag(secret, "Ada", team, c.keyID, c.hash); !errors.Is(err, c.want) || got != nil {
			t.Errorf("%s: %x, %v; want %v and no tag", what, got, err, c.want)
		}
	}
}

func TestEnvelopeOpensOnlyUnderItsKeyAndContext(t *testing.T) {
	vmk, otherVMK := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{8}, 32)
	p := newParty(t)
	pt, err := IdentityPlaintext(p.key.Bytes(), p.key.PublicKey().Bytes(), bytes.Repeat([]byte{5}, TagSecretLen))
	if err != nil {
		t.Fatal(err)
	}
	env, err := SealEnvelope(vmk, IdentityContext, pt)
	if err != nil || len(env) != SealedPrivateKeyLen || ValidateSealedPrivateKey(env) != nil {
		t.Fatalf("envelope: %d bytes, %v", len(env), err)
	}
	got, err := OpenEnvelope(vmk, IdentityContext, env)
	if err != nil || !bytes.Equal(got, pt) {
		t.Fatalf("open: %v", err)
	}
	if id, err := ParseIdentity(got); err != nil || !bytes.Equal(id.Public, p.key.PublicKey().Bytes()) {
		t.Fatalf("parse: %v", err)
	}
	flipped, v2 := bytes.Clone(env), bytes.Clone(env)
	flipped[100] ^= 1
	v2[0] = 0x02
	for what, open := range map[string]func() ([]byte, error){
		"another vault key":       func() ([]byte, error) { return OpenEnvelope(otherVMK, IdentityContext, env) },
		"the vault's own context": func() ([]byte, error) { return OpenEnvelope(vmk, "vault", env) },
		"a flipped byte":          func() ([]byte, error) { return OpenEnvelope(vmk, IdentityContext, flipped) },
		"version 0x02":            func() ([]byte, error) { return OpenEnvelope(vmk, IdentityContext, v2) },
		"a short envelope":        func() ([]byte, error) { return OpenEnvelope(vmk, IdentityContext, env[:88]) },
		"no context":              func() ([]byte, error) { return OpenEnvelope(vmk, "", env) },
	} {
		if _, err := open(); !errors.Is(err, ErrEnvelope) {
			t.Errorf("%s: %v, want ErrEnvelope", what, err)
		}
	}
}

// TestParseIdentityRefusesAMismatchedPair: a d that does not give the pub beside it (review N2).
func TestParseIdentityRefusesAMismatchedPair(t *testing.T) {
	a, b := newParty(t), newParty(t)
	tag := bytes.Repeat([]byte{5}, TagSecretLen)
	mismatched, _ := IdentityPlaintext(a.key.Bytes(), b.key.PublicKey().Bytes(), tag)
	if _, err := ParseIdentity(mismatched); !errors.Is(err, ErrIdentity) {
		t.Errorf("mismatched pair: %v, want ErrIdentity", err)
	}
	good, _ := IdentityPlaintext(a.key.Bytes(), a.key.PublicKey().Bytes(), tag)
	wrongVersion := bytes.Clone(good)
	wrongVersion[0] = 0x02
	for what, pt := range map[string][]byte{"version 0x02": wrongVersion, "one byte short": good[:IdentityPlaintextLen-1]} {
		if _, err := ParseIdentity(pt); !errors.Is(err, ErrIdentity) {
			t.Errorf("%s: %v, want ErrIdentity", what, err)
		}
	}
}

// TestProductionSuiteAgreesWithTheStandardLibrary: crypto/hpke (Go 1.26) implements HPKE base mode for
// DHKEM(P-256, HKDF-SHA256), HKDF-SHA256 and AES-256-GCM, independently of this reference. Each side must
// open what the other sealed, with the production info and aad and a padded name: the KEM, the key
// schedule, the suite id and the AEAD key length agree for the exact production suite. (Auth mode, which
// crypto/hpke does not implement, is checked against the shared vectors instead.)
func TestProductionSuiteAgreesWithTheStandardLibrary(t *testing.T) {
	s := SuiteP256SHA256AES256
	r := newParty(t)
	info, pt := Info(uuid.New(), uuid.New(), r.id), mustPad(t, "Ada Lovelace")
	pub, err := hpke.NewDHKEMPublicKey(r.key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	priv, err := hpke.NewDHKEMPrivateKey(r.key)
	if err != nil {
		t.Fatal(err)
	}

	enc, sender, err := hpke.NewSender(pub, hpke.HKDFSHA256(), hpke.AES256GCM(), info)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := sender.Seal(rowAAD(), pt)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.openSingleShot(enc, r.key, nil, info, rowAAD(), ct); err != nil || !bytes.Equal(got, pt) {
		t.Errorf("the reference does not open crypto/hpke's seal: %v", err)
	}

	eph, _ := ecdh.P256().GenerateKey(rand.Reader)
	enc, ct, err = s.sealSingleShot(r.key.PublicKey(), nil, eph, info, rowAAD(), pt)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := hpke.NewRecipient(enc, priv, hpke.HKDFSHA256(), hpke.AES256GCM(), info)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := recipient.Open(rowAAD(), ct); err != nil || !bytes.Equal(got, pt) {
		t.Errorf("crypto/hpke does not open the reference's seal: %v", err)
	}
}

func mustPad(t *testing.T, name string) []byte {
	t.Helper()
	pt, err := PadName(name)
	if err != nil {
		t.Fatal(err)
	}
	return pt
}
