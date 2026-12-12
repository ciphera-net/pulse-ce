package aggregator

import (
	"context"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// aggregatePageDaily rewrites page_daily for ONE (site, site-local day).
//
// It is called from aggregateSite, on the SAME window, deliberately: that gives
// it the site's local day boundary, the 3-day rolling recompute and the
// conviction self-heal for free, all of which already exist and are already
// tested. A second job would be a second implementation of all three, and the
// one to drift — which is exactly what happened to session_flows, whose
// aggregator only ever advances forward from the last date it wrote and
// therefore carries known, unrepaired drift today (design §3).
//
// 🔑 page_daily LIVES IN CLICKHOUSE ONLY (pulse.page_daily) since the Postgres table was retired
// (PUL-17 Phase 2; an internal note §10). Both of its
// readers — the Pages trend and the decay watcher — read ClickHouse; this is its one writer.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 THE REWRITE IS AN UPSERT **PLUS A PRUNE**, AND THE PRUNE IS THE POINT.
//
//	AN UPSERT ALONE SILENTLY DEFEATS THE SELF-HEAL THIS TABLE WAS PUT HERE FOR.
//
// ══════════════════════════════════════════════════════════════════════════
// page_daily is one row PER PATH, so an upsert only ever touches paths that still have traffic.
// A path that DISAPPEARS from a recomputed day — because Cerberus retroactively convicted the
// only session that hit it, or the customer excluded that traffic — must not keep its old row:
// stale, invisible, and read by the decay detector as real history. On ClickHouse the write is
// the difference against the day's live rows (database.PageDailyCHDiff): a changed or new path
// at a higher version, and a TOMBSTONE for every path that left the day — the prune — so a day
// recomputed to zero ends with no live row at all. An unchanged path is not written (PULSE-193).
//
// It returns readStart, the database's own clock read before the day's events are read (on
// ClickHouse or Postgres, PULSE-333): what legacy_aggregator_state.computed_at records
// (aggregateSite), so the heal rule compares a conviction's decided_at against the instant this
// write's reads began, never against its end (legacyAggregatorDuePolicy, legacyHealCommitMargin).
// It is also the write's ClickHouse version, so the newest READ wins a path whichever insert lands
// last.
func (a *Aggregator) aggregatePageDaily(ctx context.Context, siteID string, startDate, endDate time.Time) (readStart time.Time, err error) {
	date := startDate.Format("2006-01-02")

	// * readStart is the database clock read BEFORE the day's events are read, on either engine:
	// * the ClickHouse read waits until the CDC watermark reaches this instant exactly, and the
	// * Postgres read starts after it. So every commit before readStart is in the rows, and a
	// * conviction decided after it is healed by the next pass (legacyAggregatorDuePolicy).
	if err := a.db.GetDB().QueryRowContext(ctx, `SELECT now()`).Scan(&readStart); err != nil {
		return time.Time{}, fmt.Errorf("page_daily: read start %s %s: %w", siteID, date, err)
	}
	if a.afterReadStartForTest != nil {
		a.afterReadStartForTest()
	}

	// * PULSE-333: the day's rows come from ClickHouse under the page_daily surface
	// * (CH_READ_PAGE_DAILY), Postgres otherwise (database.ComputePageDailyDay). On Postgres the
	// * read keeps the legacy writer's memory bounds: setLegacyWriterMemoryBounds runs inside the
	// * read's own transaction (aggregator.go has the arithmetic).
	// *
	// * The rows are every pageview the product counts (`excluded = false AND cerberus_verdict_id
	// * IS NULL AND event_name = 'pageview'`), per path, with the day's distinct sessions as its
	// * visitors (database.PageDailyRowsSQL), so the day's pageviews summed over its paths equal
	// * the day's pageview count. PreviewRange (recompute.go) checks exactly that identity against
	// * live events, and the scheduled drift check runs it daily.
	rows, err := a.db.ComputePageDailyDay(analytics.WithSurface(ctx, database.CHPageDailySurface),
		siteID, startDate, endDate, readStart, setLegacyWriterMemoryBounds)
	if err != nil {
		return time.Time{}, fmt.Errorf("page_daily: read %s %s: %w", siteID, date, err)
	}

	// * 🔴 Its error fails the day like any other (aggregateSite then leaves it due): a dropped
	// * write would freeze the table the readers use, which reads exactly like a page with no
	// * traffic. No writer installed (CLICKHOUSE_WRITER_* unset — staging and local development,
	// * which run no ClickHouse) writes nothing: there is then no page_daily anywhere, and cmd/server
	// * refuses the readers on in that state.
	if err := a.db.WritePageDailyDayCH(ctx, siteID, startDate, readStart, rows); err != nil {
		return time.Time{}, fmt.Errorf("page_daily: %s %s: %w", siteID, date, err)
	}
	return readStart, nil
}
