package teamnames

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The known-answer vectors. All three files are SHARED with pulse-frontend, byte for byte: they were
// produced once, outside this package (RFC 9180's subset verbatim from the CFRG test vectors;
// team-names-v1.json and team-emails-v1.json by a generator whose seals were compared with Cloudflare
// CIRCL's output for the same inputs), and both repositories pin the same SHA-256 so a drift on either side
// fails. This package VERIFIES them: it opens, derives and re-seals with the vectors' fixed inputs and
// compares every byte. It never writes them.
//
// 🔴 If a vector disagrees with this reference, the vector is not "fixed": the case and the bytes go to the
// design's Log, and both sides find out who misread the construction.

const (
	rfcSubsetFile           = "testdata/rfc9180-subset.json"
	teamNamesV1File         = "testdata/team-names-v1.json"
	teamEmailsV1File        = "testdata/team-emails-v1.json"
	rfcSubsetSHA256         = "a4363ed2d3c79025c4f77beb28e8a9aef930cbcde58acf1f89e980601058df03"
	teamNamesV1SHA256       = "b0e69b702356fbf5a0adbd193936a630dbe9a19705bad74fb216bc7dedbde36d"
	teamEmailsV1SHA256      = "5c0baa685c5a72e9f3e6c25fb655a3af19b4bd489f70514cd92688e58915bd5f"
	wantSealsInVectors      = 10
	wantEmailSealsInVectors = 12
)

// hexBytes is a lower-case hex string in the vector files.
type hexBytes []byte

func (h *hexBytes) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return fmt.Errorf("not hex: %w", err)
	}
	*h = raw
	return nil
}

func readVectors(t *testing.T, file string, into any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a field this test does not read is a field it does not check
	if err := dec.Decode(into); err != nil {
		t.Fatalf("decode %s: %v", file, err)
	}
}

// TestVectorFilesArePinned: the bytes both repositories test. A changed file is a changed contract.
func TestVectorFilesArePinned(t *testing.T) {
	for file, want := range map[string]string{rfcSubsetFile: rfcSubsetSHA256, teamNamesV1File: teamNamesV1SHA256, teamEmailsV1File: teamEmailsV1SHA256} {
		raw, err := os.ReadFile(filepath.FromSlash(file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != want {
			t.Errorf("%s has SHA-256 %s, want %s: the shared vectors changed on this side only", file, got, want)
		}
	}
}

type rfcVectorFile struct {
	Source  string `json:"source"`
	Vectors []struct {
		Section string `json:"section"`
		Vector  struct {
			Mode               int      `json:"mode"`
			KEMID              uint16   `json:"kem_id"`
			KDFID              uint16   `json:"kdf_id"`
			AEADID             uint16   `json:"aead_id"`
			Info               hexBytes `json:"info"`
			IkmE               hexBytes `json:"ikmE"`
			IkmR               hexBytes `json:"ikmR"`
			IkmS               hexBytes `json:"ikmS"`
			PkEm               hexBytes `json:"pkEm"`
			SkEm               hexBytes `json:"skEm"`
			PkRm               hexBytes `json:"pkRm"`
			SkRm               hexBytes `json:"skRm"`
			PkSm               hexBytes `json:"pkSm"`
			SkSm               hexBytes `json:"skSm"`
			Enc                hexBytes `json:"enc"`
			SharedSecret       hexBytes `json:"shared_secret"`
			KeyScheduleContext hexBytes `json:"key_schedule_context"`
			Secret             hexBytes `json:"secret"`
			Key                hexBytes `json:"key"`
			BaseNonce          hexBytes `json:"base_nonce"`
			ExporterSecret     hexBytes `json:"exporter_secret"`
			Encryptions        []struct {
				AAD   hexBytes `json:"aad"`
				CT    hexBytes `json:"ct"`
				Nonce hexBytes `json:"nonce"`
				PT    hexBytes `json:"pt"`
			} `json:"encryptions"`
		} `json:"vector"`
	} `json:"vectors"`
}

func suiteByIDs(kem, kdf, aead uint16) (Suite, bool) {
	for _, s := range []Suite{SuiteP256SHA256AES128, SuiteP256SHA256AES256, SuiteP521SHA512AES256} {
		if s.KEMID == kem && s.KDFID == kdf && s.AEADID == aead {
			return s, true
		}
	}
	return Suite{}, false
}

func mustPrivate(t *testing.T, curve ecdh.Curve, sk, wantPub []byte, what string) *ecdh.PrivateKey {
	t.Helper()
	k, err := curve.NewPrivateKey(sk)
	if err != nil {
		t.Fatalf("%s: private key: %v", what, err)
	}
	if !bytes.Equal(k.PublicKey().Bytes(), wantPub) {
		t.Fatalf("%s: the public key derived from the private key is not the vector's", what)
	}
	return k
}

// TestRFC9180Vectors runs RFC 9180 A.3.1 and A.3.3 (DHKEM(P-256, HKDF-SHA256), HKDF-SHA256, AES-128-GCM,
// base and auth) and A.6.1 and A.6.3 (DHKEM(P-521, HKDF-SHA512), HKDF-SHA512, AES-256-GCM, base and auth)
// through the reference: every intermediate of the KEM and the key schedule, the first ciphertext, and
// the open. Between them they check the labelled-info length prefix, both KDFs, and the production AEAD id
// and key length (aead_id 0x0002, Nk 32) against the standard rather than against ourselves (review L2).
func TestRFC9180Vectors(t *testing.T) {
	var file rfcVectorFile
	readVectors(t, rfcSubsetFile, &file)
	var sections []string
	for _, v := range file.Vectors {
		sections = append(sections, v.Section)
		t.Run(v.Section, func(t *testing.T) {
			vec := v.Vector
			s, ok := suiteByIDs(vec.KEMID, vec.KDFID, vec.AEADID)
			if !ok {
				t.Fatalf("no suite for kem %#04x kdf %#04x aead %#04x", vec.KEMID, vec.KDFID, vec.AEADID)
			}
			skE := mustPrivate(t, s.curve, vec.SkEm, vec.PkEm, "skEm")
			skR := mustPrivate(t, s.curve, vec.SkRm, vec.PkRm, "skRm")
			var (
				skS *ecdh.PrivateKey
				pkS *ecdh.PublicKey
			)
			switch byte(vec.Mode) {
			case ModeBase:
			case ModeAuth:
				skS = mustPrivate(t, s.curve, vec.SkSm, vec.PkSm, "skSm")
				pkS = skS.PublicKey()
			default:
				t.Fatalf("mode %d is neither base nor auth", vec.Mode)
			}

			shared, enc, err := s.encap(skR.PublicKey(), skS, skE)
			if err != nil {
				t.Fatalf("encap: %v", err)
			}
			if !bytes.Equal(enc, vec.Enc) || !bytes.Equal(enc, vec.PkEm) {
				t.Errorf("enc = %x, want %x", enc, vec.Enc)
			}
			if !bytes.Equal(shared, vec.SharedSecret) {
				t.Errorf("shared_secret = %x, want %x", shared, vec.SharedSecret)
			}
			decapped, err := s.decap(vec.Enc, skR, pkS)
			if err != nil || !bytes.Equal(decapped, vec.SharedSecret) {
				t.Errorf("decap = %x (%v), want %x", decapped, err, vec.SharedSecret)
			}
			ks, err := s.keySchedule(byte(vec.Mode), vec.SharedSecret, vec.Info)
			if err != nil {
				t.Fatalf("key schedule: %v", err)
			}
			for _, c := range []struct {
				name      string
				got, want []byte
			}{
				{"key_schedule_context", ks.context, vec.KeyScheduleContext},
				{"secret", ks.secret, vec.Secret},
				{"key", ks.key, vec.Key},
				{"base_nonce", ks.baseNonce, vec.BaseNonce},
				{"exporter_secret", ks.exporterSecret, vec.ExporterSecret},
			} {
				if !bytes.Equal(c.got, c.want) {
					t.Errorf("%s = %x, want %x", c.name, c.got, c.want)
				}
			}
			if len(vec.Encryptions) != 1 || !bytes.Equal(vec.Encryptions[0].Nonce, vec.BaseNonce) {
				t.Fatalf("want exactly the sequence-0 encryption (nonce = base_nonce), have %d", len(vec.Encryptions))
			}
			e := vec.Encryptions[0]
			gotEnc, ct, err := s.sealSingleShot(skR.PublicKey(), skS, skE, vec.Info, e.AAD, e.PT)
			if err != nil {
				t.Fatalf("seal: %v", err)
			}
			if !bytes.Equal(gotEnc, vec.Enc) || !bytes.Equal(ct, e.CT) {
				t.Errorf("seal = enc %x ct %x, want enc %x ct %x", gotEnc, ct, vec.Enc, e.CT)
			}
			pt, err := s.openSingleShot(vec.Enc, skR, pkS, vec.Info, e.AAD, e.CT)
			if err != nil || !bytes.Equal(pt, e.PT) {
				t.Errorf("open = %x (%v), want %x", pt, err, e.PT)
			}
		})
	}
	sort.Strings(sections)
	if got := strings.Join(sections, ","); got != "A.3.1,A.3.3,A.6.1,A.6.3" {
		t.Errorf("sections %s, want A.3.1,A.3.3,A.6.1,A.6.3", got)
	}
}

type tnIdentity struct {
	Label                string   `json:"label"`
	UserID               string   `json:"user_id"`
	VMK                  hexBytes `json:"vmk"`
	PrivateKey           hexBytes `json:"private_key"`
	PublicKey            hexBytes `json:"public_key"`
	KeyID                hexBytes `json:"key_id"`
	TagSecret            hexBytes `json:"tag_secret"`
	EnvelopeContext      string   `json:"envelope_context"`
	EnvelopePlaintext    hexBytes `json:"envelope_plaintext"`
	EnvelopeDEK          hexBytes `json:"envelope_dek"`
	EnvelopeNonceWrap    hexBytes `json:"envelope_nonce_wrap"`
	EnvelopeNonceContent hexBytes `json:"envelope_nonce_content"`
	SealedPrivateKey     hexBytes `json:"sealed_private_key"`
}

type tnSeal struct {
	Description         string   `json:"description"`
	Name                string   `json:"name"`
	NameUTF8            hexBytes `json:"name_utf8"`
	Sender              string   `json:"sender"`
	Recipient           string   `json:"recipient"`
	TeamID              string   `json:"team_id"`
	SenderID            string   `json:"sender_id"`
	RecipientID         string   `json:"recipient_id"`
	SenderKeyID         hexBytes `json:"sender_key_id"`
	RecipientKeyID      hexBytes `json:"recipient_key_id"`
	EphemeralPrivateKey hexBytes `json:"ephemeral_private_key"`
	Info                hexBytes `json:"info"`
	AAD                 hexBytes `json:"aad"`
	Plaintext           hexBytes `json:"plaintext"`
	SharedSecret        hexBytes `json:"shared_secret"`
	Key                 hexBytes `json:"key"`
	BaseNonce           hexBytes `json:"base_nonce"`
	Enc                 hexBytes `json:"enc"`
	Sealed              hexBytes `json:"sealed"`
	SealedHash          hexBytes `json:"sealed_hash"`
	NameTag             hexBytes `json:"name_tag"`
}

type tnVectorFile struct {
	Description string `json:"description"`
	Suite       struct {
		KEMID  uint16 `json:"kem_id"`
		KDFID  uint16 `json:"kdf_id"`
		AEADID uint16 `json:"aead_id"`
	} `json:"suite"`
	WireVersion     int          `json:"wire_version"`
	PaddedSize      int          `json:"padded_size"`
	SealedSize      int          `json:"sealed_size"`
	MaxNameBytes    int          `json:"max_name_bytes"`
	InfoLabel       string       `json:"info_label"`
	TagLabel        string       `json:"tag_label"`
	IdentityContext string       `json:"identity_context"`
	Identities      []tnIdentity `json:"identities"`
	Seals           []tnSeal     `json:"seals"`
	OpenNegatives   []struct {
		Description     string   `json:"description"`
		Outcome         string   `json:"outcome"`
		Opener          string   `json:"opener"`
		TeamID          string   `json:"team_id"`
		SenderID        string   `json:"sender_id"`
		RecipientID     string   `json:"recipient_id"`
		SenderPublicKey hexBytes `json:"sender_public_key"`
		Sealed          hexBytes `json:"sealed"`
	} `json:"open_negatives"`
	TagNegatives []struct {
		Description    string   `json:"description"`
		Outcome        string   `json:"outcome"`
		Row            int      `json:"row"`
		Name           string   `json:"name"`
		TagSecret      hexBytes `json:"tag_secret"`
		TeamID         string   `json:"team_id"`
		RecipientKeyID hexBytes `json:"recipient_key_id"`
		Sealed         hexBytes `json:"sealed"`
		SealedHash     hexBytes `json:"sealed_hash"`
	} `json:"tag_negatives"`
	EnvelopeNegatives []struct {
		Description string   `json:"description"`
		Outcome     string   `json:"outcome"`
		EnvelopeOf  string   `json:"envelope_of"`
		Context     string   `json:"context"`
		VMK         hexBytes `json:"vmk"`
	} `json:"envelope_negatives"`
}

// openedIdentity is one identity after its envelope was opened and checked.
type openedIdentity struct {
	tnIdentity
	id       Identity
	userUUID uuid.UUID
}

func readTeamNamesVectors(t *testing.T) (tnVectorFile, map[string]openedIdentity) {
	t.Helper()
	var file tnVectorFile
	readVectors(t, teamNamesV1File, &file)
	ids := map[string]openedIdentity{}
	for _, v := range file.Identities {
		pt, err := OpenEnvelope(v.VMK, v.EnvelopeContext, v.SealedPrivateKey)
		if err != nil {
			t.Fatalf("identity %s: the envelope does not open under its VMK: %v", v.Label, err)
		}
		id, err := ParseIdentity(pt)
		if err != nil {
			t.Fatalf("identity %s: %v", v.Label, err)
		}
		u, err := uuid.Parse(v.UserID)
		if err != nil {
			t.Fatalf("identity %s: user id: %v", v.Label, err)
		}
		ids[v.Label] = openedIdentity{tnIdentity: v, id: id, userUUID: u}
	}
	return file, ids
}

// TestTeamNamesV1Identities: every identity envelope opens under its VMK in the identity context, holds
// 0x01 || d || pub || tag_secret, its d gives its pub (review N2: a mismatched pair would pass JWK import
// and fail every seal), its key id is SHA-256 of pub, and re-sealing the plaintext with the vector's DEK
// and nonces gives the envelope byte for byte (the Tessera v1 layout).
func TestTeamNamesV1Identities(t *testing.T) {
	file, ids := readTeamNamesVectors(t)
	if len(ids) != len(file.Identities) || len(ids) < 3 {
		t.Fatalf("%d identities (labels must be distinct), want at least 3", len(file.Identities))
	}
	for _, v := range file.Identities {
		o := ids[v.Label]
		if v.EnvelopeContext != IdentityContext || len(v.SealedPrivateKey) != SealedPrivateKeyLen {
			t.Errorf("%s: context %q, envelope %d bytes; want %q and %d", v.Label, v.EnvelopeContext, len(v.SealedPrivateKey), IdentityContext, SealedPrivateKeyLen)
		}
		if err := ValidateSealedPrivateKey(v.SealedPrivateKey); err != nil {
			t.Errorf("%s: the server would refuse the envelope: %v", v.Label, err)
		}
		if err := ValidatePublicKey(v.PublicKey); err != nil {
			t.Errorf("%s: the server would refuse the public key: %v", v.Label, err)
		}
		want, err := IdentityPlaintext(v.PrivateKey, v.PublicKey, v.TagSecret)
		if err != nil {
			t.Fatalf("%s: %v", v.Label, err)
		}
		if pt, _ := OpenEnvelope(v.VMK, v.EnvelopeContext, v.SealedPrivateKey); !bytes.Equal(pt, want) || !bytes.Equal(pt, v.EnvelopePlaintext) {
			t.Errorf("%s: envelope plaintext %x, want %x", v.Label, pt, v.EnvelopePlaintext)
		}
		if !bytes.Equal(o.id.Private.Bytes(), v.PrivateKey) || !bytes.Equal(o.id.Public, v.PublicKey) || !bytes.Equal(o.id.TagSecret, v.TagSecret) {
			t.Errorf("%s: the opened identity is not the vector's d, pub and tag secret", v.Label)
		}
		if !bytes.Equal(KeyID(v.PublicKey), v.KeyID) {
			t.Errorf("%s: key id %x, want SHA-256(pub) %x", v.Label, v.KeyID, KeyID(v.PublicKey))
		}
		resealed, err := sealEnvelope(v.VMK, v.EnvelopeContext, v.EnvelopePlaintext, v.EnvelopeDEK, v.EnvelopeNonceWrap, v.EnvelopeNonceContent)
		if err != nil || !bytes.Equal(resealed, v.SealedPrivateKey) {
			t.Errorf("%s: re-sealed envelope %x (%v), want %x", v.Label, resealed, err, v.SealedPrivateKey)
		}
	}
	for _, n := range file.EnvelopeNegatives {
		if n.Outcome != "open_fails" {
			t.Fatalf("envelope negative %q: unknown outcome %q", n.Description, n.Outcome)
		}
		o, ok := ids[n.EnvelopeOf]
		if !ok {
			t.Fatalf("envelope negative %q names no identity %q", n.Description, n.EnvelopeOf)
		}
		if pt, err := OpenEnvelope(n.VMK, n.Context, o.SealedPrivateKey); !errors.Is(err, ErrEnvelope) {
			t.Errorf("envelope negative %q: opened (%x, %v), want ErrEnvelope", n.Description, pt, err)
		}
	}
}

// TestTeamNamesV1Seals: every seal of the full construction, re-derived and re-sealed from the vector's
// inputs (its ephemeral key through the test-only seam) and compared byte for byte, then opened, then its
// name tag recomputed over the team, the recipient key id and the SHA-256 of the whole row.
func TestTeamNamesV1Seals(t *testing.T) {
	file, ids := readTeamNamesVectors(t)
	s := SuiteP256SHA256AES256
	if file.Suite.KEMID != s.KEMID || file.Suite.KDFID != s.KDFID || file.Suite.AEADID != s.AEADID {
		t.Errorf("vector suite %+v, want the production suite %#04x/%#04x/%#04x", file.Suite, s.KEMID, s.KDFID, s.AEADID)
	}
	if file.WireVersion != int(Version) || file.PaddedSize != PaddedNameLen || file.SealedSize != SealedLen || file.MaxNameBytes != MaxNameBytes {
		t.Errorf("vector sizes version %d padded %d sealed %d max %d, want %d %d %d %d", file.WireVersion, file.PaddedSize,
			file.SealedSize, file.MaxNameBytes, Version, PaddedNameLen, SealedLen, MaxNameBytes)
	}
	if file.InfoLabel != infoLabel || file.TagLabel != nameTagLabel || file.IdentityContext != IdentityContext {
		t.Errorf("vector labels %q %q %q, want %q %q %q", file.InfoLabel, file.TagLabel, file.IdentityContext, infoLabel, nameTagLabel, IdentityContext)
	}
	if len(file.Seals) != wantSealsInVectors {
		t.Fatalf("%d seals, want %d", len(file.Seals), wantSealsInVectors)
	}
	teams, longest := map[string]bool{}, 0
	for i, v := range file.Seals {
		t.Run(fmt.Sprintf("%d %s", i, v.Description), func(t *testing.T) {
			sender, okS := ids[v.Sender]
			recipient, okR := ids[v.Recipient]
			if !okS || !okR || sender.UserID != v.SenderID || recipient.UserID != v.RecipientID {
				t.Fatalf("sender %q and recipient %q must be identities with the row's ids", v.Sender, v.Recipient)
			}
			team := uuid.MustParse(v.TeamID)
			if !bytes.Equal(v.NameUTF8, []byte(v.Name)) {
				t.Errorf("name_utf8 %x is not the name's UTF-8 %x", v.NameUTF8, []byte(v.Name))
			}
			pt, err := PadName(v.Name)
			if err != nil || !bytes.Equal(pt, v.Plaintext) {
				t.Errorf("padded plaintext %x (%v), want %x", pt, err, v.Plaintext)
			}
			if info := Info(team, sender.userUUID, recipient.userUUID); !bytes.Equal(info, v.Info) || len(info) != 68 {
				t.Errorf("info %x, want %x (68 bytes)", info, v.Info)
			}
			if !bytes.Equal(v.AAD, rowAAD()) {
				t.Errorf("aad %x, want %x", v.AAD, rowAAD())
			}
			if !bytes.Equal(v.SenderKeyID, sender.KeyID) || !bytes.Equal(v.RecipientKeyID, recipient.KeyID) {
				t.Errorf("the row's key ids are not its two people's")
			}

			eph, err := s.curve.NewPrivateKey(v.EphemeralPrivateKey)
			if err != nil {
				t.Fatalf("ephemeral key: %v", err)
			}
			pkR, err := s.curve.NewPublicKey(recipient.PublicKey)
			if err != nil {
				t.Fatalf("recipient key: %v", err)
			}
			shared, enc, err := s.encap(pkR, sender.id.Private, eph)
			if err != nil || !bytes.Equal(shared, v.SharedSecret) || !bytes.Equal(enc, v.Enc) {
				t.Errorf("auth encap = shared %x enc %x (%v), want %x and %x", shared, enc, err, v.SharedSecret, v.Enc)
			}
			ks, err := s.keySchedule(ModeAuth, v.SharedSecret, v.Info)
			if err != nil || !bytes.Equal(ks.key, v.Key) || !bytes.Equal(ks.baseNonce, v.BaseNonce) {
				t.Errorf("key schedule = key %x nonce %x (%v), want %x and %x", ks.key, ks.baseNonce, err, v.Key, v.BaseNonce)
			}

			sealed, err := sealName(team, sender.userUUID, recipient.userUUID, pkR, sender.id.Private, eph, v.Name)
			if err != nil || !bytes.Equal(sealed, v.Sealed) {
				t.Errorf("re-sealed row differs from the vector (%v):\n got  %x\n want %x", err, sealed, v.Sealed)
			}
			if err := ValidateSealed(v.Sealed); err != nil {
				t.Errorf("the server would refuse the row: %v", err)
			}
			if len(v.Sealed) < 1+PublicKeyLen || !bytes.Equal(v.Sealed[1:1+PublicKeyLen], v.Enc) {
				t.Errorf("the row's bytes 1-65 are not its enc")
			}
			if !bytes.Equal(SealedHash(v.Sealed), v.SealedHash) {
				t.Errorf("sealed_hash %x, want SHA-256 of the row %x", v.SealedHash, SealedHash(v.Sealed))
			}
			pkS, err := s.curve.NewPublicKey(sender.PublicKey)
			if err != nil {
				t.Fatalf("sender key: %v", err)
			}
			name, err := OpenName(team, sender.userUUID, recipient.userUUID, recipient.id.Private, pkS, v.Sealed)
			if err != nil || name != v.Name {
				t.Errorf("open = %q (%v), want %q", name, err, v.Name)
			}
			if tag, err := NameTag(sender.TagSecret, v.Name, team, v.RecipientKeyID, v.SealedHash); err != nil || !bytes.Equal(tag, v.NameTag) {
				t.Errorf("name tag %x (%v), want %x", tag, err, v.NameTag)
			}
			teams[v.TeamID] = true
			longest = max(longest, len(v.NameUTF8))
		})
	}
	if len(teams) < 2 || longest != MaxNameBytes {
		t.Errorf("the seals cover %d teams and a longest name of %d bytes; want two teams and a %d-byte name", len(teams), longest, MaxNameBytes)
	}
}

// TestTeamNamesV1Negatives: each binding, each refusal before any cryptography, each malformed plaintext,
// and each tag binding, as the vectors name them; every case must fail, and fail in its own way.
func TestTeamNamesV1Negatives(t *testing.T) {
	file, ids := readTeamNamesVectors(t)
	want := map[string]error{
		"open_fails":      ErrOpen,
		"refused_version": ErrSealedVersion,
		"refused_length":  ErrSealedLength,
		"no_name":         ErrPlaintext,
	}
	seen := map[string]int{}
	for _, n := range file.OpenNegatives {
		wantErr, ok := want[n.Outcome]
		if !ok {
			t.Fatalf("open negative %q: unknown outcome %q", n.Description, n.Outcome)
		}
		seen[n.Outcome]++
		opener, ok := ids[n.Opener]
		if !ok {
			t.Fatalf("open negative %q: no identity %q", n.Description, n.Opener)
		}
		pkS, err := SuiteP256SHA256AES256.curve.NewPublicKey(n.SenderPublicKey)
		if err != nil {
			t.Fatalf("open negative %q: sender key: %v", n.Description, err)
		}
		name, err := OpenName(uuid.MustParse(n.TeamID), uuid.MustParse(n.SenderID), uuid.MustParse(n.RecipientID), opener.id.Private, pkS, n.Sealed)
		if !errors.Is(err, wantErr) {
			t.Errorf("open negative %q: got (%q, %v), want %v", n.Description, name, err, wantErr)
		}
		// What the server refuses before storing: exactly the length and the version cases.
		if refused := ValidateSealed(n.Sealed) != nil; (n.Outcome == "refused_length" || n.Outcome == "refused_version") && !refused {
			t.Errorf("open negative %q: the server would store it", n.Description)
		}
	}
	for outcome := range want {
		if seen[outcome] == 0 {
			t.Errorf("no open negative with outcome %s", outcome)
		}
	}
	// Review M1's replay, both halves, found by shape rather than by description: the row's own metadata and
	// team over another ciphertext behind the same version byte and enc (a row the server stores and nobody
	// opens), and the row's own bytes and metadata in another team.
	var replaced, carried bool
	for _, n := range file.TagNegatives {
		if n.Outcome != "mismatch" || n.Row < 0 || n.Row >= len(file.Seals) {
			t.Fatalf("tag negative %q: outcome %q row %d", n.Description, n.Outcome, n.Row)
		}
		if !bytes.Equal(SealedHash(n.Sealed), n.SealedHash) {
			t.Errorf("tag negative %q: sealed_hash is not SHA-256 of its sealed bytes", n.Description)
		}
		team, err := uuid.Parse(n.TeamID)
		if err != nil {
			t.Fatalf("tag negative %q: team id: %v", n.Description, err)
		}
		tag, err := NameTag(n.TagSecret, n.Name, team, n.RecipientKeyID, n.SealedHash)
		if err != nil {
			t.Fatalf("tag negative %q: %v", n.Description, err)
		}
		row := file.Seals[n.Row]
		if bytes.Equal(tag, row.NameTag) {
			t.Errorf("tag negative %q: the tag matches row %d's", n.Description, n.Row)
		}
		sameMetadata := bytes.Equal(n.TagSecret, ids[row.Sender].TagSecret) && n.Name == row.Name && bytes.Equal(n.RecipientKeyID, row.RecipientKeyID)
		switch {
		case sameMetadata && n.TeamID == row.TeamID && len(n.Sealed) == SealedLen && !bytes.Equal(n.Sealed, row.Sealed) &&
			bytes.Equal(n.Sealed[:1+PublicKeyLen], row.Sealed[:1+PublicKeyLen]):
			replaced = true
			if err := ValidateSealed(n.Sealed); err != nil {
				t.Errorf("tag negative %q: the server would refuse the replayed row (%v); the attack needs one it stores", n.Description, err)
			}
			pkS, err := SuiteP256SHA256AES256.curve.NewPublicKey(ids[row.Sender].PublicKey)
			if err != nil {
				t.Fatalf("tag negative %q: sender key: %v", n.Description, err)
			}
			if _, err := OpenName(team, ids[row.Sender].userUUID, ids[row.Recipient].userUUID, ids[row.Recipient].id.Private, pkS, n.Sealed); !errors.Is(err, ErrOpen) {
				t.Errorf("tag negative %q: the replayed row opens (%v)", n.Description, err)
			}
		case sameMetadata && n.TeamID != row.TeamID && bytes.Equal(n.Sealed, row.Sealed):
			carried = true
		}
	}
	if !replaced || !carried {
		t.Errorf("tag negatives: a replaced ciphertext %v, a row copied into another team %v; want both", replaced, carried)
	}
	if len(file.TagNegatives) < 6 || len(file.EnvelopeNegatives) < 2 {
		t.Errorf("%d tag and %d envelope negatives, want at least 6 and 2", len(file.TagNegatives), len(file.EnvelopeNegatives))
	}
}

// ---------------------------------------------------------------------------------------------
// team-emails-v1.json: the email kind (design §16.2)
// ---------------------------------------------------------------------------------------------

type teSeal struct {
	Description         string   `json:"description"`
	Email               string   `json:"email"`
	EmailUTF8           hexBytes `json:"email_utf8"`
	Sender              string   `json:"sender"`
	Recipient           string   `json:"recipient"`
	TeamID              string   `json:"team_id"`
	SenderID            string   `json:"sender_id"`
	RecipientID         string   `json:"recipient_id"`
	SenderKeyID         hexBytes `json:"sender_key_id"`
	RecipientKeyID      hexBytes `json:"recipient_key_id"`
	EphemeralPrivateKey hexBytes `json:"ephemeral_private_key"`
	Info                hexBytes `json:"info"`
	AAD                 hexBytes `json:"aad"`
	Plaintext           hexBytes `json:"plaintext"`
	SharedSecret        hexBytes `json:"shared_secret"`
	Key                 hexBytes `json:"key"`
	BaseNonce           hexBytes `json:"base_nonce"`
	Enc                 hexBytes `json:"enc"`
	Sealed              hexBytes `json:"sealed"`
	SealedHash          hexBytes `json:"sealed_hash"`
	EmailTag            hexBytes `json:"email_tag"`
}

// teOpening is what every negative that is opened names: the opener, the row and its claimed bindings.
type teOpening struct {
	Description     string   `json:"description"`
	Outcome         string   `json:"outcome"`
	Opener          string   `json:"opener"`
	TeamID          string   `json:"team_id"`
	SenderID        string   `json:"sender_id"`
	RecipientID     string   `json:"recipient_id"`
	SenderPublicKey hexBytes `json:"sender_public_key"`
	Sealed          hexBytes `json:"sealed"`
}

type teVectorFile struct {
	Description string `json:"description"`
	Suite       struct {
		KEMID  uint16 `json:"kem_id"`
		KDFID  uint16 `json:"kdf_id"`
		AEADID uint16 `json:"aead_id"`
	} `json:"suite"`
	WireVersion      int          `json:"wire_version"`
	PaddedSize       int          `json:"padded_size"`
	SealedSize       int          `json:"sealed_size"`
	MaxEmailBytes    int          `json:"max_email_bytes"`
	InfoLabel        string       `json:"info_label"`
	TagLabel         string       `json:"tag_label"`
	NamesInfoLabel   string       `json:"names_info_label"`
	IdentityContext  string       `json:"identity_context"`
	Identities       []tnIdentity `json:"identities"`
	Seals            []teSeal     `json:"seals"`
	OpenNegatives    []teOpening  `json:"open_negatives"`
	AddressNegatives []struct {
		teOpening
		Email     string   `json:"email"`
		EmailUTF8 hexBytes `json:"email_utf8"`
		Plaintext hexBytes `json:"plaintext"`
	} `json:"address_negatives"`
	CrossKindNegatives []struct {
		teOpening
		SealedAs string `json:"sealed_as"`
		OpenAs   string `json:"open_as"`
		Value    string `json:"value"`
	} `json:"cross_kind_negatives"`
	TagNegatives []struct {
		Description    string   `json:"description"`
		Outcome        string   `json:"outcome"`
		Row            int      `json:"row"`
		Email          string   `json:"email"`
		TagSecret      hexBytes `json:"tag_secret"`
		TeamID         string   `json:"team_id"`
		RecipientKeyID hexBytes `json:"recipient_key_id"`
		Sealed         hexBytes `json:"sealed"`
		SealedHash     hexBytes `json:"sealed_hash"`
	} `json:"tag_negatives"`
	EnvelopeNegatives []struct {
		Description string   `json:"description"`
		Outcome     string   `json:"outcome"`
		EnvelopeOf  string   `json:"envelope_of"`
		Context     string   `json:"context"`
		VMK         hexBytes `json:"vmk"`
	} `json:"envelope_negatives"`
}

func readTeamEmailsVectors(t *testing.T) (teVectorFile, map[string]openedIdentity) {
	t.Helper()
	var file teVectorFile
	readVectors(t, teamEmailsV1File, &file)
	ids := map[string]openedIdentity{}
	for _, v := range file.Identities {
		pt, err := OpenEnvelope(v.VMK, v.EnvelopeContext, v.SealedPrivateKey)
		if err != nil {
			t.Fatalf("identity %s: the envelope does not open under its VMK: %v", v.Label, err)
		}
		id, err := ParseIdentity(pt)
		if err != nil {
			t.Fatalf("identity %s: %v", v.Label, err)
		}
		u, err := uuid.Parse(v.UserID)
		if err != nil {
			t.Fatalf("identity %s: user id: %v", v.Label, err)
		}
		ids[v.Label] = openedIdentity{tnIdentity: v, id: id, userUUID: u}
	}
	return file, ids
}

// open opens a negative's row as the kind given ("email" or "name") with its opener and claimed bindings.
func (o teOpening) open(t *testing.T, ids map[string]openedIdentity, kind string) (string, error) {
	t.Helper()
	opener, ok := ids[o.Opener]
	if !ok {
		t.Fatalf("%q: no identity %q", o.Description, o.Opener)
	}
	pkS, err := SuiteP256SHA256AES256.curve.NewPublicKey(o.SenderPublicKey)
	if err != nil {
		t.Fatalf("%q: sender key: %v", o.Description, err)
	}
	team, sender, recipient := uuid.MustParse(o.TeamID), uuid.MustParse(o.SenderID), uuid.MustParse(o.RecipientID)
	switch kind {
	case "email":
		return OpenEmail(team, sender, recipient, opener.id.Private, pkS, o.Sealed)
	case "name":
		return OpenName(team, sender, recipient, opener.id.Private, pkS, o.Sealed)
	}
	t.Fatalf("%q: unknown kind %q", o.Description, kind)
	return "", nil
}

// TestTeamEmailsV1Identities: as TestTeamNamesV1Identities, for the email file's own people (one key per
// person serves both kinds, so their envelopes are identity envelopes like any other).
func TestTeamEmailsV1Identities(t *testing.T) {
	file, ids := readTeamEmailsVectors(t)
	if len(ids) != len(file.Identities) || len(ids) < 3 {
		t.Fatalf("%d identities (labels must be distinct), want at least 3", len(file.Identities))
	}
	for _, v := range file.Identities {
		o := ids[v.Label]
		if v.EnvelopeContext != IdentityContext || len(v.SealedPrivateKey) != SealedPrivateKeyLen {
			t.Errorf("%s: context %q, envelope %d bytes; want %q and %d", v.Label, v.EnvelopeContext, len(v.SealedPrivateKey), IdentityContext, SealedPrivateKeyLen)
		}
		if err := ValidateSealedPrivateKey(v.SealedPrivateKey); err != nil {
			t.Errorf("%s: the server would refuse the envelope: %v", v.Label, err)
		}
		if err := ValidatePublicKey(v.PublicKey); err != nil {
			t.Errorf("%s: the server would refuse the public key: %v", v.Label, err)
		}
		want, err := IdentityPlaintext(v.PrivateKey, v.PublicKey, v.TagSecret)
		if err != nil {
			t.Fatalf("%s: %v", v.Label, err)
		}
		if pt, _ := OpenEnvelope(v.VMK, v.EnvelopeContext, v.SealedPrivateKey); !bytes.Equal(pt, want) || !bytes.Equal(pt, v.EnvelopePlaintext) {
			t.Errorf("%s: envelope plaintext %x, want %x", v.Label, pt, v.EnvelopePlaintext)
		}
		if !bytes.Equal(o.id.Private.Bytes(), v.PrivateKey) || !bytes.Equal(o.id.Public, v.PublicKey) || !bytes.Equal(o.id.TagSecret, v.TagSecret) {
			t.Errorf("%s: the opened identity is not the vector's d, pub and tag secret", v.Label)
		}
		if !bytes.Equal(KeyID(v.PublicKey), v.KeyID) {
			t.Errorf("%s: key id %x, want SHA-256(pub) %x", v.Label, v.KeyID, KeyID(v.PublicKey))
		}
		resealed, err := sealEnvelope(v.VMK, v.EnvelopeContext, v.EnvelopePlaintext, v.EnvelopeDEK, v.EnvelopeNonceWrap, v.EnvelopeNonceContent)
		if err != nil || !bytes.Equal(resealed, v.SealedPrivateKey) {
			t.Errorf("%s: re-sealed envelope %x (%v), want %x", v.Label, resealed, err, v.SealedPrivateKey)
		}
	}
	for _, n := range file.EnvelopeNegatives {
		if n.Outcome != "open_fails" {
			t.Fatalf("envelope negative %q: unknown outcome %q", n.Description, n.Outcome)
		}
		o, ok := ids[n.EnvelopeOf]
		if !ok {
			t.Fatalf("envelope negative %q names no identity %q", n.Description, n.EnvelopeOf)
		}
		if pt, err := OpenEnvelope(n.VMK, n.Context, o.SealedPrivateKey); !errors.Is(err, ErrEnvelope) {
			t.Errorf("envelope negative %q: opened (%x, %v), want ErrEnvelope", n.Description, pt, err)
		}
	}
	if len(file.EnvelopeNegatives) < 2 {
		t.Errorf("%d envelope negatives, want at least 2", len(file.EnvelopeNegatives))
	}
}

// TestTeamEmailsV1Seals: every address row of the full construction, re-derived and re-sealed from the
// vector's inputs (its ephemeral key through the test-only seam) and compared byte for byte, then opened to
// the address exactly, then its email tag recomputed over the team, the recipient key id and the SHA-256 of
// the whole row.
func TestTeamEmailsV1Seals(t *testing.T) {
	file, ids := readTeamEmailsVectors(t)
	s := SuiteP256SHA256AES256
	if file.Suite.KEMID != s.KEMID || file.Suite.KDFID != s.KDFID || file.Suite.AEADID != s.AEADID {
		t.Errorf("vector suite %+v, want the production suite %#04x/%#04x/%#04x", file.Suite, s.KEMID, s.KDFID, s.AEADID)
	}
	if file.WireVersion != int(Version) || file.PaddedSize != PaddedNameLen || file.SealedSize != SealedLen || file.MaxEmailBytes != MaxEmailBytes {
		t.Errorf("vector sizes version %d padded %d sealed %d max %d, want %d %d %d %d", file.WireVersion, file.PaddedSize,
			file.SealedSize, file.MaxEmailBytes, Version, PaddedNameLen, SealedLen, MaxEmailBytes)
	}
	if file.InfoLabel != emailInfoLabel || file.TagLabel != emailTagLabel || file.NamesInfoLabel != infoLabel || file.IdentityContext != IdentityContext {
		t.Errorf("vector labels %q %q %q %q, want %q %q %q %q", file.InfoLabel, file.TagLabel, file.NamesInfoLabel, file.IdentityContext,
			emailInfoLabel, emailTagLabel, infoLabel, IdentityContext)
	}
	if len(file.Seals) != wantEmailSealsInVectors {
		t.Fatalf("%d seals, want %d", len(file.Seals), wantEmailSealsInVectors)
	}
	teams, pairs, longest := map[string]bool{}, map[string]bool{}, 0
	for i, v := range file.Seals {
		t.Run(fmt.Sprintf("%d %s", i, v.Description), func(t *testing.T) {
			sender, okS := ids[v.Sender]
			recipient, okR := ids[v.Recipient]
			if !okS || !okR || sender.UserID != v.SenderID || recipient.UserID != v.RecipientID {
				t.Fatalf("sender %q and recipient %q must be identities with the row's ids", v.Sender, v.Recipient)
			}
			team := uuid.MustParse(v.TeamID)
			if !bytes.Equal(v.EmailUTF8, []byte(v.Email)) {
				t.Errorf("email_utf8 %x is not the address's UTF-8 %x", v.EmailUTF8, []byte(v.Email))
			}
			if !CheckEmail(v.Email) {
				t.Errorf("the check refuses the vector's address")
			}
			pt, err := PadEmail(v.Email)
			if err != nil || !bytes.Equal(pt, v.Plaintext) {
				t.Errorf("padded plaintext %x (%v), want %x", pt, err, v.Plaintext)
			}
			if layout, err := PadName(v.Email); err != nil || !bytes.Equal(layout, v.Plaintext) {
				t.Errorf("the address is not in the name's padded layout (%v)", err)
			}
			if info := EmailInfo(team, sender.userUUID, recipient.userUUID); !bytes.Equal(info, v.Info) || len(info) != 69 {
				t.Errorf("info %x, want %x (69 bytes)", info, v.Info)
			}
			if !bytes.Equal(v.AAD, rowAAD()) {
				t.Errorf("aad %x, want %x", v.AAD, rowAAD())
			}
			if !bytes.Equal(v.SenderKeyID, sender.KeyID) || !bytes.Equal(v.RecipientKeyID, recipient.KeyID) {
				t.Errorf("the row's key ids are not its two people's")
			}

			eph, err := s.curve.NewPrivateKey(v.EphemeralPrivateKey)
			if err != nil {
				t.Fatalf("ephemeral key: %v", err)
			}
			pkR, err := s.curve.NewPublicKey(recipient.PublicKey)
			if err != nil {
				t.Fatalf("recipient key: %v", err)
			}
			shared, enc, err := s.encap(pkR, sender.id.Private, eph)
			if err != nil || !bytes.Equal(shared, v.SharedSecret) || !bytes.Equal(enc, v.Enc) {
				t.Errorf("auth encap = shared %x enc %x (%v), want %x and %x", shared, enc, err, v.SharedSecret, v.Enc)
			}
			ks, err := s.keySchedule(ModeAuth, v.SharedSecret, v.Info)
			if err != nil || !bytes.Equal(ks.key, v.Key) || !bytes.Equal(ks.baseNonce, v.BaseNonce) {
				t.Errorf("key schedule = key %x nonce %x (%v), want %x and %x", ks.key, ks.baseNonce, err, v.Key, v.BaseNonce)
			}

			sealed, err := sealEmail(team, sender.userUUID, recipient.userUUID, pkR, sender.id.Private, eph, v.Email)
			if err != nil || !bytes.Equal(sealed, v.Sealed) {
				t.Errorf("re-sealed row differs from the vector (%v):\n got  %x\n want %x", err, sealed, v.Sealed)
			}
			if err := ValidateSealed(v.Sealed); err != nil {
				t.Errorf("the server would refuse the row: %v", err)
			}
			if len(v.Sealed) < 1+PublicKeyLen || !bytes.Equal(v.Sealed[1:1+PublicKeyLen], v.Enc) {
				t.Errorf("the row's bytes 1-65 are not its enc")
			}
			if !bytes.Equal(SealedHash(v.Sealed), v.SealedHash) {
				t.Errorf("sealed_hash %x, want SHA-256 of the row %x", v.SealedHash, SealedHash(v.Sealed))
			}
			pkS, err := s.curve.NewPublicKey(sender.PublicKey)
			if err != nil {
				t.Fatalf("sender key: %v", err)
			}
			email, err := OpenEmail(team, sender.userUUID, recipient.userUUID, recipient.id.Private, pkS, v.Sealed)
			if err != nil || email != v.Email {
				t.Errorf("open = %q (%v), want %q", email, err, v.Email)
			}
			tag, err := EmailTag(sender.TagSecret, v.Email, team, v.RecipientKeyID, v.SealedHash)
			if err != nil || !bytes.Equal(tag, v.EmailTag) {
				t.Errorf("email tag %x (%v), want %x", tag, err, v.EmailTag)
			}
			if nameTag, _ := NameTag(sender.TagSecret, v.Email, team, v.RecipientKeyID, v.SealedHash); bytes.Equal(nameTag, v.EmailTag) {
				t.Errorf("the name tag over the same inputs equals the email tag: the labels do not separate the kinds")
			}
			teams[v.TeamID] = true
			pairs[v.Sender+">"+v.Recipient] = true
			longest = max(longest, len(v.EmailUTF8))
		})
	}
	if len(teams) < 2 || len(pairs) < 6 || longest != MaxEmailBytes {
		t.Errorf("the seals cover %d teams, %d ordered pairs and a longest address of %d bytes; want 2, 6 and %d",
			len(teams), len(pairs), longest, MaxEmailBytes)
	}
}

// TestTeamEmailsV1Negatives: each binding, each refusal before any cryptography, each malformed plaintext,
// each address the check refuses (sealed well, so only the check can refuse it, and refused by the sealer
// too), a row of each kind opened as the other, and each tag binding; every case must fail in its own way.
func TestTeamEmailsV1Negatives(t *testing.T) {
	file, ids := readTeamEmailsVectors(t)
	want := map[string]error{
		"open_fails":      ErrOpen,
		"refused_version": ErrSealedVersion,
		"refused_length":  ErrSealedLength,
		"no_email":        ErrEmailPlaintext,
	}
	seen := map[string]int{}
	for _, n := range file.OpenNegatives {
		wantErr, ok := want[n.Outcome]
		if !ok {
			t.Fatalf("open negative %q: unknown outcome %q", n.Description, n.Outcome)
		}
		seen[n.Outcome]++
		if email, err := n.open(t, ids, "email"); !errors.Is(err, wantErr) {
			t.Errorf("open negative %q: got (%q, %v), want %v", n.Description, email, err, wantErr)
		}
		// What the server refuses before storing: exactly the length and the version cases.
		if refused := ValidateSealed(n.Sealed) != nil; (n.Outcome == "refused_length" || n.Outcome == "refused_version") && !refused {
			t.Errorf("open negative %q: the server would store it", n.Description)
		}
	}
	for outcome := range want {
		if seen[outcome] == 0 {
			t.Errorf("no open negative with outcome %s", outcome)
		}
	}

	for _, n := range file.AddressNegatives {
		if n.Outcome != "no_email" {
			t.Fatalf("address negative %q: outcome %q", n.Description, n.Outcome)
		}
		if !bytes.Equal(n.EmailUTF8, []byte(n.Email)) {
			t.Errorf("address negative %q: email_utf8 is not the address's UTF-8", n.Description)
		}
		if CheckEmail(n.Email) {
			t.Errorf("address negative %q: the check accepts it", n.Description)
		}
		// The row is a well-formed seal of exactly this address in the name's layout: it opens, and only the
		// check refuses what it opens to.
		if layout, err := PadName(n.Email); err != nil || !bytes.Equal(layout, n.Plaintext) {
			t.Errorf("address negative %q: plaintext is not the address in the padded layout (%v)", n.Description, err)
		}
		opener := ids[n.Opener]
		pkS, err := SuiteP256SHA256AES256.curve.NewPublicKey(n.SenderPublicKey)
		if err != nil {
			t.Fatalf("address negative %q: sender key: %v", n.Description, err)
		}
		team, sender, recipient := uuid.MustParse(n.TeamID), uuid.MustParse(n.SenderID), uuid.MustParse(n.RecipientID)
		if pt, err := openRow(EmailInfo(team, sender, recipient), opener.id.Private, pkS, n.Sealed); err != nil || !bytes.Equal(pt, n.Plaintext) {
			t.Errorf("address negative %q: the row does not open to its plaintext (%v)", n.Description, err)
		}
		if email, err := n.open(t, ids, "email"); !errors.Is(err, ErrEmailPlaintext) {
			t.Errorf("address negative %q: open = (%q, %v), want ErrEmailPlaintext", n.Description, email, err)
		}
		// And the sealer refuses it.
		if _, err := PadEmail(n.Email); !errors.Is(err, ErrEmail) {
			t.Errorf("address negative %q: PadEmail = %v, want ErrEmail", n.Description, err)
		}
		if _, err := SealEmail(team, sender, recipient, opener.id.Private.PublicKey(), ids["D"].id.Private, n.Email); !errors.Is(err, ErrEmail) {
			t.Errorf("address negative %q: SealEmail = %v, want ErrEmail", n.Description, err)
		}
	}

	kinds := map[string]bool{}
	for _, n := range file.CrossKindNegatives {
		if n.Outcome != "open_fails" || n.SealedAs == n.OpenAs {
			t.Fatalf("cross-kind negative %q: outcome %q, sealed as %q, opened as %q", n.Description, n.Outcome, n.SealedAs, n.OpenAs)
		}
		kinds[n.SealedAs+">"+n.OpenAs] = true
		// Its own kind opens it to the value, so the failure below is the label's and not a broken row.
		if value, err := n.open(t, ids, n.SealedAs); err != nil || value != n.Value {
			t.Errorf("cross-kind negative %q: as %s = (%q, %v), want %q", n.Description, n.SealedAs, value, err, n.Value)
		}
		if !CheckEmail(n.Value) {
			t.Errorf("cross-kind negative %q: the value is not an address the check accepts", n.Description)
		}
		if value, err := n.open(t, ids, n.OpenAs); !errors.Is(err, ErrOpen) {
			t.Errorf("cross-kind negative %q: as %s = (%q, %v), want ErrOpen", n.Description, n.OpenAs, value, err)
		}
	}
	if !kinds["email>name"] || !kinds["name>email"] {
		t.Errorf("cross-kind negatives cover %v; want both directions", kinds)
	}

	// Review M1's replay, both halves, found by shape rather than by description.
	var replaced, carried bool
	for _, n := range file.TagNegatives {
		if n.Outcome != "mismatch" || n.Row < 0 || n.Row >= len(file.Seals) {
			t.Fatalf("tag negative %q: outcome %q row %d", n.Description, n.Outcome, n.Row)
		}
		if !bytes.Equal(SealedHash(n.Sealed), n.SealedHash) {
			t.Errorf("tag negative %q: sealed_hash is not SHA-256 of its sealed bytes", n.Description)
		}
		team, err := uuid.Parse(n.TeamID)
		if err != nil {
			t.Fatalf("tag negative %q: team id: %v", n.Description, err)
		}
		tag, err := EmailTag(n.TagSecret, n.Email, team, n.RecipientKeyID, n.SealedHash)
		if err != nil {
			t.Fatalf("tag negative %q: %v", n.Description, err)
		}
		row := file.Seals[n.Row]
		if bytes.Equal(tag, row.EmailTag) {
			t.Errorf("tag negative %q: the tag matches row %d's", n.Description, n.Row)
		}
		sameMetadata := bytes.Equal(n.TagSecret, ids[row.Sender].TagSecret) && n.Email == row.Email && bytes.Equal(n.RecipientKeyID, row.RecipientKeyID)
		switch {
		case sameMetadata && n.TeamID == row.TeamID && len(n.Sealed) == SealedLen && !bytes.Equal(n.Sealed, row.Sealed) &&
			bytes.Equal(n.Sealed[:1+PublicKeyLen], row.Sealed[:1+PublicKeyLen]):
			replaced = true
			if err := ValidateSealed(n.Sealed); err != nil {
				t.Errorf("tag negative %q: the server would refuse the replayed row (%v); the attack needs one it stores", n.Description, err)
			}
			pkS, err := SuiteP256SHA256AES256.curve.NewPublicKey(ids[row.Sender].PublicKey)
			if err != nil {
				t.Fatalf("tag negative %q: sender key: %v", n.Description, err)
			}
			if _, err := OpenEmail(team, ids[row.Sender].userUUID, ids[row.Recipient].userUUID, ids[row.Recipient].id.Private, pkS, n.Sealed); !errors.Is(err, ErrOpen) {
				t.Errorf("tag negative %q: the replayed row opens (%v)", n.Description, err)
			}
		case sameMetadata && n.TeamID != row.TeamID && bytes.Equal(n.Sealed, row.Sealed):
			carried = true
		}
	}
	if !replaced || !carried {
		t.Errorf("tag negatives: a replaced ciphertext %v, a row copied into another team %v; want both", replaced, carried)
	}
	if len(file.OpenNegatives) < 17 || len(file.AddressNegatives) < 14 || len(file.TagNegatives) < 6 {
		t.Errorf("%d open, %d address and %d tag negatives, want at least 17, 14 and 6",
			len(file.OpenNegatives), len(file.AddressNegatives), len(file.TagNegatives))
	}
}
