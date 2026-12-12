//go:build community

package ceauth

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// RFC 6238 Appendix B's SHA-1 vectors (secret "12345678901234567890"), cut to six digits.
func TestCommunityTOTPMatchesRFC6238(t *testing.T) {
	secret := base32NoPad.EncodeToString([]byte("12345678901234567890"))
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037",
		20000000000: "353130",
	} {
		got, err := TOTPCodeAt(secret, time.Unix(unix, 0))
		if err != nil || got != want {
			t.Errorf("T=%d: %q (%v), want %q", unix, got, err, want)
		}
	}
}

func TestCommunityTOTPCheck(t *testing.T) {
	secret, err := newTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_015, 0)
	code, _ := TOTPCodeAt(secret, now)
	step, ok := checkTOTP(secret, code, now, 0)
	if !ok || step != now.Unix()/totpPeriod {
		t.Fatalf("the current code: step %d ok %v", step, ok)
	}
	// * A clock 30 s behind or ahead is accepted; 90 s is not.
	prev, _ := TOTPCodeAt(secret, now.Add(-30*time.Second))
	if _, ok := checkTOTP(secret, prev, now, 0); !ok {
		t.Fatal("the previous step's code was refused")
	}
	old, _ := TOTPCodeAt(secret, now.Add(-90*time.Second))
	if _, ok := checkTOTP(secret, old, now, 0); ok {
		t.Fatal("a code three steps old was accepted")
	}
	// * A code is good once: its step, or any earlier one, is refused after use.
	if _, ok := checkTOTP(secret, code, now, step); ok {
		t.Fatal("a used code was accepted again")
	}
	if _, ok := checkTOTP(secret, " "+code[:3]+" "+code[3:]+" ", now, 0); !ok {
		t.Fatal("a code typed with spaces was refused")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := checkTOTP(secret, bad, now, 0); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestCommunityRecoveryCodes(t *testing.T) {
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != recoveryCodeCount || len(hashes) != recoveryCodeCount {
		t.Fatalf("%d codes, %d hashes, want %d", len(codes), len(hashes), recoveryCodeCount)
	}
	shape := regexp.MustCompile(`^[a-z2-7]{5}-[a-z2-7]{5}$`)
	seen := map[string]bool{}
	for i, c := range codes {
		if !shape.MatchString(c) {
			t.Errorf("code %q has the wrong shape", c)
		}
		if seen[c] {
			t.Errorf("code %q twice", c)
		}
		seen[c] = true
		// * Typed in capitals, without the dash or with spaces, it is the same code.
		for _, typed := range []string{strings.ToUpper(c), strings.ReplaceAll(c, "-", ""), " " + c[:5] + " " + c[6:] + " "} {
			if string(hashRecoveryCode(typed)) != string(hashes[i]) {
				t.Errorf("%q typed as %q hashes differently", c, typed)
			}
		}
	}
}

func TestCommunityOTPAuthURIAndQR(t *testing.T) {
	uri := otpauthURI("Pulse (analytics.example.com)", "admin@example.com", "JBSWY3DPEHPK3PXP")
	if !strings.HasPrefix(uri, "otpauth://totp/Pulse%20%28analytics.example.com%29:admin@example.com?") ||
		!strings.Contains(uri, "secret=JBSWY3DPEHPK3PXP") || !strings.Contains(uri, "issuer=Pulse+%28analytics.example.com%29") {
		t.Fatalf("uri = %q", uri)
	}
	qr, err := qrDataURL(uri)
	if err != nil || !strings.HasPrefix(qr, "data:image/png;base64,") || len(qr) < 500 {
		t.Fatalf("qr = %.40q… (%v)", qr, err)
	}
}
