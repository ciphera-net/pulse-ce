package api

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/identitykey"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PUL-37 (25-10-2026): from each site's own 27 October 2026, session_id is hashed under the
// site-day's random key and no visitor_id is written. Before it, identities derive from the
// masters. Which regime a request is in depends on the wall clock, so every test that
// asserts one of them pins it: an unpinned assertion of monthly visitor ids would turn red
// at 26-10-2026 10:00 UTC, when the first timezone on Earth reaches the switch.

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

// withDailyKeysFrom moves the switch to day for the length of the test.
func withDailyKeysFrom(t *testing.T, day time.Time) {
	t.Helper()
	prev := dailyKeysFromDay
	dailyKeysFromDay = civilDayNumber(day)
	t.Cleanup(func() { dailyKeysFromDay = prev })
}

// withLegacyIdentity pins the master-derived identities (session and visitor) the estate
// ran until the switch.
func withLegacyIdentity(t *testing.T) {
	t.Helper()
	withDailyKeysFrom(t, time.Date(9999, time.January, 1, 0, 0, 0, 0, time.UTC))
}

// withDailyIdentity pins the daily-key regime.
func withDailyIdentity(t *testing.T) {
	t.Helper()
	withDailyKeysFrom(t, time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC))
}

// The production switch date is part of the contract with the plan and the changelog;
// moving it is a decision, so it fails a test rather than slipping through a refactor.
func TestTheDailyKeySwitchIsSiteLocal27October2026(t *testing.T) {
	if dailyKeysFromDay != civilDayNumber(time.Date(2026, time.October, 27, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("the daily-key switch date moved")
	}
	for _, tz := range []string{"Pacific/Kiritimati", "Australia/Brisbane", "Europe/Brussels", "Atlantic/Reykjavik", "Etc/GMT+12"} {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatalf("load %s: %v", tz, err)
		}
		if dailyKeysActive(time.Date(2026, time.October, 26, 23, 59, 59, 0, loc)) {
			t.Errorf("%s: the last second of the site's 26 October is already on the daily keys", tz)
		}
		if !dailyKeysActive(time.Date(2026, time.October, 27, 0, 0, 0, 0, loc)) {
			t.Errorf("%s: the site's 27 October midnight is not on the daily keys", tz)
		}
	}
}

// Under the daily keys there is one identity, the session, and no visitor id at all,
// whatever window the site has stored.
func TestDailyIdentityWritesNoVisitorWhateverTheWindow(t *testing.T) {
	withDailyIdentity(t)
	ctx := context.Background()
	var first string
	for _, w := range []int{IdentityWindowSessionOnly, 0, 1, 7, 30} {
		sid, vid := computeIdentity(ctx, "site-1", "example.com", "203.0.113.9", "UA", time.UTC, w)
		if vid != "" {
			t.Fatalf("window %d: a visitor id was derived under the daily keys", w)
		}
		if !hex32.MatchString(sid) {
			t.Fatalf("window %d: session id %q is not 32 hex characters", w, sid)
		}
		if first == "" {
			first = sid
		} else if sid != first {
			t.Fatalf("window %d moved the session id", w)
		}
	}
}

// The id is the site-day key's hash of exactly (domain, ip, user agent), and every one of
// them, and the site, takes part.
func TestDailyIdentityIsTheSiteDayKeysHash(t *testing.T) {
	withDailyIdentity(t)
	ctx := context.Background()
	loc, _ := time.LoadLocation("Europe/Brussels")
	// computeIdentity reads the clock itself: bracket it, so a run that straddles the site's
	// midnight compares against the key of whichever day it landed in.
	before := dayKeys().Hash(ctx, "site-1", time.Now().In(loc), "example.com", "203.0.113.9", "UA")
	got, _ := computeIdentity(ctx, "site-1", "example.com", "203.0.113.9", "UA", loc, 0)
	after := dayKeys().Hash(ctx, "site-1", time.Now().In(loc), "example.com", "203.0.113.9", "UA")
	if got != before && got != after {
		t.Fatal("the session id is not the site-day key's hash of domain, ip and user agent")
	}
	for name, in := range map[string][4]string{
		"site":   {"site-2", "example.com", "203.0.113.9", "UA"},
		"domain": {"site-1", "example.org", "203.0.113.9", "UA"},
		"ip":     {"site-1", "example.com", "203.0.113.8", "UA"},
		"ua":     {"site-1", "example.com", "203.0.113.9", "UB"},
	} {
		if s, _ := computeIdentity(ctx, in[0], in[1], in[2], in[3], loc, 0); s == got {
			t.Errorf("%s does not take part in the session id", name)
		}
	}
}

// End to end through the ingest handler: rows carry a session id and a NULL visitor id,
// one person on one day is one session, another address is another.
func TestIngestUnderDailyKeysStoresSessionOnly(t *testing.T) {
	withDailyIdentity(t)
	site := anchorSite()
	h := newAnchorHarness(t, site)
	h.send(addressA, chromeMac, map[string]any{})
	h.send(addressA, chromeMac, map[string]any{})
	h.send(addressB, chromeMac, map[string]any{})
	if len(h.stored) != 3 {
		t.Fatalf("stored %d events, want 3", len(h.stored))
	}
	for i, e := range h.stored {
		if e.VisitorID != nil {
			t.Fatalf("event %d stored visitor id %q under the daily keys", i, *e.VisitorID)
		}
		if !hex32.MatchString(e.SessionID) {
			t.Fatalf("event %d: session id %q", i, e.SessionID)
		}
	}
	if h.stored[0].SessionID != h.stored[1].SessionID {
		t.Error("one visitor on one day became two sessions")
	}
	if h.stored[2].SessionID == h.stored[0].SessionID {
		t.Error("another address shared the session")
	}
}

// The same, on the store production wires (main.go: identitykey.New(rdb, HMAC_KEY), then
// SetIdentityDayKeys): the first request of the site's day mints ONE key in Redis, under a
// name that carries the site, its zone and its local date, sealed (never the 32 bytes in the
// clear), and set to expire five minutes after the site's day ends; nothing is counted
// `local`. The other tests run on the process-local fallback.
func TestIngestUnderDailyKeysMeetsInRedisAsProductionWiresIt(t *testing.T) {
	withDailyIdentity(t)
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	prev := identityDayKeys
	SetIdentityDayKeys(identitykey.New(rdb, []byte("wiring-test-hmac-key-0123456789abcdef")))
	t.Cleanup(func() { identityDayKeys = prev })
	created := testutil.ToFloat64(metrics.IdentityDayKey.WithLabelValues("created"))
	local := testutil.ToFloat64(metrics.IdentityDayKey.WithLabelValues("local"))

	site := anchorSite()
	loc := siteIdentityLocation(site)
	h := newAnchorHarness(t, site)
	before := time.Now().In(loc)
	h.send(addressA, chromeMac, map[string]any{})
	h.send(addressA, chromeMac, map[string]any{})
	h.send(addressB, chromeMac, map[string]any{})
	after := time.Now().In(loc)
	if before.Format("2006-01-02") != after.Format("2006-01-02") {
		t.Skip("the site's day ended mid-test; the assertions below are about one day")
	}
	if len(h.stored) != 3 || h.stored[0].SessionID != h.stored[1].SessionID || h.stored[2].SessionID == h.stored[0].SessionID {
		t.Fatalf("stored %d events; sessions must agree for one address and differ for another", len(h.stored))
	}
	for i, e := range h.stored {
		if e.VisitorID != nil || !hex32.MatchString(e.SessionID) {
			t.Fatalf("event %d: session %q, visitor %v; want 32 hex and none", i, e.SessionID, e.VisitorID)
		}
	}

	want := regexp.MustCompile(`^pulse:idkey:v1:[0-9a-f]{8}:` + regexp.QuoteMeta(site.ID+":"+loc.String()+":"+after.Format("2006-01-02")) + `$`)
	keys := m.Keys()
	if len(keys) != 1 || !want.MatchString(keys[0]) {
		t.Fatalf("Redis holds %v, want one key named like %s", keys, want)
	}
	if raw, _ := m.Get(keys[0]); len(raw) != 128+12+8+identitykey.KeyBytes+16 {
		t.Fatalf("the stored value is %d bytes, want 196 (the fixed 128 bytes a slow log keeps, then nonce, stamp and key, tag)", len(raw))
	}
	y, mo, d := after.Date()
	end := time.Date(y, mo, d+1, 0, 0, 0, 0, loc).Add(identitykey.Margin)
	if ttl := m.TTL(keys[0]); ttl <= 0 || time.Until(end)-ttl > time.Minute || ttl-time.Until(end) > time.Minute {
		t.Fatalf("the key expires in %v, want about %v (the site's day end plus the margin)", ttl, time.Until(end))
	}
	if got := testutil.ToFloat64(metrics.IdentityDayKey.WithLabelValues("created")) - created; got != 1 {
		t.Fatalf("created +%v, want 1: one key per site-day", got)
	}
	if testutil.ToFloat64(metrics.IdentityDayKey.WithLabelValues("local")) != local {
		t.Fatal("a Redis-backed store counted a per-process key")
	}
}

func reloadHarness(t *testing.T, buffered bool) *anchorHarness {
	t.Helper()
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	var buf *eventbuffer.EventBuffer
	if buffered {
		buf = eventbuffer.New(nil, nil) // never started: Enqueue is the persist point
	}
	return newAnchorHarnessFull(t, anchorSite(), identityanchor.New(rdb), buf)
}

// kept is every event the handler persisted, on whichever write path it took.
func (h *anchorHarness) kept() int {
	if h.buffer != nil {
		h.stored = append(h.stored, h.drainBuffered()...)
	}
	return len(h.stored)
}

// The refresh rule the tracker used to apply from sessionStorage, applied by the server:
// a DECLARED reload of a page this visitor loaded under five seconds ago is answered with
// that pageview's id and stores nothing. Anything else is a pageview. Both write paths,
// because each remembers the load beside its own persist point.
func TestADeclaredReloadIsThePageviewItRepeats(t *testing.T) {
	for _, tc := range []struct {
		name     string
		buffered bool
	}{
		{"buffered write path (production)", true},
		{"synchronous write path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := reloadHarness(t, tc.buffered)
			pricing := "https://example.com/pricing"
			first := h.send(addressA, chromeMac, map[string]any{"url": pricing})
			deduped := testutil.ToFloat64(metrics.ReloadGuard.WithLabelValues("deduped"))

			if id := h.send(addressA, chromeMac, map[string]any{"url": pricing, "reload": true}); id != first {
				t.Fatalf("the reload got id %q, want the pageview it repeats (%q)", id, first)
			}
			if n := h.kept(); n != 1 {
				t.Fatalf("kept %d events, want the reload folded into the first", n)
			}
			if testutil.ToFloat64(metrics.ReloadGuard.WithLabelValues("deduped"))-deduped != 1 {
				t.Fatal("the deduplicated reload was not counted")
			}

			// Not declared: an ordinary second view of the page (another tab, an older tracker).
			h.send(addressA, chromeMac, map[string]any{"url": pricing})
			// Declared, but of another page, or by another visitor.
			h.send(addressA, chromeMac, map[string]any{"url": "https://example.com/about", "reload": true})
			h.send(addressB, chromeMac, map[string]any{"url": pricing, "reload": true})
			if n := h.kept(); n != 4 {
				t.Fatalf("kept %d events, want 4: only the declared reload of the same page by the same visitor folds", n)
			}
		})
	}
}

// A custom event is never a reload, whatever it declares.
func TestACustomEventIsNeverFoldedAsAReload(t *testing.T) {
	h := reloadHarness(t, false)
	h.send(addressA, chromeMac, map[string]any{})
	h.send(addressA, chromeMac, map[string]any{"name": "signup", "reload": true})
	if len(h.stored) != 2 {
		t.Fatalf("stored %d events, want 2", len(h.stored))
	}
}

// Under the daily keys an anchor still keeps a visit together within the day, but never
// hands over a visitor id: one left from before the switch would otherwise be copied into
// rows that must carry none.
func TestAnAnchorNeverCarriesAVisitorUnderTheDailyKeys(t *testing.T) {
	withDailyIdentity(t)
	site := anchorSite()
	h := newAnchorHarness(t, site)
	anchorID := h.send(addressA, chromeMac, map[string]any{})
	real := h.last()
	monthly := "0123456789abcdef0123456789abcdef"
	h.lookup = func(string) (*database.IdentityAnchor, error) {
		return &database.IdentityAnchor{SiteID: site.ID, SessionID: real.SessionID, VisitorID: &monthly,
			EventName: "pageview", Timestamp: time.Now(), Browser: real.Browser, OS: real.OS}, nil
	}
	h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})
	got := h.last()
	if got.SessionID != real.SessionID {
		t.Error("the anchor no longer keeps a visit together within the day")
	}
	if got.VisitorID != nil {
		t.Fatalf("the anchor carried visitor id %q into a daily-key row", *got.VisitorID)
	}
}

// The split counter: an inherited session that the request's own address would not have
// produced is `changed`, the cost the in-memory anchor of tracker 1.7.0 accepts on full
// page loads; the same address again is `unchanged`.
func TestTheAnchorCountsTheVisitsItKeptTogether(t *testing.T) {
	withDailyIdentity(t)
	h := newAnchorHarness(t, anchorSite())
	changed := testutil.ToFloat64(metrics.IdentityAnchorInheritedIDs.WithLabelValues("changed"))
	unchanged := testutil.ToFloat64(metrics.IdentityAnchorInheritedIDs.WithLabelValues("unchanged"))

	anchorID := h.send(addressA, chromeMac, map[string]any{})
	h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})
	h.send(addressA, chromeMac, map[string]any{"anchor_id": anchorID})

	if testutil.ToFloat64(metrics.IdentityAnchorInheritedIDs.WithLabelValues("changed"))-changed != 1 {
		t.Error("an inheritance across an address change was not counted as changed")
	}
	if testutil.ToFloat64(metrics.IdentityAnchorInheritedIDs.WithLabelValues("unchanged"))-unchanged != 1 {
		t.Error("an inheritance on the same address was not counted as unchanged")
	}
}

// Under the daily keys the site's own calendar still sets the day: two zones whose local
// dates differ at this instant (UTC-12 and UTC+14 always do) hash under different keys.
func TestDailyIdentityFollowsTheSitesOwnDate(t *testing.T) {
	withDailyIdentity(t)
	ctx := context.Background()
	west := time.FixedZone("W", -12*3600)
	east := time.FixedZone("E", +14*3600)
	sWest, _ := computeIdentity(ctx, "site-1", "example.com", "192.168.1.1", "Mozilla/5.0", west, 0)
	sEast, _ := computeIdentity(ctx, "site-1", "example.com", "192.168.1.1", "Mozilla/5.0", east, 0)
	if sWest == sEast {
		t.Error("two site-local dates shared a key")
	}
}
