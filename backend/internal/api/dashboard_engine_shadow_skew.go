package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// lateRowCounter is the one method classifyShadowSkew needs from *chdash.Client — narrowed to
// an interface (rather than taking the concrete type) so a unit test can supply a fake and
// exercise the "measured late rows" branch without a real ClickHouse connection. *chdash.Client
// satisfies this structurally; no change to that package is needed.
type lateRowCounter interface {
	LateRowCount(ctx context.Context, siteID string, start, end, since time.Time) (int, error)
}

// ─── PULSE-236 gate fixer, step 3: a measured shadow-diff classifier ─────────────────────────
//
// shadowCompareDashboardEngine (dashboard_engine.go) runs the ClickHouse build AFTER the
// per-card Postgres response it is comparing against has already been served — by which point,
// on a site taking real traffic, more events may have landed. When the requested range reaches
// up to "now" (period=today, the rolling live window), those just-arrived rows are rows the
// Postgres build's own query simply pre-dated: it is not wrong, it read an earlier instant of a
// table that keeps being written to (internal/eventbuffer flushes every 1s — see
// shadowSkewCreatedAtMargin's own doc comment). The ClickHouse build has no such blind spot for
// rows already CDC-replicated by the time it runs, so a quiet mismatch of exactly that shape is
// an artifact of WHEN each engine ran, never a real divergence between them — but the same
// mismatch on a quiet site (nothing arriving) is exactly the real divergence shadow mode exists
// to catch, so this only ever classifies "explained" when it has gone and MEASURED that rows of
// the right shape actually exist.

// shadowSkewCreatedAtMargin is how far before snapshotAt a row's `created_at` must be to NOT
// count as "late" when classifying a shadow diff.
//
// `events.created_at` is stamped by internal/api/events.go's ingest handler at HTTP-receipt
// time (`now := time.Now(); event.CreatedAt = now`) — never a ClickHouse-side INSERT DEFAULT and
// never the Postgres commit instant: the row waits in internal/eventbuffer for its next flush
// (defaultFlushInterval, 1s) before the INSERT that actually commits it runs. So a row whose
// created_at is, say, 400ms before snapshotAt may not have been COMMITTED to Postgres — and
// therefore not yet visible to the Postgres per-card build, which read the live table — until up
// to ~1s after that. 2s margin: the 1s flush interval itself, plus a second of headroom for CDC
// apply ordering and ordinary clock/scheduling slop, measured generously rather than tightly —
// this bound only widens what counts as "late" (and therefore only widens what CAN be classified
// ingest_skew, never what IS, which still requires the diff magnitudes below to match exactly),
// so erring wide here cannot turn a real mismatch into a false "skew".
const shadowSkewCreatedAtMargin = 2 * time.Second

// classifyShadowSkew decides whether a non-empty tspShadowDiffs result is a real mismatch or an
// artifact of rows that landed between the Postgres build's snapshot and this (later) ClickHouse
// run. diffs is tspShadowDiffs(got, want) — already known non-empty by the only caller.
//
// A range that ended before snapshotAt stays STRICT: there is no "still arriving" window for a
// range the request itself says is already closed, so any diff there is "mismatch" without
// spending a query to find out. Only when the requested range reaches up to (or past) snapshotAt
// does this measure lateRows — the count of rows CDC has already replicated into ClickHouse
// whose timestamp falls in range and whose created_at is within shadowSkewCreatedAtMargin of
// snapshotAt or later (chdash.Client.LateRowCount's own doc comment).
//
// Classifies "ingest_skew" ONLY when lateRows > 0 AND shadowDiffExplainedByLateRows says every
// diff's magnitude is <= lateRows — never on late == 0 (a quiet site, nothing arrived), which is
// exactly the real-divergence case this must never mislabel. A LateRowCount query failure is
// measured as "could not explain it" (lateRows treated as 0), not assumed in either direction.
func classifyShadowSkew(ctx context.Context, cc lateRowCounter, siteID string, in database.TodaySinglePassInput, snapshotAt time.Time, diffs []string, got, want *DashboardResponse) (result string, lateRows int) {
	if in.EndDate.Before(snapshotAt) {
		return "mismatch", 0
	}

	since := snapshotAt.Add(-shadowSkewCreatedAtMargin)
	n, err := cc.LateRowCount(ctx, siteID, in.StartDate, in.EndDate, since)
	if err != nil {
		slog.Warn("clickhouse dashboard engine shadow: late-row measurement failed; classifying strict",
			"siteID", siteID, "error", err)
		return "mismatch", 0
	}
	if n <= 0 {
		return "mismatch", 0
	}
	if shadowDiffExplainedByLateRows(got, want, diffs, n) {
		return "ingest_skew", n
	}
	return "mismatch", n
}

// shadowDiffExplainedByLateRows reports whether every label in diffs (a tspShadowDiffs result)
// is a magnitude the arrival of exactly `lateRows` additional events could produce, bounding
// EVERY one of tspShadowDiffs' numeric/count labels by lateRows — one late pageview can move a
// headline count by at most 1, and can introduce at most one previously-unseen distinct
// dimension value into any single breakdown card. Any label tspShadowDiffs can produce that is
// NOT a magnitude (headline.presence, scroll, scroll.presence — a struct/nil-ness difference,
// never a count) forces false unconditionally: no number of late rows explains a shape the
// Postgres build did not see AT ALL, as opposed to saw fewer of.
func shadowDiffExplainedByLateRows(got, want *DashboardResponse, diffs []string, lateRows int) bool {
	if lateRows <= 0 {
		return false
	}
	within := func(a, b int) bool {
		d := a - b
		if d < 0 {
			d = -d
		}
		return d <= lateRows
	}
	for _, label := range diffs {
		switch label {
		case "headline.pageviews":
			if got.Stats == nil || want.Stats == nil || !within(got.Stats.Pageviews, want.Stats.Pageviews) {
				return false
			}
		case "headline.visitors":
			if got.Stats == nil || want.Stats == nil || !within(got.Stats.Visitors, want.Stats.Visitors) {
				return false
			}
		case "headline.visits":
			if got.Stats == nil || want.Stats == nil || !within(got.Stats.Visits, want.Stats.Visits) {
				return false
			}
		case "series.count":
			if !within(len(got.DailyStats), len(want.DailyStats)) {
				return false
			}
		case "page.count":
			if !within(len(got.TopPages), len(want.TopPages)) {
				return false
			}
		case "entry.count":
			if !within(len(got.EntryPages), len(want.EntryPages)) {
				return false
			}
		case "exit.count":
			if !within(len(got.ExitPages), len(want.ExitPages)) {
				return false
			}
		case "referrer.count":
			if !within(len(got.TopReferrers), len(want.TopReferrers)) {
				return false
			}
		case "channel.count":
			if !within(len(got.Channels), len(want.Channels)) {
				return false
			}
		case "language.count":
			if !within(len(got.Languages), len(want.Languages)) {
				return false
			}
		case "language_group.count":
			if !within(len(got.LanguageGroups), len(want.LanguageGroups)) {
				return false
			}
		case "timezone.count":
			if !within(len(got.Timezones), len(want.Timezones)) {
				return false
			}
		case "country.count":
			if !within(len(got.Countries), len(want.Countries)) {
				return false
			}
		case "city.count":
			if !within(len(got.Cities), len(want.Cities)) {
				return false
			}
		case "region.count":
			if !within(len(got.Regions), len(want.Regions)) {
				return false
			}
		case "browser.count":
			if !within(len(got.Browsers), len(want.Browsers)) {
				return false
			}
		case "os.count":
			if !within(len(got.OS), len(want.OS)) {
				return false
			}
		case "device.count":
			if !within(len(got.Devices), len(want.Devices)) {
				return false
			}
		case "screen_resolution.count":
			if !within(len(got.ScreenResolutions), len(want.ScreenResolutions)) {
				return false
			}
		case "campaign.count":
			if !within(len(got.Campaigns), len(want.Campaigns)) {
				return false
			}
		case "goal.count":
			if !within(len(got.GoalCounts), len(want.GoalCounts)) {
				return false
			}
		default:
			// headline.presence, scroll, scroll.presence, or any future tspShadowDiffs label
			// this classifier does not explicitly recognise — never assume it is explained.
			return false
		}
	}
	return true
}
