// Package analytics holds the context-tagging primitives the ClickHouse read router (PULSE-236
// Track F1, plan doc an internal note §2 F1) shares
// across every layer that needs them. It is deliberately the ROOT of internal/analytics — it
// imports nothing beyond the standard library and is imported by internal/database (the lowest
// layer that needs to read a surface tag) and by internal/analytics/chread and internal/api
// (which need to WRITE one). internal/analytics/chdash and internal/analytics/chfilter are
// siblings, not ancestors of this file, and this file imports neither of them: chdash already
// imports internal/database for its statement/row-mapping types (its own header comment), so a
// dependency the other way — internal/database importing chdash or chread — would cycle. Every
// type here is a plain context.Context tag with zero knowledge of chdash, chfilter or
// internal/database, which is what lets internal/database's leaf-side dispatch helper
// (routeRead, internal/database/chread_dispatch.go, "beside resolveRollupDispatch") read a
// surface tag without ever importing the ClickHouse client itself.
package analytics

import (
	"context"
	"errors"
	"sync"
	"time"
)

// surfaceCtxKey/fallbackCtxKey/rangeEndCtxKey/shadowReadCtxKey/shadowSkewMetaCtxKey follow this
// codebase's established ctx-tag convention (internal/database/replica.go's replicaCtxKey: an
// empty struct type, a With* setter, a lower-case getter) rather than a shared key type or a
// string key, so a stray context.WithValue(ctx, "surface", ...) elsewhere in the codebase can
// never collide with any of these.
type surfaceCtxKey struct{}
type readSnapshotCtxKey struct{}
type fallbackCtxKey struct{}
type rangeEndCtxKey struct{}
type shadowReadCtxKey struct{}
type shadowSkewMetaCtxKey struct{}
type ineligibleCtxKey struct{}

// WithReadSnapshot returns ctx carrying t as the instant a ClickHouse read must reflect: every
// arm waits for the CDC watermark to reach it before reading (PULSE-308's one snapshot per request,
// internal/database/read_snapshot.go). It lives here, not in internal/database, so a package that
// internal/database imports — internal/cerberus, whose detector ticks take ONE instant per pass and
// read many sessions under it — can set it too. A zero t is ignored, so "no snapshot" can never be
// installed as a snapshot from the distant past (which would let every watermark wait succeed at
// once).
func WithReadSnapshot(ctx context.Context, t time.Time) context.Context {
	if t.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, readSnapshotCtxKey{}, t)
}

// ReadSnapshotFrom reads the instant WithReadSnapshot set, if any.
func ReadSnapshotFrom(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	t, ok := ctx.Value(readSnapshotCtxKey{}).(time.Time)
	if !ok || t.IsZero() {
		return time.Time{}, false
	}
	return t, true
}

// WithSurface tags ctx with the name of the read surface about to be built — e.g. "a4_stats",
// "a6_pages" — the vocabulary the plan's §1.4 inventory table assigns one per row. A handler (or
// a leaf wrapper, once a real surface is migrated) calls this once, before calling into
// internal/database; every database.Client leaf the call reaches shares the SAME tagged ctx
// through its normal call chain, so nothing downstream needs its own copy of the surface name.
//
// A leaf whose ctx carries no surface tag at all (every leaf today, and any future leaf nobody
// has wired yet) is invisible to the router by construction: internal/database's routeRead
// checks SurfaceFrom first and, finding nothing, calls straight through to the Postgres leaf
// with no router logic, no metric and no behaviour change — "a leaf with no surface tag runs
// Postgres exactly as today" (plan §2 F1).
func WithSurface(ctx context.Context, surface string) context.Context {
	return context.WithValue(ctx, surfaceCtxKey{}, surface)
}

// WithIneligible marks ctx as a read the named surface's ClickHouse arm cannot answer for this
// request's SHAPE (an interval, range, filter or imported-history span it does not cover yet), so
// the Postgres leaf is its only implementation — not a fallback, a gap (PUL-16 Phase 2 drives these
// to zero). It is NOT a surface tag: SurfaceFrom stays false, so routeRead never offers the read to
// ClickHouse; it only counts it (pulse_analytics_read_ineligible_total{surface}) before running the
// leaf. An empty surface clears the mark (routeRead does, so a nested leaf is not counted twice).
func WithIneligible(ctx context.Context, surface string) context.Context {
	return context.WithValue(ctx, ineligibleCtxKey{}, surface)
}

// IneligibleFrom reads the mark WithIneligible set, if any ("" reads as no mark).
func IneligibleFrom(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ineligibleCtxKey{}).(string)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// SurfaceFrom reads the surface tag WithSurface set, if any. ok is false for an untagged ctx
// (the common case today) and for a ctx explicitly tagged with the empty string — "" is never a
// valid surface name (every real one is a non-empty, lower_snake_case identifier matching a
// CH_READ_<SURFACE> env var), so treating it as "no tag" rather than "tagged with nothing"
// keeps the router's "untagged ctx is invisible" guarantee from a caller that accidentally
// tagged with a zero value instead of omitting the call.
func SurfaceFrom(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(surfaceCtxKey{}).(string)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// MarkFallback returns a ctx recording that a ClickHouse attempt for this request chain already
// failed once and the caller is now running the Postgres leaf as that attempt's fallback. It is
// the NON-NEGOTIABLE "never a second ClickHouse attempt inside a fallback" marker: scoped to the
// whole ctx chain, not to one surface, deliberately — within one fallback's own Postgres
// execution, a NESTED leaf (sharing this same ctx) attempting ClickHouse again would only add
// the cost of an outage already known to be happening to the rest of the same request, with no
// corrective benefit. internal/database's routeRead sets this on the ctx it hands to the
// Postgres leaf whenever it is running that leaf AS a fallback (mode "on", ClickHouse attempted
// and failed) — never for a leaf that was simply never eligible or whose mode is "off"/"shadow",
// which is not a fallback and must not poison a later, independent surface's own first attempt.
func MarkFallback(ctx context.Context) context.Context {
	return context.WithValue(ctx, fallbackCtxKey{}, true)
}

// IsFallback reports whether ctx is already running as a ClickHouse fallback (MarkFallback was
// called somewhere up this same ctx chain). A ctx that was never marked — the default for every
// request — reads false.
func IsFallback(ctx context.Context) bool {
	v, _ := ctx.Value(fallbackCtxKey{}).(bool)
	return v
}

// WithRangeEnd tags ctx with a request's own resolved range end (the caller's EndDate) — set by
// a Track A surface's own *SurfaceCtx helper (chread_stats.go's chStatsSurfaceCtx and its four
// siblings) alongside WithSurface, so routeRead's shadow branch (internal/database/
// chread_dispatch.go) can read back the REAL range end and pass it to ClassifyShadowDiff's own
// rangeEnd parameter instead of a zero time.Time — the "is this range already closed" short
// circuit (ClassifyShadowDiff's own doc comment) otherwise never fires for any Track A surface,
// since routeRead itself is generic over T and has no field of its own named "this call's range".
// A ctx never tagged (every leaf besides the five Track A surfaces, and any ctx built before this
// change) reads back a zero time.Time from RangeEndFrom — ClassifyShadowDiff's own doc comment
// already treats a zero rangeEnd as "no short-circuit", so an untagged ctx behaves exactly as it
// did before this tag existed.
func WithRangeEnd(ctx context.Context, end time.Time) context.Context {
	return context.WithValue(ctx, rangeEndCtxKey{}, end)
}

// RangeEndFrom reads the range-end tag WithRangeEnd set, if any. ok is false for an untagged ctx.
func RangeEndFrom(ctx context.Context) (time.Time, bool) {
	v, ok := ctx.Value(rangeEndCtxKey{}).(time.Time)
	return v, ok
}

// MarkShadowRead returns a ctx recording that the ClickHouse arm about to run on it is a SHADOW
// attempt (routeRead's CHReadShadow branch, via runCHReadShadowCompare's own detached ctx) —
// never a live, on-the-response-path attempt. PULSE-291: internal/api's own gatedBuild
// (dashboard_engine.go's sharedBuildOrDirect) reads this with IsShadowRead to decide which of the
// two live-concurrency-gate admission policies applies — acquireDashboardCHLiveSlot's ordinary
// blocking wait for a live caller, or acquireDashboardCHLiveSlotForShadow's non-blocking,
// yield-to-live admission for a shadow caller — without internal/api needing its own copy of
// "which caller kind is this", and without internal/database (where the ctx is actually marked)
// importing internal/api's gate at all (this package is the shared seam, exactly as it already is
// for WithSurface/MarkFallback — see this file's own header comment on why).
func MarkShadowRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, shadowReadCtxKey{}, true)
}

// IsShadowRead reports whether ctx was marked by MarkShadowRead.
func IsShadowRead(ctx context.Context) bool {
	v, _ := ctx.Value(shadowReadCtxKey{}).(bool)
	return v
}

// ErrShadowLiveBusy is gatedBuild's own sentinel (internal/api/dashboard_engine_range.go's
// acquireDashboardCHLiveSlotForShadow) for "a shadow attempt declined to take, or gave back, a
// live-concurrency-gate slot rather than risk leaving zero free for live traffic" — never a real
// ClickHouse error, never counted as one. Declared here, not in internal/api, so
// internal/database's routeRead (chread_dispatch.go's runCHReadShadowCompare) can recognise it
// via errors.Is without importing internal/api (which itself imports internal/database — the
// same cycle this file's own header comment already explains for WithSurface/MarkFallback).
var ErrShadowLiveBusy = errors.New("chdash: shadow attempt declined the live-concurrency gate to keep a slot free for live traffic")

// ShadowSkewMeta carries the ClickHouse-side snapshot instant and late-row counter a Track A
// router surface's own ClickHouse arm (chStatsArm/chSeriesArm/chListArm/chGoalsArm,
// internal/api/chread_*.go) records as it runs a shared build, read back once that arm returns by
// routeRead's shadow-compare goroutine (runCHReadShadowCompare) to feed database.
// ClassifyShadowDiff's own ShadowSnapshotAt/ShadowLateRowCounter contract.
//
// 🔑 Why this cannot simply be a method on the routed result type itself: routeRead is generic
// over ONE type T shared by both the Postgres leaf and the ClickHouse arm (chread_dispatch.go's
// own header comment) — e.g. *database.Stats for surface "stats" — so a method on that type
// cannot tell "was THIS instance built by Postgres or by ClickHouse" from the type alone; both
// engines return the identical Go type. This struct is the side channel instead: installed fresh
// into the ClickHouse arm's own ctx for exactly one shadow attempt (WithShadowSkewMeta, called
// once per attempt by runCHReadShadowCompare, never shared across requests or reused), filled by
// the arm as it runs (SetCHSkew), and read back by the SAME caller that installed it — a plain
// mutex-guarded struct, not a channel or an atomic, because it may be written and read from
// different goroutines only in the detached-shadow-attempt shape (one write inside the arm's own
// call, one read after it returns), never concurrently with itself.
type ShadowSkewMeta struct {
	mu             sync.Mutex
	chSnapshotAt   time.Time
	lateRowCounter func(ctx context.Context, since time.Time) (int, error)
}

// SetCHSkew records this build's ClickHouse-side snapshot instant and a late-row counter already
// bound to this exact (client, siteID, range, filters) — the arm's own doc comment on why it is
// the one place that binding happens. A nil receiver (ShadowSkewMetaFrom found nothing — every
// call path except the shadow one) is a safe no-op: the live "on" path and the daystate/dashboard
// paths that build through the identical sharedBuildOrDirect seam never install a *ShadowSkewMeta
// on their ctx at all, so every one of their calls into this method must do nothing, never panic.
func (m *ShadowSkewMeta) SetCHSkew(at time.Time, counter func(context.Context, time.Time) (int, error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chSnapshotAt = at
	m.lateRowCounter = counter
}

// CHSkew reads back what SetCHSkew recorded (zero value, nil counter if it was never called —
// e.g. the ClickHouse arm failed before reaching its own sharedBuildOrDirect success path).
func (m *ShadowSkewMeta) CHSkew() (at time.Time, counter func(context.Context, time.Time) (int, error)) {
	if m == nil {
		return time.Time{}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chSnapshotAt, m.lateRowCounter
}

// WithShadowSkewMeta installs a fresh *ShadowSkewMeta into ctx, returning both the new ctx and
// the meta itself (so the installer can also pass the ctx straight to the ClickHouse arm without
// a second lookup). Called once per shadow attempt by runCHReadShadowCompare, on the SAME detached
// ctx it already builds for that attempt — never on a live request's own ctx, and never reused
// across attempts.
func WithShadowSkewMeta(ctx context.Context) (context.Context, *ShadowSkewMeta) {
	m := &ShadowSkewMeta{}
	return context.WithValue(ctx, shadowSkewMetaCtxKey{}, m), m
}

// ShadowSkewMetaFrom reads the *ShadowSkewMeta WithShadowSkewMeta installed, if any. ok is false
// for a ctx that was never tagged (every call path besides the router's own shadow attempts) — a
// Track A ClickHouse arm checks ok before calling SetCHSkew purely to skip building a late-row
// counter closure it would otherwise throw away, though SetCHSkew's own nil-receiver handling
// means skipping that check would still be safe, never a nil-pointer panic.
func ShadowSkewMetaFrom(ctx context.Context) (*ShadowSkewMeta, bool) {
	m, ok := ctx.Value(shadowSkewMetaCtxKey{}).(*ShadowSkewMeta)
	return m, ok
}
