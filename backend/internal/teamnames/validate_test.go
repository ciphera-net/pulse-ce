package teamnames

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// Every check of the server's validators, each refusing its own case with its own error: removing any one
// check turns exactly the case it guards red (the mutation run of design §8.2).

func validRow(t *testing.T) []byte {
	t.Helper()
	a, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	row, err := SealName(uuid.New(), uuid.New(), uuid.New(), b.PublicKey(), a, "Ada")
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func validPublicKey(t *testing.T) []byte {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k.PublicKey().Bytes()
}

// offCurve is 0x04 || x || y with x = y = 1: the right length and prefix, not a point on P-256.
func offCurve() []byte {
	p := make([]byte, PublicKeyLen)
	p[0], p[32], p[64] = 0x04, 1, 1
	return p
}

func TestValidatePublicKey(t *testing.T) {
	good := validPublicKey(t)
	compressed := append([]byte{0x02 | good[64]&1}, good[1:33]...)
	wrongPrefix := bytes.Clone(good)
	wrongPrefix[0] = 0x02
	zero := make([]byte, PublicKeyLen)
	zero[0] = 0x04
	beyondP := bytes.Repeat([]byte{0xff}, PublicKeyLen)
	beyondP[0] = 0x04
	for name, c := range map[string]struct {
		key  []byte
		want error
	}{
		"a generated key":                  {good, nil},
		"64 bytes":                         {good[:64], ErrPublicKeyLength},
		"66 bytes":                         {append(bytes.Clone(good), 0), ErrPublicKeyLength},
		"the compressed encoding":          {compressed, ErrPublicKeyLength},
		"65 bytes behind a 0x02 prefix":    {wrongPrefix, ErrPublicKeyFormat},
		"a point not on the curve":         {offCurve(), ErrPublicKeyPoint},
		"zero coordinates":                 {zero, ErrPublicKeyPoint},
		"coordinates past the field prime": {beyondP, ErrPublicKeyPoint},
		"nothing":                          {nil, ErrPublicKeyLength},
	} {
		if err := ValidatePublicKey(c.key); !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestValidateSealedPrivateKey(t *testing.T) {
	good := append([]byte{Version}, make([]byte, SealedPrivateKeyLen-1)...)
	v2 := bytes.Clone(good)
	v2[0] = 0x02
	for name, c := range map[string]struct {
		env  []byte
		want error
	}{
		"219 bytes, version 1": {good, nil},
		"218 bytes":            {good[:218], ErrSealedKeyLength},
		"220 bytes":            {append(bytes.Clone(good), 0), ErrSealedKeyLength},
		"version 2":            {v2, ErrSealedKeyVersion},
	} {
		if err := ValidateSealedPrivateKey(c.env); !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestValidateSealed(t *testing.T) {
	good := validRow(t)
	v2 := bytes.Clone(good)
	v2[0] = 0x02
	badEnc := bytes.Clone(good)
	copy(badEnc[1:1+PublicKeyLen], offCurve())
	for name, c := range map[string]struct {
		row  []byte
		want error
	}{
		"a sealed row":                   {good, nil},
		"593 bytes":                      {good[:593], ErrSealedLength},
		"595 bytes":                      {append(bytes.Clone(good), 0), ErrSealedLength},
		"version 2":                      {v2, ErrSealedVersion},
		"an ephemeral key off the curve": {badEnc, ErrSealedEnc},
		"nothing":                        {nil, ErrSealedLength},
	} {
		if err := ValidateSealed(c.row); !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestValidateKeyIDAndNameTag(t *testing.T) {
	if ValidateKeyID(make([]byte, KeyIDLen)) != nil || !errors.Is(ValidateKeyID(make([]byte, 31)), ErrKeyIDLength) ||
		!errors.Is(ValidateKeyID(make([]byte, 33)), ErrKeyIDLength) {
		t.Error("ValidateKeyID does not hold key ids to 32 bytes")
	}
	if ValidateNameTag(make([]byte, NameTagLen)) != nil || !errors.Is(ValidateNameTag(make([]byte, 15)), ErrNameTagLength) ||
		!errors.Is(ValidateNameTag(make([]byte, 17)), ErrNameTagLength) {
		t.Error("ValidateNameTag does not hold tags to 16 bytes")
	}
}

func TestKeyIDIsSHA256OfThePublicKey(t *testing.T) {
	pub := validPublicKey(t)
	want := sha256.Sum256(pub)
	if id := KeyID(pub); !bytes.Equal(id, want[:]) {
		t.Errorf("KeyID = %x, want %x", id, want)
	}
}
