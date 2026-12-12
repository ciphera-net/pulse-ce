package api

import (
	"context"
	"log/slog"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
)

// ─── Who is on the site right now: one answer for every live surface (14-11-2026) ────────────────
//
// The orb, the live pages list, share links, the public API's /realtime, the MCP get_realtime tool
// and the Analyst all ask the same question. Until 14-11-2026 they read the Redis presence list
// (internal/realtime), which a pageview joins the moment it is stored, while every block of the
// realtime view reads pulse.events through Cerberus's held set. Cerberus judges a pageview about a
// minute after it is stored (the evaluator is queued 60 s out) and convicted a bot a median 229 s
// after its first pageview; the Redis list cannot forget a session once counted, so the orb kept
// showing a convicted bot for up to five minutes after its last pageview, and for as long as it went
// on crawling, over a view that showed nobody. Measured over a week: 15% of the sessions the orb
// counted were convicted afterwards, and on quieter sites the view was empty in up to 11.5% of the
// minutes the orb showed someone (an internal note).
//
// 🔑 So the answer comes from the store that owns visibility: ClickHouse, with the predicates every
// dashboard read composes (chdash.RealtimeVisitorsCH, chdash.RealtimePagesCH). A conviction takes the
// session off the orb at the moment it leaves the view, and there is no second predicate to keep in
// step. The Redis list is only the fallback when ClickHouse cannot answer, and using it is logged:
// it is the old answer, which can still hold a session Cerberus convicted after counting it.
//
// 🔴 RealtimeReader takes the request context and *realtime.Tracker's methods do not, so the raw
// Redis list does not satisfy it: a live surface cannot be wired to it by mistake.

// presenceList is the Redis presence list's read surface, the fallback (*realtime.Tracker).
type presenceList interface {
	GetActiveVisitorsCount(siteID string) (int, error)
	GetActiveVisitorsByPage(siteID string, limit int) ([]realtime.PageVisitors, error)
}

// LivePresence is the RealtimeReader every live surface shares: ClickHouse first, the Redis presence
// list when ClickHouse fails.
type LivePresence struct {
	count    func(ctx context.Context, siteID string) (int, error)
	pages    func(ctx context.Context, siteID string, limit int) ([]realtime.PageVisitors, error)
	fallback presenceList // nil when Redis is not configured
}

// NewLivePresence builds the live reader. tracker may be nil (no Redis): the reader then answers from
// ClickHouse alone, and a ClickHouse failure is the caller's error.
func NewLivePresence(db *database.Client, tracker *realtime.Tracker) *LivePresence {
	p := &LivePresence{
		count: func(ctx context.Context, siteID string) (int, error) {
			return realtimeVisitorsCount(ctx, db, siteID)
		},
		pages: realtimePagesCH,
	}
	// Assigned only when non-nil: a nil *realtime.Tracker in an interface is a non-nil interface, and
	// the fallback guard below would then call a method on a nil receiver.
	if tracker != nil {
		p.fallback = tracker
	}
	return p
}

// GetActiveVisitorsCount is the number of people on the site in the last five minutes: distinct
// sessions with a counted pageview, as the realtime view counts them.
func (p *LivePresence) GetActiveVisitorsCount(ctx context.Context, siteID string) (int, error) {
	n, err := p.count(ctx, siteID)
	if err == nil {
		return n, nil
	}
	if p.fallback == nil {
		return 0, err
	}
	slog.Warn("live presence: ClickHouse count failed; serving the Redis presence list, which can still hold a session Cerberus convicted after counting it",
		"error", err, "siteID", siteID)
	return p.fallback.GetActiveVisitorsCount(siteID)
}

// GetActiveVisitorsByPage is the paths those people are on, most visitors first, at most limit.
func (p *LivePresence) GetActiveVisitorsByPage(ctx context.Context, siteID string, limit int) ([]realtime.PageVisitors, error) {
	pages, err := p.pages(ctx, siteID, limit)
	if err == nil {
		return pages, nil
	}
	if p.fallback == nil {
		return nil, err
	}
	slog.Warn("live presence: ClickHouse pages failed; serving the Redis presence list, which can still hold a session Cerberus convicted after counting it",
		"error", err, "siteID", siteID)
	return p.fallback.GetActiveVisitorsByPage(siteID, limit)
}
