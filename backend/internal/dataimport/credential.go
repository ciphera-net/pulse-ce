package dataimport

import (
	"errors"

	"github.com/ciphera/pulse-backend/internal/encryption"
)

// ErrEncryptionKey is returned when ENCRYPTION_KEY is not a usable AES-256 key.
var ErrEncryptionKey = errors.New("ENCRYPTION_KEY must be exactly 32 bytes")

// SealCredential encrypts a source credential (a refresh token, an API key) for
// data_imports.encrypted_credential: AES-256-GCM under ENCRYPTION_KEY, exactly as
// gsc_connections.encrypted_tokens is sealed.
func SealCredential(encryptionKey string, plaintext []byte) ([]byte, error) {
	if len(encryptionKey) != 32 {
		return nil, ErrEncryptionKey
	}
	return encryption.Encrypt(plaintext, []byte(encryptionKey))
}

// openCredential is SealCredential's inverse. Unexported on purpose: the credential is
// decrypted only inside this package — the worker, and the revoker right before a revoke.
func openCredential(encryptionKey string, sealed []byte) ([]byte, error) {
	if len(encryptionKey) != 32 {
		return nil, ErrEncryptionKey
	}
	return encryption.Decrypt(sealed, []byte(encryptionKey))
}
