package pathcardinality

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
)

const (
	// lookbackDays is the trailing pageview window the job learns from (design §3.1: "over the
	// last 30 days of pageviews").
	lookbackDays = 30
	// minIdentifierLikeChildren and minIdentifierLikeShare are design §2/§3.1's thresholds: a
	// parent is learned once it has at least this many distinct identifier-like children AND
	// they are at least this share of its total distinct children.
	minIdentifierLikeChildren = 10
	minIdentifierLikeShare    = 0.80
	// maxDistinctPathsPerSite bounds how many distinct raw source paths one site's pass loads
	// into memory in one go. See collectParentBuckets for why a site past this is a defensive,
	// self-correcting skip rather than an unbounded allocation.
	maxDistinctPathsPerSite = 200000

	// maxSampledPageviews bounds the RAW ROWS collectParentBuckets asks Postgres to read, not
	// just the distinct paths it keeps in Go (maxDistinctPathsPerSite, above). A bare
	// `SELECT DISTINCT ... LIMIT n` with no ORDER BY cannot use that LIMIT to stop early —
	// without a sort order Postgres typically plans a HashAggregate, which must consume every
	// matching row before it can emit even one, so the OLD query's LIMIT bounded only the Go-side
	// map: a site with tens of millions of pageviews in the 30-day window made Postgres read all
	// of them, every single hourly pass, regardless of maxDistinctPathsPerSite. Ordering the
	// inner scan by timestamp DESC and pushing the row cap into a subquery lets Postgres use
	// idx_events_visible (site_id, timestamp) as a backward index scan and stop after
	// maxSampledPageviews rows — see collectParentBuckets for the measured EXPLAIN plan this
	// produces on a seeded large site.
	//
	// The bound is deliberately generous relative to maxDistinctPathsPerSite (5x): the design's
	// own dry run (§2) found the largest real parent held 169 children, so realistic sites reach
	// their distinct-path population from a small fraction of their total pageviews. Trading
	// recency for completeness only bites a site whose 30-day pageview count exceeds this
	// outright — the job runs hourly and never un-learns, so a slow-to-qualify parent still
	// crosses the bar on a later pass (the same self-correcting posture as the
	// maxDistinctPathsPerSite skip below).
	maxSampledPageviews = 1_000_000
)

// parentBucket accumulates one grouped parent's distinct children and how many of them are
// identifier-like, over the site's trailing lookbackDays of pageviews.
type parentBucket struct {
	children map[string]struct{}
	idLike   int
}

// learnSite runs one site's learning pass: it computes distinct children per grouped parent over
// the trailing 30 days of pageviews, decides which NEW parents qualify (never re-evaluating one
// already learned — design §3.1's "never un-learn" also means never re-checking), refuses any
// that a saved funnel step references literally (design §5), and persists + reprocesses the
// result. It returns how many new parents were learned for this site.
//
// 🔑 A learned entry's persistence and its reprocess are tracked SEPARATELY
// (LearnedDynamicParent.ReprocessedAt): being in the list means grouping applies to it from NOW
// on (ingest and every later reprocess honour it immediately — see pagerules.ApplyRules), but
// existing stored events under that parent only get rewritten, and page_daily only gets rebuilt,
// once a Trigger call actually completes for it. Trigger can fail, or skip outright because
// another reprocess for this site is already in flight (design §3.3's ordinary "no concurrent
// runs" case) — either way that is not a reason to forget the entry needs it. Every pass first
// retries any entry still carrying a nil ReprocessedAt from a previous pass, whether or not this
// pass learns anything new, and only stamps it once Trigger reports it actually ran.
func learnSite(ctx context.Context, db *database.Client, site *database.Site) (int, error) {
	existing := site.ParsedLearnedDynamicParents()
	existingSet := make(map[string]bool, len(existing))
	hasPendingReprocess := false
	for _, l := range existing {
		existingSet[l.Template] = true
		if l.ReprocessedAt == nil {
			hasPendingReprocess = true
		}
	}

	buckets, err := collectParentBuckets(ctx, db, site.ID)
	if err != nil {
		return 0, fmt.Errorf("collect parent buckets: %w", err)
	}

	var candidates []string
	for template, b := range buckets {
		if existingSet[template] {
			continue
		}
		total := len(b.children)
		if total == 0 || b.idLike < minIdentifierLikeChildren {
			continue
		}
		if float64(b.idLike)/float64(total) < minIdentifierLikeShare {
			continue
		}
		candidates = append(candidates, template)
	}
	if len(candidates) == 0 && !hasPendingReprocess {
		return 0, nil
	}
	sort.Strings(candidates) // * deterministic order — log lines and tests read predictably.

	var funnels []*database.Funnel
	if len(candidates) > 0 {
		funnels, err = db.GetFunnelsBySiteID(ctx, site.ID)
		if err != nil {
			return 0, fmt.Errorf("load funnels: %w", err)
		}
	}

	now := time.Now().UTC()
	newlyLearned := make([]pagerules.LearnedDynamicParent, 0, len(candidates))
	for _, template := range candidates {
		if referenced, funnel, value := funnelReferencesLiteralChild(funnels, template); referenced {
			slog.Info("path cardinality: refused to learn a parent a saved funnel step references literally",
				"siteID", site.ID, "template", template, "funnelID", funnel.ID, "funnelName", funnel.Name, "funnelStepValue", value)
			metrics.PathCardinalityRefused.WithLabelValues(metrics.PathCardinalityRefusedFunnelLiteralChild).Inc()
			continue
		}

		b := buckets[template]
		share := float64(b.idLike) / float64(len(b.children))
		newlyLearned = append(newlyLearned, pagerules.LearnedDynamicParent{
			Template:  template,
			LearnedAt: now,
			Children:  b.idLike,
			Share:     share,
			// ReprocessedAt stays nil until Trigger below actually completes for it.
		})
		slog.Info("path cardinality: learned a new parent", "siteID", site.ID, "template", template,
			"identifierLikeChildren", b.idLike, "totalChildren", len(b.children), "share", share)
	}
	if len(newlyLearned) == 0 && !hasPendingReprocess {
		return 0, nil
	}

	// * A plain replace, never an atomic append: the job holds no cross-site lock and nothing
	// * else in the estate writes this column, so a read-modify-write from Go is the simplest
	// * thing that stays correct. merged always starts from what was just read, so a "never
	// * un-learn" violation would require something else concurrently WRITING this same site's
	// * learned list, which nothing does.
	merged := existing
	if len(newlyLearned) > 0 {
		merged = append(append([]pagerules.LearnedDynamicParent{}, existing...), newlyLearned...)
		if err := db.UpdateSiteLearnedDynamicParents(ctx, site.ID, merged); err != nil {
			return 0, fmt.Errorf("persist learned parents: %w", err)
		}
	}

	ran, err := reprocess.Trigger(ctx, db, site.ID, site.ParsedPageRules(), merged, site.AutoGroupDynamicPaths, site.DataRetentionMonths, site.FirstEventAt)
	switch {
	case err != nil:
		// * Learning itself already succeeded and was persisted — a reprocess failure here means
		// * the Pages table and page_daily lag the new grouping. Every entry in merged keeps
		// * (or gets, for the newly-learned ones) a nil ReprocessedAt, so the NEXT hourly pass
		// * retries Trigger for this site even if it learns nothing new — see hasPendingReprocess
		// * above. Logged, not returned, so a slow or failed reprocess never makes this site's
		// * successful learn look like a job failure to the caller's error count.
		slog.Error("path cardinality: learn succeeded but the reprocess trigger failed; will retry on a later pass",
			"error", err, "siteID", site.ID)
	case !ran:
		// * Another reprocess for this site was already in flight (design §3.3's ordinary case).
		// * That pass started with whatever rules/learned list its OWN caller had, which may not
		// * include what merged just persisted, so this is not "done" either — same retry path
		// * as the error case above, just without an error to log.
		slog.Info("path cardinality: reprocess already running for this site; will retry on a later pass", "siteID", site.ID)
	default:
		// * Trigger actually ran with `merged` end to end: events are rewritten and page_daily is
		// * rebuilt for every entry in the list, including any left pending by an earlier pass.
		// * Stamp them all now so a future pass's hasPendingReprocess check goes quiet.
		reprocessedNow := time.Now().UTC()
		stamped := false
		for i := range merged {
			if merged[i].ReprocessedAt == nil {
				merged[i].ReprocessedAt = &reprocessedNow
				stamped = true
			}
		}
		if stamped {
			if err := db.UpdateSiteLearnedDynamicParents(ctx, site.ID, merged); err != nil {
				// * The reprocess itself succeeded; only the bookkeeping write failed. Worst case
				// * a future pass re-triggers a reprocess that turns out to be a no-op (events
				// * already match) — safe, just wasted work, never lost data. Log and move on
				// * rather than turning a fully successful pass into a reported job failure.
				slog.Error("path cardinality: failed to persist reprocessed_at after a successful reprocess",
					"error", err, "siteID", site.ID)
			}
		}
	}

	metrics.PathCardinalityLearned.Add(float64(len(newlyLearned)))
	return len(newlyLearned), nil
}

// queryTimeout mirrors internal/database's own (unexported) withTimeout helper: it bounds ctx
// with a deadline unless ctx already carries a shorter one. database.BackgroundQueryTimeout is
// the right budget for this call — not the dashboard-facing FastQueryTimeout/SlowQueryTimeout —
// because this is an hourly BACKGROUND sweep with no request waiting on it, exactly the shape
// BackgroundQueryTimeout's own doc comment describes.
func queryTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		if time.Until(deadline) < d {
			return ctx, func() {}
		}
	}
	return context.WithTimeout(ctx, d)
}

// collectParentBuckets loads every distinct raw source path for a site's pageviews over the
// trailing lookbackDays, groups each one's PARENT by shape (design §3.1: "apply shape grouping to
// the parent first so /sites/<uuid>/visitors becomes /sites/:id/visitors"), and buckets its last
// segment as one distinct child of that grouped parent.
//
// Its query was EXPLAIN (ANALYZE, BUFFERS)-measured 28-09-2026 against a site bulk-seeded with
// 250,000 pageviews spread across the lookback window (see
// TestCollectParentBucketsQueryPlanIsIndexBound for the smaller, CI-sized version of the same
// shape). The inner subquery's Limit plans as an "Append" of per-partition "Index Scan Backward"
// nodes (on the partitions' own (site_id, timestamp) index — idx_events_visible's partial variant
// is an equally valid match here and the planner is free to pick either), never a "Seq Scan" on
// events: total execution read `shared hit=250616` buffers for 250,000 qualifying rows, i.e.
// roughly one buffer per row, not the whole table. Nearly all of the 897ms execution time was the
// outer DISTINCT's external sort/dedup over the 200,001-row output (`Sort Method: external merge`),
// not the scan itself, which finished in ~350ms. This run had fewer pageviews than
// maxSampledPageviews, so it demonstrates the "no Seq Scan" property structurally rather than
// exercising the sample cap itself — a site past that cap trades completeness for the same bounded
// I/O shape, which is the trade this function's own doc comment (maxSampledPageviews, above) names.
func collectParentBuckets(ctx context.Context, db *database.Client, siteID string) (map[string]*parentBucket, error) {
	since := time.Now().UTC().AddDate(0, 0, -lookbackDays)

	qCtx, cancel := queryTimeout(ctx, database.BackgroundQueryTimeout)
	defer cancel()

	// * COALESCE(raw_path, path) is the same "effective source path" pagerules.Reprocessor.Run
	// * uses: raw_path holds the pre-grouping path whenever a rule already grouped it (shape, a
	// * manual group rule, or a PRIOR learned parent — though that last case reads back as
	// * literally ":id", by design: a learned-parent grouping never keeps its raw child); path
	// * itself is the true raw form whenever nothing has ever grouped it. Either way this is the
	// * truest available reconstruction of what the visitor actually requested.
	// *
	// * DISTINCT is pushed into Postgres rather than deduplicated in Go: cardinality lives in the
	// * number of distinct paths, not the number of pageviews, so this is both the correct
	// * population to count over and the cheapest one to move.
	// *
	// * The inner subquery (ORDER BY timestamp DESC LIMIT maxSampledPageviews) is what bounds the
	// * DB-side work, not the outer LIMIT alone: a bare `SELECT DISTINCT ... LIMIT n` with no
	// * ORDER BY cannot stop early (see maxSampledPageviews above), so without this the outer
	// * LIMIT only ever bounded how many rows reached Go, never how many Postgres had to read to
	// * produce them.
	// * The statement itself (database.PathCensusSQL) and its ClickHouse twin live in
	// * internal/database, routed under the "path_cardinality" surface (PULSE-236 D4): ClickHouse
	// * when CH_READ_PATH_CARDINALITY is on, this same Postgres statement otherwise or on any
	// * ClickHouse failure.
	paths, err := db.PathCensus(analytics.WithSurface(qCtx, database.CHPathCardinalitySurface), siteID, since, maxSampledPageviews, maxDistinctPathsPerSite+1)
	if err != nil {
		return nil, err
	}

	buckets := map[string]*parentBucket{}
	count := 0
	for _, sourcePath := range paths {
		count++
		if count > maxDistinctPathsPerSite {
			// * A site with more distinct raw paths in 30 days than this is far outside
			// * anything the design's §2 dry run measured (its largest table was 169 children
			// * on one parent). Skip the rest of this site's rows rather than holding an
			// * unbounded map in memory. The job runs hourly, so a partial sample this pass is a
			// * conservative, self-correcting posture — never un-learning means a slow-to-qualify
			// * parent simply crosses the bar on a later pass instead of this one.
			slog.Warn("path cardinality: site exceeds the distinct-path cap, learning from a partial sample this pass",
				"siteID", siteID, "cap", maxDistinctPathsPerSite)
			break
		}

		segs := pagerules.Segments(sourcePath)
		if len(segs) < 2 {
			continue // * no parent segment at all (e.g. "/pricing") — never a grouping candidate.
		}
		child := segs[len(segs)-1]
		parent, _ := pagerules.AutoGroup("/" + strings.Join(segs[:len(segs)-1], "/"))

		b, ok := buckets[parent]
		if !ok {
			b = &parentBucket{children: map[string]struct{}{}}
			buckets[parent] = b
		}
		if _, seen := b.children[child]; seen {
			continue
		}
		b.children[child] = struct{}{}
		if pagerules.IsIdentifierLike(child) {
			b.idLike++
		}
	}
	return buckets, nil
}

// funnelReferencesLiteralChild reports whether any EXACT page-category funnel step's value has
// parentTemplate as its own shape-grouped parent (design §5: "a newly grouped parent changes
// stored paths under it; a funnel step naming one literal id would stop matching"). Learning
// parentTemplate would replace that step's literal child with :id, and funnels_stats.go compares
// an exact step's value against events.path with `=` — a comparison that can never match ":id"
// again. "contains"/"regex" steps are not a literal reference to one specific child (they compare
// with ILIKE/~ against a pattern, not an exact path) and are not guarded here.
func funnelReferencesLiteralChild(funnels []*database.Funnel, parentTemplate string) (bool, *database.Funnel, string) {
	for _, f := range funnels {
		for _, step := range f.Steps {
			if step.GetCategory() != "page" {
				continue
			}
			if step.Type == "contains" || step.Type == "regex" {
				continue
			}
			segs := pagerules.Segments(step.Value)
			if len(segs) < 2 {
				continue
			}
			parent, _ := pagerules.AutoGroup("/" + strings.Join(segs[:len(segs)-1], "/"))
			if parent == parentTemplate {
				return true, f, step.Value
			}
		}
	}
	return false, nil, ""
}
