package teamnames

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
)

// The HPKE reference (RFC 9180): DHKEM over a NIST curve, HKDF, AES-GCM, single-shot, base and auth
// modes, no PSK. It is parameterised on the three algorithm ids and their sizes so the published
// vectors of two other suites (RFC 9180 A.3: AES-128-GCM; A.6: P-521, SHA-512) run through the same
// code as the production suite. The server never seals or opens a name in production (it holds no
// private key): this exists to check the construction against the standard and against the
// browsers' vectors, and to build realistic rows for the server's own tests.

// Suite is one HPKE cipher suite: a DHKEM, a KDF and an AEAD.
type Suite struct {
	KEMID, KDFID, AEADID uint16

	curve   ecdh.Curve
	kemHash func() hash.Hash // the DHKEM's own KDF
	nSecret int              // Nsecret: the KEM shared secret's length
	kdfHash func() hash.Hash // the HPKE KDF
	nH      int              // Nh: the KDF's output length
	nK      int              // Nk: the AEAD key length
}

// nN is Nn, the AES-GCM nonce length, for every suite here.
const nN = 12

var (
	// SuiteP256SHA256AES128 is RFC 9180 appendix A.3's suite, run only for its vectors.
	SuiteP256SHA256AES128 = Suite{KEMID: 0x0010, KDFID: 0x0001, AEADID: 0x0001,
		curve: ecdh.P256(), kemHash: sha256.New, nSecret: 32, kdfHash: sha256.New, nH: 32, nK: 16}
	// SuiteP256SHA256AES256 is the production suite: DHKEM(P-256, HKDF-SHA256), HKDF-SHA256,
	// AES-256-GCM.
	SuiteP256SHA256AES256 = Suite{KEMID: 0x0010, KDFID: 0x0001, AEADID: 0x0002,
		curve: ecdh.P256(), kemHash: sha256.New, nSecret: 32, kdfHash: sha256.New, nH: 32, nK: 32}
	// SuiteP521SHA512AES256 is RFC 9180 appendix A.6's suite, run only for its vectors: it checks
	// the production AEAD id and key length against a published vector.
	SuiteP521SHA512AES256 = Suite{KEMID: 0x0012, KDFID: 0x0003, AEADID: 0x0002,
		curve: ecdh.P521(), kemHash: sha512.New, nSecret: 64, kdfHash: sha512.New, nH: 64, nK: 32}
)

// The HPKE modes this reference implements.
const (
	ModeBase byte = 0x00
	ModeAuth byte = 0x02
)

// ErrOpen is every failure to open a sealed message: a wrong key, a wrong binding, tampering. One
// error for all of them, so nothing can tell them apart.
var ErrOpen = errors.New("teamnames: the message does not open")

// Curve is the suite's KEM curve.
func (s Suite) Curve() ecdh.Curve { return s.curve }

func (s Suite) kemSuiteID() []byte {
	return binary.BigEndian.AppendUint16([]byte("KEM"), s.KEMID)
}

func (s Suite) hpkeSuiteID() []byte {
	id := []byte("HPKE")
	id = binary.BigEndian.AppendUint16(id, s.KEMID)
	id = binary.BigEndian.AppendUint16(id, s.KDFID)
	return binary.BigEndian.AppendUint16(id, s.AEADID)
}

// labeledExtract is RFC 9180 §4's LabeledExtract. An empty salt is HashLen zero bytes (RFC 5869
// §2.2), which crypto/hkdf applies to a nil salt.
func labeledExtract(h func() hash.Hash, suiteID, salt []byte, label string, ikm []byte) ([]byte, error) {
	labeled := make([]byte, 0, 7+len(suiteID)+len(label)+len(ikm))
	labeled = append(labeled, "HPKE-v1"...)
	labeled = append(labeled, suiteID...)
	labeled = append(labeled, label...)
	labeled = append(labeled, ikm...)
	return hkdf.Extract(h, labeled, salt)
}

// labeledExpand is RFC 9180 §4's LabeledExpand: the two-byte length prefix comes first.
func labeledExpand(h func() hash.Hash, suiteID, prk []byte, label string, info []byte, length int) ([]byte, error) {
	if length > 0xffff {
		return nil, fmt.Errorf("teamnames: expand length %d", length)
	}
	labeled := make([]byte, 0, 2+7+len(suiteID)+len(label)+len(info))
	labeled = binary.BigEndian.AppendUint16(labeled, uint16(length))
	labeled = append(labeled, "HPKE-v1"...)
	labeled = append(labeled, suiteID...)
	labeled = append(labeled, label...)
	labeled = append(labeled, info...)
	return hkdf.Expand(h, prk, string(labeled), length)
}

// extractAndExpand is DHKEM's ExtractAndExpand (RFC 9180 §4.1).
func (s Suite) extractAndExpand(dh, kemContext []byte) ([]byte, error) {
	id := s.kemSuiteID()
	prk, err := labeledExtract(s.kemHash, id, nil, "eae_prk", dh)
	if err != nil {
		return nil, err
	}
	return labeledExpand(s.kemHash, id, prk, "shared_secret", kemContext, s.nSecret)
}

// encap is DHKEM's Encap (skS nil) or AuthEncap, with the ephemeral key given rather than drawn:
// the vectors need it, and SealName draws it.
func (s Suite) encap(pkR *ecdh.PublicKey, skS, skE *ecdh.PrivateKey) (sharedSecret, enc []byte, err error) {
	if pkR.Curve() != s.curve || skE.Curve() != s.curve || (skS != nil && skS.Curve() != s.curve) {
		return nil, nil, errors.New("teamnames: a key is not on the suite's curve")
	}
	dh, err := skE.ECDH(pkR)
	if err != nil {
		return nil, nil, err
	}
	enc = skE.PublicKey().Bytes()
	kemContext := append(append([]byte{}, enc...), pkR.Bytes()...)
	if skS != nil {
		dhS, err := skS.ECDH(pkR)
		if err != nil {
			return nil, nil, err
		}
		dh = append(dh, dhS...)
		kemContext = append(kemContext, skS.PublicKey().Bytes()...)
	}
	sharedSecret, err = s.extractAndExpand(dh, kemContext)
	return sharedSecret, enc, err
}

// decap is DHKEM's Decap (pkS nil) or AuthDecap. enc must be a point on the suite's curve.
func (s Suite) decap(enc []byte, skR *ecdh.PrivateKey, pkS *ecdh.PublicKey) ([]byte, error) {
	if skR.Curve() != s.curve || (pkS != nil && pkS.Curve() != s.curve) {
		return nil, errors.New("teamnames: a key is not on the suite's curve")
	}
	pkE, err := s.curve.NewPublicKey(enc)
	if err != nil {
		return nil, err
	}
	dh, err := skR.ECDH(pkE)
	if err != nil {
		return nil, err
	}
	kemContext := append(append([]byte{}, enc...), skR.PublicKey().Bytes()...)
	if pkS != nil {
		dhS, err := skR.ECDH(pkS)
		if err != nil {
			return nil, err
		}
		dh = append(dh, dhS...)
		kemContext = append(kemContext, pkS.Bytes()...)
	}
	return s.extractAndExpand(dh, kemContext)
}

// schedule is what the key schedule derives: the context it was derived over and the secrets.
type schedule struct {
	context        []byte // key_schedule_context
	secret         []byte
	key            []byte
	baseNonce      []byte
	exporterSecret []byte
}

// keySchedule is RFC 9180 §5.1's KeySchedule with no PSK (psk and psk_id empty), for base and auth.
func (s Suite) keySchedule(mode byte, sharedSecret, info []byte) (schedule, error) {
	if mode != ModeBase && mode != ModeAuth {
		return schedule{}, fmt.Errorf("teamnames: mode %#x is not base or auth", mode)
	}
	id := s.hpkeSuiteID()
	pskIDHash, err := labeledExtract(s.kdfHash, id, nil, "psk_id_hash", nil)
	if err != nil {
		return schedule{}, err
	}
	infoHash, err := labeledExtract(s.kdfHash, id, nil, "info_hash", info)
	if err != nil {
		return schedule{}, err
	}
	ksc := append(append([]byte{mode}, pskIDHash...), infoHash...)
	secret, err := labeledExtract(s.kdfHash, id, sharedSecret, "secret", nil)
	if err != nil {
		return schedule{}, err
	}
	out := schedule{context: ksc, secret: secret}
	if out.key, err = labeledExpand(s.kdfHash, id, secret, "key", ksc, s.nK); err != nil {
		return schedule{}, err
	}
	if out.baseNonce, err = labeledExpand(s.kdfHash, id, secret, "base_nonce", ksc, nN); err != nil {
		return schedule{}, err
	}
	if out.exporterSecret, err = labeledExpand(s.kdfHash, id, secret, "exp", ksc, s.nH); err != nil {
		return schedule{}, err
	}
	return out, nil
}

func (s Suite) aead(key []byte) (cipher.AEAD, error) {
	if len(key) != s.nK {
		return nil, fmt.Errorf("teamnames: AEAD key of %d bytes, the suite takes %d", len(key), s.nK)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealSingleShot is the single-shot Seal at sequence number 0 (base_nonce used as is), in base mode
// (skS nil) or auth mode. The ephemeral key is the caller's: SealName draws a fresh one per message.
func (s Suite) sealSingleShot(pkR *ecdh.PublicKey, skS, skE *ecdh.PrivateKey, info, aad, pt []byte) (enc, ct []byte, err error) {
	shared, enc, err := s.encap(pkR, skS, skE)
	if err != nil {
		return nil, nil, err
	}
	mode := ModeBase
	if skS != nil {
		mode = ModeAuth
	}
	ks, err := s.keySchedule(mode, shared, info)
	if err != nil {
		return nil, nil, err
	}
	a, err := s.aead(ks.key)
	if err != nil {
		return nil, nil, err
	}
	return enc, a.Seal(nil, ks.baseNonce, pt, aad), nil
}

// openSingleShot reverses sealSingleShot. Every failure after the arguments' own shape is ErrOpen.
func (s Suite) openSingleShot(enc []byte, skR *ecdh.PrivateKey, pkS *ecdh.PublicKey, info, aad, ct []byte) ([]byte, error) {
	shared, err := s.decap(enc, skR, pkS)
	if err != nil {
		return nil, ErrOpen
	}
	mode := ModeBase
	if pkS != nil {
		mode = ModeAuth
	}
	ks, err := s.keySchedule(mode, shared, info)
	if err != nil {
		return nil, ErrOpen
	}
	a, err := s.aead(ks.key)
	if err != nil {
		return nil, ErrOpen
	}
	pt, err := a.Open(nil, ks.baseNonce, ct, aad)
	if err != nil {
		return nil, ErrOpen
	}
	return pt, nil
}
