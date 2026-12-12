package teamnames

import (
	"crypto/ecdh"
	"errors"
)

// What the server checks before it stores anything (design §6.5). It can check shapes, never content:
// a body of the right length, version byte and point could still be random bytes, and the server does
// not pretend otherwise. Each check has its own error, so a test can tell which one refused a value.

var (
	ErrPublicKeyLength  = errors.New("teamnames: a public key is 65 bytes")
	ErrPublicKeyFormat  = errors.New("teamnames: a public key is an uncompressed point (0x04)")
	ErrPublicKeyPoint   = errors.New("teamnames: the public key is not a point on P-256")
	ErrSealedKeyLength  = errors.New("teamnames: a sealed private key is 219 bytes")
	ErrSealedKeyVersion = errors.New("teamnames: unknown sealed private key version")
	ErrSealedLength     = errors.New("teamnames: a sealed name is 594 bytes")
	ErrSealedVersion    = errors.New("teamnames: unknown sealed name version")
	ErrSealedEnc        = errors.New("teamnames: the sealed name's ephemeral key is not a point on P-256")
	ErrKeyIDLength      = errors.New("teamnames: a key id is 32 bytes")
	ErrNameTagLength    = errors.New("teamnames: a name tag is 16 bytes")
)

// p256 is the curve every public key and ephemeral key must lie on.
var p256 = ecdh.P256()

// ValidatePublicKey accepts a published public key: 65 bytes, uncompressed, and a point on P-256 that
// crypto/ecdh accepts (the uncompressed encoding cannot express the point at infinity, and P-256 has
// cofactor one, so there is no small subgroup to land in).
func ValidatePublicKey(b []byte) error {
	if len(b) != PublicKeyLen {
		return ErrPublicKeyLength
	}
	if b[0] != 0x04 {
		return ErrPublicKeyFormat
	}
	if _, err := p256.NewPublicKey(b); err != nil {
		return ErrPublicKeyPoint
	}
	return nil
}

// ValidateSealedPrivateKey accepts an identity envelope by its shape only: exactly 219 bytes, version 1.
// Only the person's vault key opens it, so the server can check nothing more.
func ValidateSealedPrivateKey(b []byte) error {
	if len(b) != SealedPrivateKeyLen {
		return ErrSealedKeyLength
	}
	if b[0] != Version {
		return ErrSealedKeyVersion
	}
	return nil
}

// ValidateSealed accepts a sealed name: exactly 594 bytes (which is what enforces the padding: an
// unpadded row cannot be stored), version 1, and an ephemeral key that is a point on P-256.
func ValidateSealed(b []byte) error {
	if len(b) != SealedLen {
		return ErrSealedLength
	}
	if b[0] != Version {
		return ErrSealedVersion
	}
	if _, err := p256.NewPublicKey(b[1 : 1+PublicKeyLen]); err != nil {
		return ErrSealedEnc
	}
	return nil
}

// ValidateKeyID accepts a key id by its length; whether it is the CURRENT key is the database's question.
func ValidateKeyID(b []byte) error {
	if len(b) != KeyIDLen {
		return ErrKeyIDLength
	}
	return nil
}

// ValidateNameTag accepts any 16 bytes: the server has no opinion on a tag.
func ValidateNameTag(b []byte) error {
	if len(b) != NameTagLen {
		return ErrNameTagLength
	}
	return nil
}
