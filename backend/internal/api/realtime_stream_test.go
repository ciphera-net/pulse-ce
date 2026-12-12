package api

import (
	"strings"
	"testing"
	"time"
)

// * The ticket is the WebSocket's whole credential, and it travels in a QUERY STRING —
// * because a browser cannot set a header on a handshake. Query strings leak into proxy
// * logs and Referer headers, so the ticket is built to survive being there: short-lived,
// * single-use, site-scoped, and authorising a stream that carries no data. These tests
// * pin the properties that make that acceptable.

func withTicketSecret(t *testing.T) {
	t.Helper()
	prev := realtimeTicketSecret
	SetRealtimeTicketSecret("ticket-test-secret-0123456789")
	t.Cleanup(func() { realtimeTicketSecret = prev })
}

func TestTicketRoundTrips(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	ticket, nonce, err := mintRealtimeTicket("site-abc", now)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	gotSite, gotNonce, ok := parseRealtimeTicket(ticket, now)
	if !ok || gotSite != "site-abc" || gotNonce != nonce {
		t.Fatalf("round trip failed: site=%q nonce=%q ok=%v", gotSite, gotNonce, ok)
	}
}

// * Expiry is what bounds the damage of a ticket that leaked through a log.
func TestTicketExpires(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	ticket, _, _ := mintRealtimeTicket("site-abc", now)
	if _, _, ok := parseRealtimeTicket(ticket, now.Add(realtimeTicketTTL+time.Second)); ok {
		t.Fatal("an expired ticket was accepted")
	}
	// * Still good one second inside the window.
	if _, _, ok := parseRealtimeTicket(ticket, now.Add(realtimeTicketTTL-time.Second)); !ok {
		t.Fatal("a live ticket was rejected")
	}
}

// * 🔴 The site id is INSIDE the signature. Without that, a ticket minted for a site the
// * caller owns would open a stream for any other site — the id would be attacker-chosen
// * data in an otherwise valid token.
func TestTicketSiteIdIsSigned(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	ticket, _, _ := mintRealtimeTicket("site-mine", now)
	parts := strings.Split(ticket, ".")
	if len(parts) != 4 {
		t.Fatalf("unexpected ticket shape: %q", ticket)
	}
	forged := "site-someone-elses." + parts[1] + "." + parts[2] + "." + parts[3]
	if _, _, ok := parseRealtimeTicket(forged, now); ok {
		t.Fatal("a ticket with a swapped site id was accepted")
	}
}

// * The expiry is signed too, or it is just a number the caller can raise.
func TestTicketExpiryIsSigned(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	ticket, _, _ := mintRealtimeTicket("site-abc", now)
	parts := strings.Split(ticket, ".")
	far := now.Add(365 * 24 * time.Hour).Unix()
	forged := parts[0] + "." + itoa64(far) + "." + parts[2] + "." + parts[3]
	if _, _, ok := parseRealtimeTicket(forged, now); ok {
		t.Fatal("a ticket with an extended expiry was accepted")
	}
}

func TestTicketRejectsGarbage(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	for _, bad := range []string{
		"", "a", "a.b", "a.b.c", "a.b.c.d", "...",
		"site.9999999999.nonce.not-a-signature",
	} {
		if _, _, ok := parseRealtimeTicket(bad, now); ok {
			t.Fatalf("accepted malformed ticket %q", bad)
		}
	}
}

// * A ticket minted under one secret must not verify under another — the property that
// * makes the signature worth computing at all.
func TestTicketDoesNotVerifyUnderADifferentSecret(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	ticket, _, _ := mintRealtimeTicket("site-abc", now)

	prev := realtimeTicketSecret
	SetRealtimeTicketSecret("a-completely-different-secret")
	defer func() { realtimeTicketSecret = prev }()

	if _, _, ok := parseRealtimeTicket(ticket, now); ok {
		t.Fatal("ticket verified under a different secret")
	}
}

// * Two tickets minted back to back must differ, or "single use" cannot mean anything.
func TestTicketsAreUnique(t *testing.T) {
	withTicketSecret(t)
	now := time.Now()
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		_, nonce, err := mintRealtimeTicket("site-abc", now)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		if seen[nonce] {
			t.Fatalf("nonce repeated: %s", nonce)
		}
		seen[nonce] = true
	}
}

func itoa64(v int64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if len(b) == 0 {
		b = []byte("0")
	}
	if neg {
		b = append([]byte("-"), b...)
	}
	return string(b)
}
