package database

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
)

// IdentityAnchor is the slice of a stored pageview that a later request in the
// same browser tab may inherit its identity from (identity-anchor design,
// 17-09-2026 — see an internal note).
//
// Why this exists: session_id and visitor_id are hashes of the client IP, and the
// IP is not stable inside one browsing session. Measured on production: a laptop
// on dual-stack broadband alternated between two addresses PER CONNECTION (one
// click → two beacons → two "visitors"), and a customer's Mac collected five
// identities in a day across home WiFi, a hotspot, school WiFi and its own IPv6
// temporary-address rotation. No salt period can fix an input that rotates
// underneath it. The anchor lets a tab say "same tab as this pageview", and the
// server copies that pageview's identity instead of re-deriving it from a new
// address.
//
// It carries only what the guards need: the site (never inherit across sites),
// the event kind (only a pageview may anchor), the browser/OS the site stored
// (same client software), and the timestamp (session inherits within the
// site-local day, visitor within the site's identity window). Nothing here is a
// new identifier — session_id and visitor_id already exist on the row.
type IdentityAnchor struct {
	SiteID    string
	SessionID string
	VisitorID *string
	EventName string
	Timestamp time.Time
	Browser   *string
	OS        *string
}

// identityAnchorMaxAge bounds the lookup. The widest identity window a site can
// choose is 30 days (migration 182: -1, 0, 1, 7, 30; 0 = calendar month, ≤ 31
// days), so nothing older than this could be inherited anyway — and the bound
// is what lets Postgres prune the events partitions instead of scanning every
// month for one id.
const identityAnchorMaxAge = 32 * 24 * time.Hour

// IdentityAnchorMintSlack is how far a UUIDv7 anchor's row may sit from the instant embedded in
// its id, in either direction. The id is minted (NewEventID) before the handler stamps the event's
// timestamp, so the row is normally a little LATER than the id; google/uuid keeps v7 ids
// monotonic within a process, so after a backward clock step an id can also run a little AHEAD
// of its row. Measured on production 11-10-2026 over every v7 event since the switch (285,463
// rows, all sites): timestamp − id instant was −58 ms … +590 ms (p50 0, p99 5 ms, p99.99 156 ms).
// Five minutes is ~500× the measured envelope and costs nothing: ClickHouse reads the same one or
// two granules for a ten-minute range of one site as for a one-second range.
//
// A row outside the slack is NOT FOUND on both engines (the window is part of the lookup, applied
// identically). That covers one more case by construction: a client idempotency key that happens
// to be a v7 UUID minted at some other instant (resolveEventID honours any UUID as the id). None
// was found in the same measurement.
const IdentityAnchorMintSlack = 5 * time.Minute

// IdentityAnchorLookup is one anchor read: the request's site, the anchor id, and the timestamp
// range both engines read. Built once by NewIdentityAnchorLookup and handed to whichever engine
// answers, so the two arms cannot disagree about the window.
type IdentityAnchorLookup struct {
	SiteID string
	ID     string
	// From and Until bound events.timestamp: From inclusive, Until exclusive.
	From, Until time.Time
	// MintedAt is the millisecond embedded in a UUIDv7 id, zero for any other version. A v7 anchor
	// is a primary-key range read on ClickHouse (site_id, the id's instant ± IdentityAnchorMintSlack,
	// id); any other id needs the bounded search over the whole 32-day window.
	MintedAt time.Time
}

// V7 reports whether the id carries its own instant.
func (l IdentityAnchorLookup) V7() bool { return !l.MintedAt.IsZero() }

// NewIdentityAnchorLookup returns the lookup for id on siteID as of now, or ok=false when no row
// can match: the id is not a UUID, or it is a v7 whose instant puts every possible row outside the
// 32-day window. A false ok is "not found" without a read on either engine.
//
// 🔑 v4 ids are TRANSITIONAL. Event ids are UUIDv7 since 10-10-2026 20:47 UTC (#1119); every v4
// anchor names an event from before that instant, so none can be inherited after
// 11-11-2026 20:47 UTC (the instant + identityAnchorMaxAge). Delete the v4 branch here and in
// chdash.IdentityAnchorCH after that date — a non-v7 id is then simply not found.
func NewIdentityAnchorLookup(siteID, id string, now time.Time) (IdentityAnchorLookup, bool) {
	u, err := uuid.Parse(id)
	if err != nil {
		return IdentityAnchorLookup{}, false
	}
	floor := now.Add(-identityAnchorMaxAge)
	l := IdentityAnchorLookup{SiteID: siteID, ID: u.String(), From: floor, Until: now.Add(IdentityAnchorMintSlack)}
	if u.Version() == 7 && u.Variant() == uuid.RFC4122 {
		minted := time.UnixMilli(int64(binary.BigEndian.Uint64(u[:8]) >> 16)).UTC()
		l.MintedAt = minted
		l.From, l.Until = minted.Add(-IdentityAnchorMintSlack), minted.Add(IdentityAnchorMintSlack)
		if l.From.Before(floor) {
			l.From = floor
		}
		if !l.From.Before(l.Until) {
			return IdentityAnchorLookup{}, false
		}
	}
	return l, true
}

// CHIdentityAnchorSurface is the read router's surface for the anchor lookup
// (CH_READ_IDENTITY_ANCHOR, Phase 4 step 5: an internal note
// §4.3, §4A.12).
const CHIdentityAnchorSurface = "identity_anchor"

// IdentityAnchorCHArm is GetIdentityAnchor's ClickHouse arm (chdash.Client.IdentityAnchorCHArm),
// installed at boot because this package cannot import chdash.
type IdentityAnchorCHArm func(ctx context.Context, l IdentityAnchorLookup) (*IdentityAnchor, error)

var (
	identityAnchorCHArmMu sync.RWMutex
	identityAnchorCHArm   IdentityAnchorCHArm
)

// SetIdentityAnchorCHArm installs GetIdentityAnchor's ClickHouse arm (cmd/server, at boot). Nil
// leaves the surface's ClickHouse attempts failing with errIdentityAnchorCHUnconfigured, which the
// handler counts as outcome="error" and answers with today's derivation.
func SetIdentityAnchorCHArm(a IdentityAnchorCHArm) {
	identityAnchorCHArmMu.Lock()
	identityAnchorCHArm = a
	identityAnchorCHArmMu.Unlock()
}

func currentIdentityAnchorCHArm() IdentityAnchorCHArm {
	identityAnchorCHArmMu.RLock()
	defer identityAnchorCHArmMu.RUnlock()
	return identityAnchorCHArm
}

var errIdentityAnchorCHUnconfigured = errors.New("identity anchor: no ClickHouse arm installed")

// RequireIdentityAnchorEngine refuses CH_READ_IDENTITY_ANCHOR other than off when the server has
// no ClickHouse dashboard engine (DASHBOARD_ENGINE=postgres opens none). The router would quietly
// read the surface as off — a flag that says "on" and serves Postgres is the kind of setting nobody
// notices is wrong until the Postgres table it depends on is gone (Phase 4 step 7).
func RequireIdentityAnchorEngine(mode config.CHReadMode, haveEngine bool) error {
	if mode != config.CHReadOff && !haveEngine {
		return fmt.Errorf("CH_READ_IDENTITY_ANCHOR=%s needs a ClickHouse dashboard engine (DASHBOARD_ENGINE shadow or clickhouse, with CLICKHOUSE_ADDR)", mode)
	}
	return nil
}

// GetIdentityAnchor returns the anchor slice of the event with this id on this site, or (nil, nil)
// when no such row is inheritable: none within the lookup window (identityAnchorMaxAge, narrowed to
// IdentityAnchorMintSlack around a v7 id's instant), another site's, or marked by a conviction.
//
// Read through the router as surface "identity_anchor" (CH_READ_IDENTITY_ANCHOR): off reads
// Postgres `events`, on reads ClickHouse `pulse.events FINAL` (chdash.IdentityAnchorCH). An "on"
// read that fails is an error, never a Postgres one (PUL-16): the handler counts outcome="error"
// and keeps the request's own derived identity, exactly as a failed Postgres read always has.
//
// 🔴 THE GUARDS ARE THE SAME ON BOTH ENGINES, and TestIdentityAnchorGuardsAgreeOnBothEngines holds
// them to it:
//   - Same site, in the read. The request's site is part of the ClickHouse primary key, so both
//     engines filter on it, and another site's pageview is not found (it used to be found and then
//     refused, outcome refused_site: 0 in the 14 days to 11-10-2026, and the cache path still
//     refuses one that way).
//   - Not convicted: the per-row mark, and ONLY the mark — the anchor is exempt from Phase 3's held
//     set on both engines (#1129's exemption, kept by decision 11-10-2026, design §4A.12). A marked
//     row is refused; an unmarked row of a held session (one that arrived after the session's last
//     marked row) is inheritable, and the request that inherits it joins that held session, which the
//     holds rule hides whole. Refusing it instead would hand a convicted bot's next request a fresh,
//     unheld — visible — identity until Cerberus convicted it again; and once writers stop marking
//     rows (Phase 4 step 7) the inherited session is the only thing keeping it hidden.
//   - The window: 32 days, narrowed around a v7 id's instant (NewIdentityAnchorLookup).
//   - Excluded rows (page rules) stay anchors on both, as before: exclusion hides a page from the
//     analytics, not the visitor's identity.
//
// Kind (a pageview) and profile (stored browser/OS) are compared by the handler on what this
// returns, so both engines return the same columns for the same row.
func (c *Client) GetIdentityAnchor(ctx context.Context, siteID, id string) (*IdentityAnchor, error) {
	l, ok := NewIdentityAnchorLookup(siteID, id, time.Now())
	if !ok {
		return nil, nil
	}
	pgLeaf := func(ctx context.Context) (*IdentityAnchor, error) {
		ctx, cancel := withTimeout(ctx, FastQueryTimeout)
		defer cancel()
		var a IdentityAnchor
		err := c.getDB().QueryRowContext(ctx, `
		-- holds-visibility-exempt: INGEST. The identity anchor refuses a marked row; a held session's later rows inherit nothing new.
		SELECT site_id, session_id, visitor_id, event_name, timestamp, browser, os
		FROM events
		WHERE id = $1 AND site_id = $2 AND timestamp >= $3 AND timestamp < $4
		  AND cerberus_verdict_id IS NULL`,
			l.ID, l.SiteID, l.From, l.Until,
		).Scan(&a.SiteID, &a.SessionID, &a.VisitorID, &a.EventName, &a.Timestamp, &a.Browser, &a.OS)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("get identity anchor: %w", err)
		}
		return &a, nil
	}
	return routeRead(analytics.WithSurface(ctx, CHIdentityAnchorSurface), pgLeaf, func(ctx context.Context) (*IdentityAnchor, error) {
		arm := currentIdentityAnchorCHArm()
		if arm == nil {
			return nil, errIdentityAnchorCHUnconfigured
		}
		return arm(ctx, l)
	})
}
