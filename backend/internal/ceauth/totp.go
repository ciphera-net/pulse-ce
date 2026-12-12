//go:build community

package ceauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238's default, what every authenticator app computes
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// Two-step codes are TOTP (RFC 6238): HMAC-SHA1 over 30-second steps, six digits, the step before and after
// accepted for a clock that drifts. A code is refused a second time: the step it matched is remembered.
const (
	totpPeriod      = 30
	totpDigits      = 6
	totpSkew        = 1
	totpSecretBytes = 20

	recoveryCodeCount = 10
)

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret makes a secret, in the base32 form authenticator apps take.
func newTOTPSecret() (string, error) {
	b := make([]byte, totpSecretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("ceauth: totp secret: %w", err)
	}
	return base32NoPad.EncodeToString(b), nil
}

// TOTPCodeAt is the code an authenticator shows at t for secret (base32). Exported for an operator's tooling and the
// boot test; the server only checks codes (checkTOTP).
func TOTPCodeAt(secret string, t time.Time) (string, error) {
	key, err := base32NoPad.DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil {
		return "", fmt.Errorf("ceauth: totp secret is not base32: %w", err)
	}
	return hotp(key, t.Unix()/totpPeriod), nil
}

// hotp is RFC 4226's code for counter.
func hotp(key []byte, counter int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(counter))
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	mod := uint32(1)
	for i := 0; i < totpDigits; i++ {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", totpDigits, n%mod)
}

// checkTOTP reports whether code is right at now for secret, and the step it matched. A step at or before
// lastStep is refused, so a code seen once cannot be used again.
func checkTOTP(secret, code string, now time.Time, lastStep int64) (int64, bool) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(code) != totpDigits {
		return 0, false
	}
	key, err := base32NoPad.DecodeString(strings.ToUpper(secret))
	if err != nil {
		return 0, false
	}
	current := now.Unix() / totpPeriod
	for d := -totpSkew; d <= totpSkew; d++ {
		step := current + int64(d)
		if step <= lastStep {
			continue
		}
		if hmac.Equal([]byte(hotp(key, step)), []byte(code)) {
			return step, true
		}
	}
	return 0, false
}

// otpauthURI is what the QR code carries for an authenticator app.
func otpauthURI(issuer, account, secret string) string {
	label := url.PathEscape(issuer + ":" + account)
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(totpDigits))
	q.Set("period", fmt.Sprint(totpPeriod))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// qrDataURL draws content as a PNG QR code in a data URL, which the dashboard shows as an image.
func qrDataURL(content string) (string, error) {
	png, err := qrcode.Encode(content, qrcode.Medium, 256)
	if err != nil {
		return "", fmt.Errorf("ceauth: qr code: %w", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png), nil
}

// newRecoveryCodes makes a set of recovery codes ("abcde-fghij": ten base32 letters, 50 bits) and their hashes.
func newRecoveryCodes() (codes []string, hashes [][]byte, err error) {
	for i := 0; i < recoveryCodeCount; i++ {
		b := make([]byte, 7)
		if _, err := rand.Read(b); err != nil {
			return nil, nil, fmt.Errorf("ceauth: recovery code: %w", err)
		}
		s := strings.ToLower(base32NoPad.EncodeToString(b))[:10]
		code := s[:5] + "-" + s[5:]
		codes = append(codes, code)
		hashes = append(hashes, hashRecoveryCode(code))
	}
	return codes, hashes, nil
}

// hashRecoveryCode hashes a recovery code as typed: case, spaces and the dash do not matter.
func hashRecoveryCode(code string) []byte {
	c := strings.ToLower(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(code)))
	sum := sha256.Sum256([]byte(c))
	return sum[:]
}
