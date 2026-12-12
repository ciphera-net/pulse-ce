package aggregator

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// convictionScanInterval bounds how often EACH of the two conviction-driven derivations — this
// file's convictionChangedSpans and rollup_writer.go's markConvictionDirtyRollups — re-joins
// cerberus_decisions against every events partition, instead of doing it on every ~60s/~45s
// pass (PR-1, L2a; an internal note §5). The two
// loops each keep their OWN gate rather than sharing one — see convictionSpanCache below and
// convictionMarkGate in rollup_writer.go — per PULSE-182 fix-round decision 2, which keeps this
// package's two loops independent of each other; this constant is shared only because it names
// the SAME business rule twice, not because the gating code is.
//
// Worst case added staleness: a conviction that lands just after a scan is picked up by the NEXT
// scan, at most convictionScanInterval later. selfHealLookback (48h) comfortably covers it on
// the next pass, and markConvictionDirtyRollups' own computed_at-vs-decided_at guard means a late
// pickup still marks the row dirty rather than silently dropping it.
const convictionScanInterval = 5 * time.Minute

// convictionSpanCache memoizes convictionChangedSpans' own derivation for convictionScanInterval,
// so the hash join against every events partition runs at most once every 5 minutes per process
// instead of once every ~60s cycle.
//
// It lives on Aggregator (one instance per process) rather than a package-level variable so a
// test can construct an independent Aggregator with its own clean cache. The mutex is a
// defensive measure, not a requirement of the production path: Start runs exactly one
// aggregate() loop per Aggregator on one goroutine (see the lockOwner comment on the Aggregator
// struct in aggregator.go) — but it is what lets a table-driven test call get() directly without
// relying on that single-goroutine invariant.
type convictionSpanCache struct {
	mu         sync.Mutex
	hasRun     bool
	computedAt time.Time
	spans      []convictionSpan
}

// get returns the cached spans when now is within convictionScanInterval of the last
// SUCCESSFUL compute, and otherwise calls compute and caches its result.
//
// 🔴 An error is NEVER cached: hasRun/computedAt/spans are left exactly as they were — on a
// first-ever failure that means hasRun stays false — so the very next call (the next cycle,
// ~60s later in production) retries rather than freezing self-heal off for the rest of the
// interval on a transient failure.
func (c *convictionSpanCache) get(now time.Time, compute func() ([]convictionSpan, error)) ([]convictionSpan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.hasRun && now.Sub(c.computedAt) < convictionScanInterval {
		return c.spans, nil
	}

	spans, err := compute()
	if err != nil {
		return nil, err
	}

	c.hasRun = true
	c.computedAt = now
	c.spans = spans
	return spans, nil
}

// selfHealLookback is how far back each cycle looks in `cerberus_decisions` for site-days whose
// CONVICTION STATE changed, and therefore whose frozen `daily_stats` row no longer agrees with
// `events`.
//
// WHY THIS EXISTS AT ALL. `daily_stats` is a cache of `events`, and `recomputeDays` rewrites only
// the last three local days — a window sized against the delayed evaluator's ~24h horizon. The
// population sweep reads NINETY days and convicts across all of it in one pass. A conviction marks
// the event (`cerberus_verdict_id`), removing it from every live aggregate, while the frozen
// `daily_stats` row goes on counting it. Both numbers were right when they were derived; the
// second decision arrived later and nobody re-derived the first.
//
// Measured on production, twice, and the second one is the one that matters:
//
//   - 11-08-2026, promoting the population pack to `enforce`: 404 events marked across 48
//     site-days reaching back to 2026-05-14, ~40% of all drift in the previous 90 days.
//   - 15-08-2026, ONE ORDINARY SWEEP two days later: `diurnal_uniformity` marked 19 events across
//     15 distinct days reaching back to 2026-06-04. 16 site-days drifted, net −17 pageviews.
//
// The second is the steady state, not a migration. A human cleared it with
// `cmd/recompute-daily-stats -apply`, which makes it a standing chore, and chores get skipped.
//
// WHY A FIXED LOOKBACK RATHER THAN A PERSISTED CURSOR. There is no state to corrupt, it is
// self-healing across restarts and short outages, and its RE-DERIVATION cost is bounded and
// predictable — `convictionSpanCache` caps how often this query itself runs (PR-1, L2a).
//
// 🔴 REWRITING the derived set is a DIFFERENT cost, and it stopped being free. This comment used
// to say the set was "tiny (16 site-days for the 15-08 occurrence)" and the 48h re-derivation
// "free, because aggregateSite is an idempotent UPSERT". Measured on production 04-10-2026
// (21:32–21:57 UTC): a STEADY-STATE cycle logged `selfHealDays=166` against `sites=9,
// succeeded=193` — 86% of every site-day this package rewrote, every ~2-minute cycle, for up to
// 48h after whichever conviction created it. The set was never tiny; it just had not been
// measured at the estate's current scale. `aggregateSite` being an idempotent UPSERT makes a
// REPEAT write CORRECT, not CHEAP — PR-3, L6's unchanged-row guard only skips the write when the
// computed numbers match, and a 400-485k-event day's dominant sort still has to run to find that
// out.
//
// PR-3, L4 (this file's `add`/`healDecidedAt`, legacy_cadence.go's legacyAggregatorDuePolicy) is
// what makes "due" and "within the 48h lookback" different questions again. A heal day stops
// being forced due by the HEAL rule specifically once its last write comfortably postdates the
// NEWEST conviction that implicates it (legacyHealCommitMargin's own doc comment has the exact
// race this closes) — a fresh MoveToQuarantine, a RestoreFromQuarantine, or a ClearConviction
// (each stamps its own cerberus_decisions row with a fresh decided_at) makes it due again by that
// rule. That alone retires the pathology above: it was never 166 DISTINCT corrections per cycle,
// it was the same handful of corrections being re-asserted on every cycle for up to 48 hours
// because nothing before this recorded "already incorporated".
//
// 🔴 CORRECTED (same-day review): clearing the margin does NOT make a heal day go quiet — it only
// retires the HEAL rule. The ORDINARY closed-day rule (legacyClosedDayInterval) is unconditional
// and still applies to a margin-cleared heal day exactly as it applies to any other closed day,
// and `isHeal` stays true for the rest of selfHealLookback. Because this cycle writes its whole
// due set at essentially the same instant, a backlog the size of the measured 166 site-days does
// not scatter into independent rewrites — it comes due again TOGETHER roughly every
// legacyClosedDayInterval, for as long as it is inside selfHealLookback: a smaller, periodic
// version of the same synchronized-burst shape this fix exists to retire. legacyHealJitter
// (legacy_cadence.go) spreads that cohort's re-due times across a window instead of leaving them
// to land on the same cycle.
//
// ⚠️ If the backend is down for LONGER than this lookback, the decisions taken during the outage
// fall out of the window and their drift is missed. That is not a hole, it is the division of
// labour: `deploy/daily-stats-drift-cronjob.yaml` exists to catch exactly the case the aggregator
// missed, and it is deliberately read-only so that a monitor never silently rewrites the data it
// monitors. Do not let either control absorb the other.
const selfHealLookback = 48 * time.Hour

// maxSelfHealDaysPerSession caps how many local days a single decided session may expand into.
//
// A span is derived from the earliest and latest event of a session, and a real session is one day
// — occasionally two, when it straddles local midnight. A session_id that spans months is a client
// recycling an identifier, not a visit, and expanding it verbatim would enqueue a recompute of
// every day in between. The cap is set at 90 to match the population sweep's own reach, so the
// widest legitimate conviction still expands in full.
//
// Hitting it is logged rather than swallowed: a truncated span means some days were NOT healed,
// and the drift check is the thing that will then find them.
const maxSelfHealDaysPerSession = 90

// convictionSpan is the earliest and latest event timestamp of one session whose conviction state
// changed within the lookback.
//
// It is a SPAN rather than a list of days because the day boundary is not knowable in SQL: it
// depends on the site's timezone, and that resolution happens in Go — see localDayStart.
//
// decidedAt is the LATEST decided_at over every cerberus_decisions row that produced this span
// (PR-3, L4 margin fix) — mirroring rollup_writer.go's markConvictionDirtyRollups spansQuery,
// which has carried the same MAX(decided_at) per (site, session) since Decision 4. buildJobs
// carries it onto aggregationJob.healDecidedAt so legacyAggregatorDuePolicy can tell "this heal
// is from a decision that is surely committed by now" apart from "this heal might still be
// mid-commit" — see legacyHealCommitMargin's own doc comment (legacy_cadence.go) for the race
// this closes.
type convictionSpan struct {
	siteID    string
	first     time.Time
	last      time.Time
	decidedAt time.Time
}

// convictionChangedSpans returns one span per (site, session) whose conviction state changed in
// the lookback window.
//
// It reads `events` and ONLY `events`, which is not an oversight — it is what the ledger can
// actually reach:
//
//   - a CONVICTION under storage inversion (`cerberus.MarkDontDelete`, ON) MARKS the row and
//     leaves it in place, so its timestamps are here;
//   - a RESTORE is here too: RestoreFromQuarantine re-INSERTs the rows into `events` before
//     tombstoning them, and ClearConviction simply clears the mark.
//
// 🔴 THE ONE CASE IT CANNOT REACH, stated rather than left to be discovered. Under
// `CERBERUS_MARK_DONT_DELETE=false` a conviction MOVES the rows to `quarantined_events` and deletes
// them from `events` — and `moveToQuarantineByDeleting` writes NO `cerberus_decisions` row at all.
// So there is nothing for this query to key on, and a UNION against `quarantined_events` would be
// unreachable code rather than a safety net: it was written, measured at +8ms per cycle, and
// removed once a test proved it could never fire. That path's drift is the drift CronJob's job,
// which is precisely the division of labour this design already assumes.
// TestMoveStoragePathIsInvisibleToTheSelfHeal is the tripwire: it fails the day someone gives the
// move path a ledger row, because at that moment this query has to start reading the other table.
//
// Deliberately NOT filtered on `action`. An allowlist of the actions that change conviction state
// would silently exclude any action added later — and the failure mode being guarded against here
// is precisely "a second decision arrived and nobody re-derived the first". An unfiltered ledger
// read costs at most one idempotent recompute of a day that was already correct.
//
// 🔴 PR-1, L2a: the actual join below now runs at most once per convictionScanInterval (see
// convictionSpanCache above) — this method is the cache's own public face, so every existing
// caller (aggregate(), and every test that calls it directly) keeps working unchanged. A failure
// is never cached (the gate's own doc comment), so a transient error still surfaces to the caller
// on every cycle rather than being silently swallowed into a stale empty result.
func (a *Aggregator) convictionChangedSpans(ctx context.Context, now time.Time) ([]convictionSpan, error) {
	return a.convictionSpanCache.get(now, func() ([]convictionSpan, error) {
		if a.convictionSpansForTest != nil {
			return a.convictionSpansForTest()
		}
		return a.queryConvictionChangedSpans(ctx, now)
	})
}

// queryConvictionChangedSpans is convictionChangedSpans' real, uncached derivation — the join
// that used to run on every cycle and now runs at most once per convictionScanInterval.
//
// 🔴 PR-3, L4: now also returns each span's own decided_at (MAX over every decision that produced
// it) — the SAME shape rollup_writer.go's markConvictionDirtyRollups spansQuery already uses, for
// the same reason: buildJobs needs it to size legacyAggregatorDuePolicy's commit-race margin
// (legacyHealCommitMargin). This does not change WHICH (site, session) spans are returned, only
// what is read off `cerberus_decisions` for each — the `changed` CTE used to be a bare `DISTINCT`
// over (site_id, session_id); it is now a GROUP BY that also projects MAX(decided_at).
func (a *Aggregator) queryConvictionChangedSpans(ctx context.Context, now time.Time) ([]convictionSpan, error) {
	since := now.Add(-selfHealLookback)
	// * The derivation lives in internal/database (Client.ConvictionChangedSpans) since cut gate 9c:
	// * before the ingest cut it is the same one statement, the decisions joined to `events`; after it
	// * the spans come from ClickHouse, because Postgres `events` holds no row written since the cut.
	changed, err := a.db.ConvictionChangedSpans(ctx, since)
	if err != nil {
		return nil, err
	}
	spans := make([]convictionSpan, 0, len(changed))
	for _, c := range changed {
		spans = append(spans, convictionSpan{siteID: c.SiteID, first: c.First, last: c.Last, decidedAt: c.DecidedAt})
	}
	return spans, nil
}

// siteLocation resolves a site's timezone to a *time.Location, falling back to UTC.
//
// 🔴 Every date this package derives goes through here and through localDayStart, and that is the
// point: `daily_stats.date` is the site's LOCAL day, and a second bucketing convention is how the
// original drift happened. A per-site timezone change silently re-bucketed frozen rows
// (an internal note), and on 12-08-2026 a hand-written
// `timestamp::date` reproduced it inside the VERIFICATION of its own repair — 72 false
// disagreements against a `daily_stats` bucketed in Europe/Brussels.
//
// Resolving in Go rather than in SQL also sidesteps PG16's behaviour of ABORTING the whole query
// on `AT TIME ZONE` with an unknown zone name.
func siteLocation(siteID string, siteTimezones map[string]string) *time.Location {
	tz := siteTimezones[siteID]
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		slog.Warn("invalid timezone for site, using UTC", "site", siteID, "timezone", tz)
		return time.UTC
	}
	return loc
}

// localDayStart returns midnight of t's local day in loc.
//
// The returned time carries loc, so AddDate(0, 0, 1) on it yields a DST-correct 23- or 25-hour day
// rather than a fixed 24 hours.
func localDayStart(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
}

// buildJobs produces the full, de-duplicated list of site-days this cycle will rewrite, from the
// two sources that can invalidate a `daily_stats` row.
//
// It returns the job list and how many of those jobs the self-heal contributed that the rolling
// window did not already cover — the second number is what makes the cycle's log line able to say
// whether the self-heal is doing anything.
//
// Building the list up front rather than streaming it into the channel is deliberate: the list is
// small, de-duplication needs to see the rolling window before the heal days are added, and
// knowing the length lets the channels be sized exactly so no worker can block on a send.
func buildJobs(utcNow time.Time, siteIDs []string, spans []convictionSpan, siteTimezones map[string]string) ([]aggregationJob, int) {
	jobs := make([]aggregationJob, 0, len(siteIDs)*recomputeDays+len(spans))
	// seen maps a (siteID, day) key to its INDEX in jobs, not merely presence — PR-3 needs
	// that index to OR a later isHeal=true onto a job the rolling window already added (see
	// add below), which a bare map[string]struct{} cannot express.
	seen := make(map[string]int, cap(jobs))

	// * isToday/isHeal (PR-3, L4): add is now told WHICH of the two sources is calling it, so
	// * every job it produces carries both flags for legacy_cadence.go's filterDueJobs to read.
	// * A day the rolling window already added that a LATER heal-source call also names gets
	// * isHeal OR'd onto the EXISTING job rather than being skipped outright (dup==true used to
	// * mean "nothing to do") — a conviction that lands on an already-enqueued day must still
	// * mark it heal-due, or the throttle below could delay exactly the correction D3 promises
	// * never to delay.
	// *
	// * healDecidedAt (PR-3, L4 margin fix) travels alongside isHeal for the same reason: a day
	// * already in the job list (via the rolling window, or via an EARLIER span in this same
	// * cycle) that a LATER span also names must end up with the MAX decided_at across every
	// * span that touches it — legacyAggregatorDuePolicy compares the day's last write against
	// * the NEWEST conviction, never a stale one a dedup happened to see first.
	add := func(siteID string, dayStart time.Time, isToday, isHeal bool, healDecidedAt time.Time) {
		// * A day that has not begun in the site's own timezone has no events and no row to
		// * write. Matches the rolling window's original guard.
		if dayStart.After(utcNow) {
			return
		}
		day := dayStart.Format("2006-01-02")
		key := siteID + "|" + day
		if idx, dup := seen[key]; dup {
			if isHeal {
				jobs[idx].isHeal = true
				if healDecidedAt.After(jobs[idx].healDecidedAt) {
					jobs[idx].healDecidedAt = healDecidedAt
				}
			}
			return
		}
		seen[key] = len(jobs)
		jobs = append(jobs, aggregationJob{
			siteID:        siteID,
			dayStart:      dayStart,
			dayEnd:        dayStart.AddDate(0, 0, 1),
			dayString:     day,
			isToday:       isToday,
			isHeal:        isHeal,
			healDecidedAt: healDecidedAt,
		})
	}

	// * Source 1: the rolling window. Recompute recomputeDays local days back, not just yesterday
	// * and today.
	// *
	// * Events can leave `events` AFTER a day has been aggregated. The quarantine path is not
	// * purely write-time: measured on production 07-08-2026, 1,063 of 9,503 quarantined events
	// * carried detection_method='delayed' and were moved out up to 23h33m after they were
	// * created. A day finalised at yesterday+today is therefore still reachable by the delayed
	// * evaluator, and once the window moves past it nothing ever rewrites it — the row is wrong
	// * forever.
	// *
	// * Going back 3 local days puts the whole 24h delayed-eval horizon inside the window with
	// * room for a missed cycle, at the cost of two extra idempotent UPSERTs per site per run.
	// *
	// * ⚠️ It does NOT cover a retroactive conviction, and no finite window can — a `backfill`
	// * sweep invalidated every daily_stats row for a site in one pass on 07-08-2026 (917 events
	// * spanning four months). That is what source 2 below is for: recompute what CHANGED rather
	// * than what is recent. Raising this constant instead would rewrite every site's last 90 days
	// * every 60 seconds and still not reach far enough.
	for _, siteID := range siteIDs {
		loc := siteLocation(siteID, siteTimezones)
		localNow := utcNow.In(loc)
		for back := recomputeDays - 1; back >= 0; back-- {
			d := localNow.AddDate(0, 0, -back)
			add(siteID, time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc), back == 0, false, time.Time{})
		}
	}
	rolling := len(jobs)

	// * Source 2: the site-days whose conviction state changed, however far back they are.
	// *
	// * ⚠️ These sites are NOT necessarily in siteIDs. The discovery query selects sites with
	// * events in the last recomputeDays+1 UTC days; a site whose only affected traffic is months
	// * old is absent from it, and its row would never be rewritten down. Enqueuing from the span
	// * itself rather than from siteIDs is what makes the older half of the drift reachable.
	for _, span := range spans {
		loc := siteLocation(span.siteID, siteTimezones)
		last := localDayStart(span.last, loc)
		day := localDayStart(span.first, loc)
		for n := 0; !day.After(last); n++ {
			if n >= maxSelfHealDaysPerSession {
				slog.Warn("self-heal span truncated, remaining days left to the drift check",
					"site", span.siteID, "from", span.first, "to", span.last, "cap", maxSelfHealDaysPerSession)
				break
			}
			add(span.siteID, day, false, true, span.decidedAt)
			day = day.AddDate(0, 0, 1)
		}
	}

	return jobs, len(jobs) - rolling
}

// timezoneSiteIDs is the union of the sites the discovery query found and the sites the decision
// ledger implicates.
//
// 🔴 It is a UNION rather than just siteIDs because a site absent from GetSiteTimezones' result
// silently defaults to UTC, and a UTC bucketing of a Europe/Brussels site puts the heal on the
// wrong day. That is not a hypothetical: it is the original drift bug, and the whole reason this
// change exists.
func timezoneSiteIDs(siteIDs []string, spans []convictionSpan) []string {
	seen := make(map[string]struct{}, len(siteIDs)+len(spans))
	out := make([]string, 0, len(siteIDs)+len(spans))
	for _, id := range siteIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, s := range spans {
		if _, dup := seen[s.siteID]; dup {
			continue
		}
		seen[s.siteID] = struct{}{}
		out = append(out, s.siteID)
	}
	return out
}
