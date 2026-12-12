package database_test

import (
	"context"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The window both engines read is computed once, here, and handed to whichever answers — so these
// cases are the window's whole contract (Phase 4 step 5, design §4A.12).
func TestNewIdentityAnchorLookupWindow(t *testing.T) {
	now := time.Date(2026, 10, 11, 9, 30, 0, 0, time.UTC)
	floor := now.Add(-32 * 24 * time.Hour)
	site := uuid.New().String()

	t.Run("a v4 id searches the whole 32 days", func(t *testing.T) {
		id := uuid.New().String()
		l, ok := database.NewIdentityAnchorLookup(site, id, now)
		if !ok || l.V7() {
			t.Fatalf("got (%+v, %v), want a v4 lookup", l, ok)
		}
		if !l.From.Equal(floor) || !l.Until.Equal(now.Add(database.IdentityAnchorMintSlack)) {
			t.Fatalf("window [%v, %v), want [%v, %v)", l.From, l.Until, floor, now.Add(database.IdentityAnchorMintSlack))
		}
		if l.SiteID != site || l.ID != id {
			t.Fatalf("lookup names %s/%s, want %s/%s", l.SiteID, l.ID, site, id)
		}
	})

	t.Run("a v7 id reads its own instant, to the millisecond, plus or minus the slack", func(t *testing.T) {
		minted := now.Add(-3 * time.Hour).Add(123456 * time.Microsecond)
		id := v7IDAt(minted)
		l, ok := database.NewIdentityAnchorLookup(site, id, now)
		if !ok || !l.V7() {
			t.Fatalf("got (%+v, %v), want a v7 lookup", l, ok)
		}
		ms := minted.Truncate(time.Millisecond)
		if !l.MintedAt.Equal(ms) {
			t.Fatalf("MintedAt %v, want %v", l.MintedAt, ms)
		}
		if !l.From.Equal(ms.Add(-database.IdentityAnchorMintSlack)) || !l.Until.Equal(ms.Add(database.IdentityAnchorMintSlack)) {
			t.Fatalf("window [%v, %v), want %v ± %v", l.From, l.Until, ms, database.IdentityAnchorMintSlack)
		}
	})

	t.Run("a v7 id near the 32-day floor is clamped to it", func(t *testing.T) {
		minted := floor.Add(time.Minute)
		l, ok := database.NewIdentityAnchorLookup(site, v7IDAt(minted), now)
		if !ok || !l.From.Equal(floor) {
			t.Fatalf("got (%+v, %v), want From clamped to %v", l, ok, floor)
		}
	})

	t.Run("a v7 id older than the floor plus the slack is not looked up", func(t *testing.T) {
		if l, ok := database.NewIdentityAnchorLookup(site, v7IDAt(floor.Add(-database.IdentityAnchorMintSlack-time.Second)), now); ok {
			t.Fatalf("got %+v, want no lookup", l)
		}
	})

	t.Run("a version-7 nibble without the RFC 4122 variant is not a v7", func(t *testing.T) {
		u := uuid.MustParse(v7IDAt(now))
		u[8] = u[8] & 0x3f // NCS variant
		l, ok := database.NewIdentityAnchorLookup(site, u.String(), now)
		if !ok || l.V7() {
			t.Fatalf("got (%+v, %v), want the v4 search", l, ok)
		}
	})

	t.Run("not a UUID", func(t *testing.T) {
		if _, ok := database.NewIdentityAnchorLookup(site, "not-a-uuid", now); ok {
			t.Fatal("got a lookup for a malformed id")
		}
	})

	t.Run("NewEventID's ids are v7 lookups around their minting instant", func(t *testing.T) {
		before := time.Now().Truncate(time.Millisecond)
		id := database.NewEventID()
		l, ok := database.NewIdentityAnchorLookup(site, id, time.Now())
		if !ok || !l.V7() || l.MintedAt.Before(before) || l.MintedAt.After(time.Now()) {
			t.Fatalf("got (%+v, %v) for a fresh event id", l, ok)
		}
	})
}

// v7IDAt mints a UUIDv7 whose embedded instant is at's millisecond.
func v7IDAt(at time.Time) string {
	u := uuid.Must(uuid.NewRandom())
	ms := uint64(at.UnixMilli())
	for i := 0; i < 6; i++ {
		u[i] = byte(ms >> (8 * (5 - i)))
	}
	u[6] = (u[6] & 0x0f) | 0x70
	u[8] = (u[8] & 0x3f) | 0x80
	return u.String()
}

// CH_READ_IDENTITY_ANCHOR is parsed like every other CH_READ_ flag (strict: off, shadow, on or
// unset), and anything but off is refused at boot without a ClickHouse dashboard engine.
func TestIdentityAnchorFlag(t *testing.T) {
	if got := chread.SurfaceEnvVar(database.CHIdentityAnchorSurface); got != "CH_READ_IDENTITY_ANCHOR" {
		t.Fatalf("surface env var %q, want CH_READ_IDENTITY_ANCHOR", got)
	}
	for raw, want := range map[string]config.CHReadMode{"": config.CHReadOff, "off": config.CHReadOff, "shadow": config.CHReadShadow, "on": config.CHReadOn} {
		t.Setenv("CH_READ_IDENTITY_ANCHOR", raw)
		got, err := chread.ResolveSurfaceMode(database.CHIdentityAnchorSurface)
		if err != nil || got != want {
			t.Errorf("CH_READ_IDENTITY_ANCHOR=%q: got (%q, %v), want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"On", "true", "1", "clickhouse"} {
		t.Setenv("CH_READ_IDENTITY_ANCHOR", raw)
		if got, err := chread.ResolveSurfaceMode(database.CHIdentityAnchorSurface); err == nil {
			t.Errorf("CH_READ_IDENTITY_ANCHOR=%q parsed as %q, want an error", raw, got)
		}
	}
	for _, c := range []struct {
		mode    config.CHReadMode
		engine  bool
		refused bool
	}{
		{config.CHReadOff, false, false},
		{config.CHReadOff, true, false},
		{config.CHReadShadow, false, true},
		{config.CHReadOn, false, true},
		{config.CHReadShadow, true, false},
		{config.CHReadOn, true, false},
	} {
		if err := database.RequireIdentityAnchorEngine(c.mode, c.engine); (err != nil) != c.refused {
			t.Errorf("mode %q, engine %v: err %v, want refused=%v", c.mode, c.engine, err, c.refused)
		}
	}
}

// TestIdentityAnchorCHMissBeforeTheWatermarkIsCountedNotVisible is the freshness contract (design
// §4A.12): the ClickHouse arm never waits for pulse-cdc, so an anchor whose row has not been applied
// yet is a MISS — (nil, nil), the handler's not_found and today's derivation, never an error — and
// when the watermark has not reached the instant in the anchor's v7 id the miss is ALSO counted on
// pulse_identity_anchor_not_visible_total. A miss behind a watermark that has passed the instant is a
// real absence and is not counted; a row that is there is found whatever the watermark says.
func TestIdentityAnchorCHMissBeforeTheWatermarkIsCountedNotVisible(t *testing.T) {
	ch := chRawConn(t)
	ctx := context.Background()
	site := uuid.New().String()
	setWatermark := func(at time.Time) {
		t.Helper()
		// * updated_at now64(6), like every fixture's: the newest write wins FINAL, and nothing written
		// * here outranks a later test's watermark.
		if err := precut.StampAt(ctx, ch, 0, at); err != nil {
			t.Fatalf("watermark: %v", err)
		}
	}
	t.Cleanup(func() { _ = precut.StampAhead(ctx, ch, 0) })
	minted := time.Now().Add(-3 * time.Minute)
	present := v7IDAt(minted)
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, os, timestamp, excluded, _version, _deleted)
		VALUES ({id:UUID}, {site:UUID}, 'nv-s', 'nv-v', 'pageview', '/', 'desktop', 'Chrome', 'macOS', {ts:DateTime64(6)}, false, 1, 0)`,
		chdriver.Named("id", present), chdriver.Named("site", site), chdriver.Named("ts", minted.UTC())); err != nil {
		t.Fatalf("seed: %v", err)
	}

	lookup := func(t *testing.T, id string) (*database.IdentityAnchor, float64) {
		t.Helper()
		// * A fresh client per lookup: the watermark memo must not carry one case into the next.
		cc := chClientIn(t, "pulse")
		l, ok := database.NewIdentityAnchorLookup(site, id, time.Now())
		if !ok {
			t.Fatal("no lookup")
		}
		before := testutil.ToFloat64(metrics.IdentityAnchorNotVisible)
		a, err := cc.IdentityAnchorCHArm(30*time.Second)(ctx, l) // equivalence, not latency: a loaded node must not time out
		if err != nil {
			t.Fatalf("lookup: %v — a miss must never be an error", err)
		}
		return a, testutil.ToFloat64(metrics.IdentityAnchorNotVisible) - before
	}

	t.Run("watermark behind the anchor: a miss, counted", func(t *testing.T) {
		setWatermark(minted.Add(-time.Minute))
		a, d := lookup(t, v7IDAt(minted))
		if a != nil || d != 1 {
			t.Fatalf("got (%+v, +%v), want (nil, +1)", a, d)
		}
	})
	t.Run("watermark behind the anchor, row present: found, not counted", func(t *testing.T) {
		setWatermark(minted.Add(-time.Minute))
		a, d := lookup(t, present)
		if a == nil || a.SessionID != "nv-s" || d != 0 {
			t.Fatalf("got (%+v, +%v), want the row and +0", a, d)
		}
	})
	t.Run("watermark past the anchor: a real miss, not counted", func(t *testing.T) {
		setWatermark(time.Now())
		a, d := lookup(t, v7IDAt(minted))
		if a != nil || d != 0 {
			t.Fatalf("got (%+v, +%v), want (nil, +0)", a, d)
		}
	})
	t.Run("a v4 miss carries no instant: never counted", func(t *testing.T) {
		setWatermark(minted.Add(-time.Hour))
		a, d := lookup(t, uuid.New().String())
		if a != nil || d != 0 {
			t.Fatalf("got (%+v, +%v), want (nil, +0)", a, d)
		}
	})
}
