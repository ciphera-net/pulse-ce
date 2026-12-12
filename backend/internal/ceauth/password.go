//go:build community

package ceauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Passwords are hashed with Argon2id (RFC 9106) and stored in PHC form ($argon2id$v=19$m=…,t=…,p=…$salt$hash), so
// the cost can rise later and every older hash still checks: VerifyPassword reads the cost from the hash itself and
// says when it is below today's, and a sign-in then stores a fresh one.
//
// 🔑 THE COST IS BOUNDED BY MEMORY, NOT ONLY TIME. Each hash holds argonMemory; hashSlots lets only a few run at
// once, so a burst of sign-in attempts queues instead of exhausting a small server's memory.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB: 64 MiB
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16

	// MinPasswordLength is the shortest password accepted, counted in characters: the same rule as Cloud's sign-up.
	MinPasswordLength = 12
	// MaxPasswordBytes bounds the input a hash request can hand the server.
	MaxPasswordBytes = 1024
)

var hashSlots = make(chan struct{}, 2)

var (
	// ErrPasswordTooShort and ErrPasswordTooLong are the two ways a new password is refused.
	ErrPasswordTooShort = fmt.Errorf("the password must be at least %d characters", MinPasswordLength)
	ErrPasswordTooLong  = fmt.Errorf("the password must be at most %d bytes", MaxPasswordBytes)
	errBadHash          = errors.New("ceauth: the stored password hash is not an Argon2id hash")
)

// CheckNewPassword applies the rules a new password must meet.
func CheckNewPassword(password string) error {
	if len(password) > MaxPasswordBytes {
		return ErrPasswordTooLong
	}
	if utf8.RuneCountInString(password) < MinPasswordLength {
		return ErrPasswordTooShort
	}
	return nil
}

// HashPassword hashes a password with today's cost.
func HashPassword(ctx context.Context, password string) (string, error) {
	if len(password) > MaxPasswordBytes {
		return "", ErrPasswordTooLong
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("ceauth: salt: %w", err)
	}
	key, err := deriveKey(ctx, password, salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword reports whether password matches encoded, and whether encoded's cost is below today's (the caller
// then stores a fresh hash). The comparison takes the same time however many bytes match.
func VerifyPassword(ctx context.Context, password, encoded string) (ok, needsRehash bool, err error) {
	if len(password) > MaxPasswordBytes {
		return false, false, nil
	}
	p, err := parseHash(encoded)
	if err != nil {
		return false, false, err
	}
	key, err := deriveKey(ctx, password, p.salt, p.time, p.memory, p.threads, uint32(len(p.key)))
	if err != nil {
		return false, false, err
	}
	if subtle.ConstantTimeCompare(key, p.key) != 1 {
		return false, false, nil
	}
	stale := p.time < argonTime || p.memory < argonMemory || p.threads < argonThreads || len(p.key) < argonKeyLen
	return true, stale, nil
}

// dummyHash is checked against when no account has the address given, so a refusal takes as long either way and
// its timing does not say whether the account exists. It is made on first use, not at start.
var (
	dummyOnce sync.Once
	dummyHash string
)

// burnVerify spends a verification's time and memory on dummyHash.
func burnVerify(ctx context.Context, password string) {
	dummyOnce.Do(func() {
		h, err := HashPassword(context.Background(), "not a password anyone has: ceauth's timing equaliser")
		if err != nil {
			panic(err)
		}
		dummyHash = h
	})
	_, _, _ = VerifyPassword(ctx, password, dummyHash)
}

func deriveKey(ctx context.Context, password string, salt []byte, t, m uint32, p uint8, keyLen uint32) ([]byte, error) {
	select {
	case hashSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-hashSlots }()
	return argon2.IDKey([]byte(password), salt, t, m, p, keyLen), nil
}

type phc struct {
	time, memory uint32
	threads      uint8
	salt, key    []byte
}

// parseHash reads a PHC Argon2id string, refusing anything else and any cost no server should be asked to spend
// (a hash put in the database by hand must not be able to take the server down at the next sign-in).
func parseHash(s string) (phc, error) {
	var out phc
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return out, errBadHash
	}
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return out, errBadHash
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return out, errBadHash
		}
		switch k {
		case "m":
			out.memory = uint32(n)
		case "t":
			out.time = uint32(n)
		case "p":
			if n > 255 {
				return out, errBadHash
			}
			out.threads = uint8(n)
		default:
			return out, errBadHash
		}
	}
	if out.time < 1 || out.time > 20 || out.memory < 8*1024 || out.memory > 1024*1024 || out.threads < 1 || out.threads > 16 {
		return out, errBadHash
	}
	var err error
	if out.salt, err = base64.RawStdEncoding.DecodeString(parts[4]); err != nil || len(out.salt) < 8 {
		return out, errBadHash
	}
	if out.key, err = base64.RawStdEncoding.DecodeString(parts[5]); err != nil || len(out.key) < 16 || len(out.key) > 64 {
		return out, errBadHash
	}
	return out, nil
}
