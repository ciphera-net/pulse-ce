//go:build community

package ceauth

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/ceauth/passkeytest"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// The passkey flow end to end, against the real server and database, is TestCommunityBoot's (cmd/server). These
// are the parts with no database.

func TestCommunityOneShotTakesOnce(t *testing.T) {
	o := newOneShot(nil)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	o.now = func() time.Time { return now }
	ctx := context.Background()
	if err := o.put(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := o.take(ctx, "k"); !ok || string(v) != "v" {
		t.Fatalf("take = %q, %v; want v, true", v, ok)
	}
	if _, ok, _ := o.take(ctx, "k"); ok {
		t.Error("a value was taken twice")
	}
	_ = o.put(ctx, "late", []byte("v"), time.Minute)
	now = now.Add(time.Minute)
	if _, ok, _ := o.take(ctx, "late"); ok {
		t.Error("an expired value was taken")
	}
	if first, _ := o.claim(ctx, "spent", time.Minute); !first {
		t.Error("the first claim was refused")
	}
	if again, _ := o.claim(ctx, "spent", time.Minute); again {
		t.Error("a claim was granted twice")
	}
}

func TestCommunityPasskeyName(t *testing.T) {
	if n, err := passkeyName("  "); err != nil || n != "Passkey" {
		t.Errorf("empty = %q, %v; want the default", n, err)
	}
	if n, err := passkeyName(" Work laptop "); err != nil || n != "Work laptop" {
		t.Errorf("trimmed = %q, %v", n, err)
	}
	if _, err := passkeyName(strings.Repeat("é", passkeyNameMax+1)); err == nil {
		t.Error("a name over the limit was accepted")
	}
	if _, err := passkeyName("a\nb"); err == nil {
		t.Error("a name with a line break was accepted")
	}
}

// TestCommunityRelyingPartyRequiresVerification: the server is a relying party of PUBLIC_URL's host and origin only,
// keeps the passkey on the authenticator, and requires user verification. A software passkey made for another
// origin, or one that does not verify the person, is refused at enrolment; the right one is accepted.
//
// MUTATION CHECK: set UserVerification to preferred and the unverified passkey is accepted.
func TestCommunityRelyingPartyRequiresVerification(t *testing.T) {
	rp, err := newRelyingParty("https://analytics.example.com")
	if err != nil || rp == nil {
		t.Fatalf("newRelyingParty = %v, %v", rp, err)
	}
	if none, err := newRelyingParty(""); none != nil || err != nil {
		t.Errorf("no PUBLIC_URL: %v, %v; want nil, nil", none, err)
	}
	u := &waUser{u: &User{ID: "5d3b1a2e-1111-4222-8333-944455556666", Email: "a@example.com"}}
	enrol := func(key *passkeytest.Authenticator) error {
		t.Helper()
		creation, sd, err := rp.BeginRegistration(u)
		if err != nil {
			t.Fatal(err)
		}
		if creation.Response.AuthenticatorSelection.UserVerification != protocol.VerificationRequired ||
			creation.Response.AuthenticatorSelection.ResidentKey != protocol.ResidentKeyRequirementRequired {
			t.Fatalf("selection = %+v", creation.Response.AuthenticatorSelection)
		}
		opts, _ := json.Marshal(creation)
		answer, err := key.Create(opts)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := protocol.ParseCredentialCreationResponseBytes(answer)
		if err != nil {
			t.Fatal(err)
		}
		_, err = rp.CreateCredential(u, *sd, parsed)
		return err
	}
	good, _ := passkeytest.New("https://analytics.example.com")
	if err := enrol(good); err != nil {
		t.Errorf("a verifying passkey on the right origin was refused: %v", err)
	}
	weak, _ := passkeytest.New("https://analytics.example.com")
	weak.NoUserVerification = true
	if err := enrol(weak); err == nil {
		t.Error("a passkey that does not verify the person was accepted")
	}
	elsewhere, _ := passkeytest.New("https://evil.example.net")
	if err := enrol(elsewhere); err == nil {
		t.Error("a passkey made on another origin was accepted")
	}
	var _ webauthn.User = u
}
