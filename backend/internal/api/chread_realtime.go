package api

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
)

// ─── PUL-17 — the realtime visitor count on the read router ──────────────────────────────────
//
// "Visitors right now" (distinct sessions with a counted pageview in the last five minutes) is
// read inside EVERY dashboard build — the raw ClickHouse engine, the day-state engine, the per-card
// fan-out — and on a cached dashboard whose 5-second realtime value expired: ~9,000 Postgres point
// reads a day (24 h to 09-10-2026), the last Postgres read on the dashboard's own success path. It
// is now surface "realtime" (CH_READ_REALTIME): chdash.Client.RealtimeVisitorsCH answers it, with
// the CDC watermark wait and FINAL its window needs.
//
// Since 14-11-2026 the live surfaces read it here FIRST (LivePresence, live_presence.go): the Redis
// presence list kept sessions Cerberus convicted after counting them, so the orb showed people the
// realtime view could not find. The Redis list is now only LivePresence's fallback.

// chRealtimeSurfaceCtx tags ctx with database.CHRealtimeSurface when the engine is configured for
// this site, else marks the read Postgres-only (counted).
func chRealtimeSurfaceCtx(ctx context.Context, siteID string) context.Context {
	if chVisitorsEligible(dashboardEngineConfig(), siteID) {
		return analytics.WithSurface(ctx, database.CHRealtimeSurface)
	}
	return analytics.WithIneligible(ctx, database.CHRealtimeSurface)
}

// realtimeVisitorsCount is every handler's "visitors right now" read: ClickHouse when the surface
// is on (no Postgres fallback: a ClickHouse failure is the caller's error), the Postgres leaf when
// the surface is off or the engine is not configured.
func realtimeVisitorsCount(ctx context.Context, db *database.Client, siteID string) (int, error) {
	return db.GetRealtimeVisitorsCountRouted(chRealtimeSurfaceCtx(ctx, siteID), siteID, func(ctx context.Context) (int, error) {
		cc := chReadRouter().CHClient()
		if cc == nil {
			return 0, errCHReadRouterUnavailable
		}
		timeout, watermarkBudget := chEventPropertiesArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		// The request's own snapshot, like every other arm: the window ends at the instant the
		// request arrived, and the watermark wait targets that same instant.
		return cc.RealtimeVisitorsCH(chCtx, siteID, database.ReadSnapshotAt(chCtx), watermarkBudget)
	})
}

// realtimePagesCH is the live pages list from ClickHouse (chdash.Client.RealtimePagesCH): the paths
// people are on right now, under the same visibility, request snapshot and watermark budget as
// realtimeVisitorsCount. It has no Postgres leaf (the list never had one: it was Redis alone), so a
// missing engine is errCHReadRouterUnavailable and LivePresence falls back to the Redis list.
func realtimePagesCH(ctx context.Context, siteID string, limit int) ([]realtime.PageVisitors, error) {
	cc := chReadRouter().CHClient()
	if cc == nil {
		return nil, errCHReadRouterUnavailable
	}
	timeout, watermarkBudget := chEventPropertiesArmTimeout()
	chCtx, cancel := context.WithTimeout(chRealtimeSurfaceCtx(ctx, siteID), timeout)
	defer cancel()
	rows, err := cc.RealtimePagesCH(chCtx, siteID, database.ReadSnapshotAt(chCtx), limit, watermarkBudget)
	if err != nil {
		return nil, err
	}
	pages := make([]realtime.PageVisitors, 0, len(rows))
	for _, r := range rows {
		pages = append(pages, realtime.PageVisitors{Path: r.Path, Visitors: r.Visitors})
	}
	return pages, nil
}
