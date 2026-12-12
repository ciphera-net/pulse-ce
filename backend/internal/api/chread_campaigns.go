package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-282 Track A7 — the campaigns view on the ClickHouse read router ───────────────────────
//
// Plan: an internal note §3 Track A (A7 row, §1.4's A7
// table entry: "existing (campaigns card, statement :782-833)"). GetCampaigns is already "a card
// of the statement" exactly like the 13 A6 full-list dimensions (today_single_pass_ch_sql.go's
// `c_out`/campaign card, `rn <= {limit_n:UInt32}` — the SAME shared statement parameter every A6
// dimension other than country reads, chLimitParam's own doc comment) — the only difference from
// A6 is that Campaigns rolls out behind its OWN flag (CH_READ_CAMPAIGNS), independently of
// CH_READ_LISTS (plan §3 Track A "Rollout": "CH_READ_STATS, CH_READ_SERIES, CH_READ_LISTS,
// CH_READ_CAMPAIGNS, CH_READ_GOALS, CH_READ_PAGES_TABLE: shadow -> on per surface").
//
// Because the underlying card and its escalation/truncation contract are byte-for-byte identical
// to A6's, this file reuses chListArm (chread_lists.go) directly for the ClickHouse arm rather than
// duplicating it — chListArm takes no surface name itself (the surface tag is applied by the
// caller, via chCampaignsSurfaceCtx below, before routeRead ever sees the ctx), so it is already
// surface-agnostic. Its eligibility gate is chListsGate itself for the same reason (chCampaignsGate's
// own comment: the copy it replaced fell behind and broke every range over a month).

// CHCampaignsSurface is the CH_READ_<SURFACE> name this track registers — CH_READ_CAMPAIGNS.
const CHCampaignsSurface = "campaigns"

// chCampaignsEligible is chListsEligible under campaigns' own surface name: Campaigns reads the
// IDENTICAL statement the dashboard build and the A6 lists do (a card of the shared build, read
// by chListArm), so it is eligible for exactly the ranges, filters and limit they are, never more
// and never less.
func chCampaignsEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) bool {
	ok, _ := chCampaignsGate(ctx, cfg, db, site, siteID, start, end, pf, limit)
	return ok
}

// chCampaignsGate is chListsGate (chread_lists.go) with campaigns' surface name, which names the
// imported-history merge gate (mergingGate) and nothing else.
//
// 🔴 ONE GATE, NOT A COPY (16-11-2026). This used to be chListsGate's body copied out, "so
// campaigns' own eligibility can diverge later". It diverged by accident: PULSE-346 (07-10-2026,
// #1081) taught chListsGate to admit a range over DASHBOARD_CH_MAX_RANGE when per-day state can
// answer it (and, later, a filtered one the raw build's guards admit), and the copy kept the bare
// range check. Every campaigns read longer than the cap (745 h in production: This year, All
// time, any custom range over 31 days) stayed ineligible, reached the Postgres leaf, and since the
// ingest cut (12-10-2026) that leaf refuses ("postgres events is retired"), so the Campaigns view
// answered 500 "Failed to get campaign stats" for five weeks while every list beside it loaded.
// Per-day state carries the campaigns card (chdash's mergeCampaigns), so the shared build answers
// it like any list. The rollout independence the copy was meant to keep lives in the separate
// flag (CH_READ_CAMPAIGNS vs CH_READ_LISTS); eligibility must not drift from the statement's.
func chCampaignsGate(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) (bool, importDecision) {
	return chListsGate(ctx, CHCampaignsSurface, cfg, db, site, siteID, start, end, pf, limit)
}

// chCampaignsSurfaceCtx tags ctx with CHCampaignsSurface when this exact request (including its
// own requested limit) is eligible — chListSurfaceCtx's identical shape (chread_lists.go's own
// doc comment), under campaigns' own eligibility check. An ineligible request's ctx is returned
// UNCHANGED: GetCampaignsHandler then runs the Postgres leaf exactly as it always has, with no
// router involvement at all. Also tags ctx with this request's own range end
// (analytics.WithRangeEnd) — chStatsSurfaceCtx's own identical addition.
func chCampaignsSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) context.Context {
	if ok, d := chCampaignsGate(ctx, dashboardEngineConfig(), db, site, siteID, start, end, pf, limit); ok {
		return d.attach(analytics.WithRangeEnd(analytics.WithSurface(ctx, CHCampaignsSurface), end))
	}
	return analytics.WithIneligible(ctx, CHCampaignsSurface)
}
