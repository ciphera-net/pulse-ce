package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"testing"
	"time"
)

// SEC-10 (ruling 30-09-2026): identity periods starting on or after each
// site's own 1 October 2026 hash with the dedicated key; earlier periods keep the
// legacy key, so no period changes key halfway through.

func withIdentityKeys(t *testing.T, legacy, dedicated string) {
	t.Helper()
	prevS, prevI := sessionSecret, identitySecret
	SetSessionSecret(legacy)
	SetIdentitySecret(dedicated)
	t.Cleanup(func() { sessionSecret, identitySecret = prevS, prevI })
}

func TestIdentityKeySwitchesAtTheSitesOwnMidnight(t *testing.T) {
	withIdentityKeys(t, "legacy-master-legacy-master-legacy-0", "dedicated-master-dedicated-master-00")
	for _, tz := range []string{"Europe/Brussels", "America/Los_Angeles", "Pacific/Kiritimati", "UTC"} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatalf("load %s: %v", tz, err)
		}
		before := time.Date(2026, time.September, 30, 23, 59, 59, 0, loc)
		after := time.Date(2026, time.October, 1, 0, 0, 0, 0, loc)
		if got := identityMaster(visitorWindowStartDay(before, 0)); !bytes.Equal(got, []byte(sessionSecret)) {
			t.Errorf("%s: the last second of the site's September must keep the legacy key", tz)
		}
		if got := identityMaster(visitorWindowStartDay(after, 0)); !bytes.Equal(got, []byte(identitySecret)) {
			t.Errorf("%s: the site's 1 October must use the dedicated key", tz)
		}
	}
}

// A custom window that STARTED before the cutover keeps the legacy key to its end,
// or its visitors would be split in the middle of the window.
func TestAWindowStartedBeforeTheCutoverKeepsItsKey(t *testing.T) {
	withIdentityKeys(t, "legacy-master-legacy-master-legacy-0", "dedicated-master-dedicated-master-00")
	// A window size for which 1 October is NOT a window boundary, so the window holding
	// 1 October began in September. Chosen from the cutover day, never hoped for.
	window := 0
	for _, w := range []int{7, 30, 31, 29} {
		if identityCutoverDay%w != 0 {
			window = w
			break
		}
	}
	if window == 0 {
		t.Fatal("no candidate window straddles the cutover")
	}
	oct1 := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	start := visitorWindowStartDay(oct1, window)
	if start >= identityCutoverDay {
		t.Fatalf("window %d holding 1 October should start before it (start %d, cutover %d)", window, start, identityCutoverDay)
	}
	if got := identityMaster(start); !bytes.Equal(got, []byte(sessionSecret)) {
		t.Fatal("a window that began before the cutover switched key mid-window")
	}
	if visitorWindowStartDay(oct1, 0) != identityCutoverDay {
		t.Fatal("the default window's start for a day in October 2026 must be 1 October")
	}
}

func TestNoDedicatedKeyMeansTheLegacyKeyThroughout(t *testing.T) {
	withIdentityKeys(t, "legacy-master-legacy-master-legacy-0", "")
	if got := identityMaster(identityCutoverDay + 100); !bytes.Equal(got, []byte(sessionSecret)) {
		t.Fatal("with IDENTITY_HASH_SECRET unset, nothing may change")
	}
}

// End to end on a site already in October whatever the time now is (UTC+14 has been
// in October since 30-09 10:00Z): both identities come from the dedicated key.
func TestComputeIdentityHashesOctoberWithTheDedicatedKey(t *testing.T) {
	withLegacyIdentity(t)
	withIdentityKeys(t, "legacy-master-legacy-master-legacy-0", "dedicated-master-dedicated-master-00")
	loc, err := time.LoadLocation("Pacific/Kiritimati")
	if err != nil {
		t.Fatalf("load location: %v", err)
	}
	const domain, ip, ua = "example.com", "203.0.113.9", "Mozilla/5.0 (Macintosh)"
	with := func(master string) (string, string) {
		localNow := time.Now().In(loc)
		monthly := monthlySessionSecret([]byte(master), localNow.Format("2006-01"))
		mac := hmac.New(sha256.New, monthly)
		mac.Write([]byte(localNow.Format("2006-01-02")))
		vmac := hmac.New(sha256.New, monthly)
		vmac.Write([]byte("visitor:v1"))
		return identityHash(mac.Sum(nil), domain, ip, ua), identityHash(vmac.Sum(nil), domain, ip, ua)
	}
	gotS, gotV := computeIdentity(context.Background(), "site-1", domain, ip, ua, loc, 0)
	wantS, wantV := with(identitySecret)
	if gotS != wantS || gotV != wantV {
		t.Fatal("October identities must derive from the dedicated key")
	}
	if legS, legV := with(sessionSecret); gotS == legS || gotV == legV {
		t.Fatal("October identities must no longer match the legacy key's")
	}
}

// PUL-37: the identity masters retire once identities hash under random daily keys, so
// the stream-ticket key must not descend from either of them any more. It follows
// HMAC_KEY alone.
func TestRealtimeTicketKeyDescendsFromNeitherIdentityMaster(t *testing.T) {
	withIdentityKeys(t, "legacy-master-legacy-master-legacy-0", "")
	prev := realtimeTicketSecret
	t.Cleanup(func() { realtimeTicketSecret = prev })
	SetRealtimeTicketSecret("hmac-key-hmac-key-hmac-key-hmac-key-0")

	before := realtimeTicketKey()
	SetIdentitySecret("dedicated-master-dedicated-master-00")
	SetSessionSecret("another-legacy-master-another-legacy-0")
	if !bytes.Equal(realtimeTicketKey(), before) {
		t.Fatal("the realtime ticket key moved with an identity master")
	}
	SetRealtimeTicketSecret("another-hmac-key-another-hmac-key-000")
	if bytes.Equal(realtimeTicketKey(), before) {
		t.Fatal("the realtime ticket key must derive from HMAC_KEY")
	}
	// HMAC_KEY also keys HMAC(HMAC_KEY, input) for HashIdentifier, so the ticket key must not
	// be that construction over any string a caller could think to feed it: the labels
	// below included, the old one first.
	for _, label := range []string{"pulse.realtime.ticket.v2", "pulse.realtime.ticket.v1", "pulse/realtime-ticket/v2", "hmac-sha256"} {
		mac := hmac.New(sha256.New, []byte("another-hmac-key-another-hmac-key-000"))
		mac.Write([]byte(label))
		if bytes.Equal(mac.Sum(nil), realtimeTicketKey()) {
			t.Fatalf("the ticket key is HMAC(HMAC_KEY, %q)", label)
		}
	}
}
