package api

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── Imported history on ClickHouse: the ONE gate (PUL-17, Phase 2) ─────────────────────────────
//
// Design: an internal note §4.1, as built. Before
// this, every ClickHouse gate in this package refused a request the moment its range touched an
// imported day (`scope.Span(start, end) != nil`), each on its own, and the request ran the Postgres
// per-card leaves. Now every gate asks decideImportedRead, which reads the SAME decision the
// Postgres leaves make (database.ImportScope.PlanMerge: the clip, rule 1, rule 6, the surface's
// exclusion) and answers one of:
//
//   - nothing merges (no imported day in range, a pageview filter left them out, a surface that
//     withholds the source): eligible exactly as for a site that never imported — the design's
//     Phase 0, exact by construction because the Postgres leaves merge nothing either;
//   - something merges and CH_READ_IMPORTED is on and the import's copy is ready at exactly the
//     request's (import, bound, version): eligible WITH a merge (database.ImportedMerge), which
//     rides the request context to the build (withImportedMerge → sharedBuildOrDirect) and into
//     the shared build's key;
//   - the copy's generation lookup FAILED (a ClickHouse error): eligible, carrying the classified
//     error, which the request's ClickHouse build returns instead of building (importDecision.err)
//     — never a Postgres read on a ClickHouse failure (PUL-16; the 09-10 programme ruling);
//   - no copy ready at exactly the request's key yet (an import just completed, its version moved,
//     its copy was retired on drift) AFTER the ingest cut: eligible, carrying
//     database.ErrImportedHistoryNotReady, which the build returns like a failed lookup — a temporary
//     failure (503), never a build without the imported days and never a Postgres read (below);
//   - anything else: ineligible, counted — the request keeps the Postgres path it has today (no
//     copy yet BEFORE the cut, reads off, a shape no merge answers: none is a ClickHouse failure, so
//     none is a fallback).
//
// 🔴 "Keeps the Postgres path" is exact only before the ingest cut: the per-card leaves read Postgres
// `events` and merge the imported_* tables. After it (INGEST_TARGET=clickhouse) that path is refused
// (cut gate 8, a 422 asking for a shorter range), which is the right answer for a SHAPE no merge
// answers and the wrong one for a copy that is only being made: the request would be refused as if a
// retry could not help, until the reconciler has copied the import. The one outcome that is a matter
// of time, mirror_not_ready, is therefore split out above. (A shape no ClickHouse engine answers
// stays a refusal even while the copy is not ready: such a request never reaches a build, so it is
// refused, not told to wait.)
//
// Every decision on a site with an import is counted on pulse_analytics_imported_read_total
// {surface, outcome}, the coverage measurement the flip is judged by.

// CHImportedSurface is the CH_READ_<SURFACE> name of the imported-history merge: CH_READ_IMPORTED.
// It is not a read surface of its own but a gate every surface's ClickHouse arm passes through
// when its range merges imported history: "on" lets a ready copy be merged; "off" (the default) and
// "shadow" keep every such request on Postgres, counted reads_off. The 05-10 ruling (no shadow
// windows) and the design's §7 ruling (a QA-site canary import, then on) decide the rollout, so
// there is no shadow comparison for this gate; a surface's own mode still governs its own.
const CHImportedSurface = "imported"

// importDecision is one request's answer from decideImportedRead.
type importDecision struct {
	// ok is whether the request may be served by ClickHouse as far as imported history is
	// concerned (every other condition of the surface's gate still applies).
	ok bool
	// merge is what the build merges; nil when nothing does.
	merge *database.ImportedMerge
	// err is set (with ok) when the generation lookup failed: the request's ClickHouse build must
	// fail with it, classified like any ClickHouse error, instead of building without the merge or
	// reading Postgres. attach puts it on the request context, where sharedBuildOrDirect, the
	// per-day-state arms and the dashboard's direct day-state path read it (importedErrFrom).
	err error
}

// attach returns ctx carrying the decision's merge and lookup error (each only when set).
func (d importDecision) attach(ctx context.Context) context.Context {
	ctx = withImportedMerge(ctx, d.merge)
	if d.err != nil {
		ctx = context.WithValue(ctx, importedErrKey{}, d.err)
	}
	return ctx
}

// Outcomes of decideImportedRead (metrics.ImportedReadOutcomes).
const (
	importedOutcomeNoImport        = "no_import"
	importedOutcomeFilteredNoMerge = "filtered_no_merge"
	importedOutcomeMerged          = "merged_clickhouse"
	importedOutcomeNotReady        = "mirror_not_ready"
	importedOutcomeReadsOff        = "reads_off"
	importedOutcomeMirrorError     = "mirror_error"
	importedOutcomePlanError       = "plan_error"
	importedOutcomeUnsupported     = "unsupported"
)

// importedGenerationLookup resolves a mirror key's ready generation (chdash.Client.
// ImportedGeneration on the engine's pinned client), swappable only by a test in this package.
var importedGenerationLookup = func(ctx context.Context, key database.ImportMirrorKey) (string, bool, error) {
	cc := dashboardEngineConfig().Client
	if cc == nil {
		return "", false, errCHReadRouterUnavailable
	}
	return cc.ImportedGeneration(ctx, key)
}

// importedReadsOn reports whether CH_READ_IMPORTED is on.
func importedReadsOn() bool {
	return chReadRouter().ModeFor(CHImportedSurface) == config.CHReadOn
}

// importGate describes what a surface's leaf merges and what its ClickHouse arm can do about it.
type importGate struct {
	// surface labels pulse_analytics_imported_read_total.
	surface string
	// reads are the families the surface's Postgres leaf merges; nil means a whole dashboard build
	// (the headline merges whenever imported days are in range — rule 6 exempts it — and every card
	// its own family). An empty non-nil list is a leaf that never merges (the Pages table, event
	// properties, an hour series): nothing to decide, the request is eligible as if the site had
	// never imported.
	reads []string
	// canMerge says the surface's arm reads the shared build (or per-day state), which merges; an
	// arm that is its own statement with no imported side (the API-key pages export, a UTM
	// breakdown) cannot, so a request whose leaf would merge stays on Postgres, counted
	// "unsupported".
	canMerge bool
	// noMergeShape is a shape no merge exists for even when the plan merges (a live window or a
	// minute series: never whole days, so the plan never merges either; checked anyway).
	noMergeShape bool
}

// mergingGate is the gate of a surface whose arm reads the shared build or per-day state.
func mergingGate(surface string) importGate { return importGate{surface: surface, canMerge: true} }

// decideImportedRead is the one imported-history decision every ClickHouse gate takes (this file's
// header), for the request's own scope.
func decideImportedRead(ctx context.Context, g importGate, scope *database.ImportScope, start, end time.Time, pf database.PageFilters) importDecision {
	if scope == nil || scope.Coverage == nil {
		return importDecision{ok: true} // the site has no visible import: nothing to decide or count
	}
	if g.reads != nil && len(g.reads) == 0 {
		return importDecision{ok: true} // the leaf never merges: Phase 0, exact by construction
	}
	count := func(outcome string) { metrics.ImportedReadTotal.WithLabelValues(g.surface, outcome).Inc() }
	plan, err := scope.PlanMergePage(ctx, start, end, pf)
	if err != nil {
		// * The plan's one probe is Postgres's (importSupplies): a Postgres failure, which the
		// * Postgres leaf this leaves the request on runs again and surfaces itself.
		slog.Warn("imported history: merge plan failed; the request keeps the Postgres path", "surface", g.surface, "siteID", scope.SiteID, "error", err)
		count(importedOutcomePlanError)
		return importDecision{}
	}
	switch {
	case plan.Unsupported != "":
		count(importedOutcomeUnsupported)
		return importDecision{}
	case plan.Filtered:
		count(importedOutcomeFilteredNoMerge)
		return importDecision{ok: true}
	case !plan.Merges():
		count(importedOutcomeNoImport)
		return importDecision{ok: true}
	}
	if g.reads != nil {
		relevant := false
		for _, f := range g.reads {
			relevant = relevant || plan.Has(f)
		}
		if !relevant {
			// * Imported days are in range, but not of a family this leaf merges.
			count(importedOutcomeNoImport)
			return importDecision{ok: true}
		}
	}
	if !g.canMerge || g.noMergeShape {
		count(importedOutcomeUnsupported)
		return importDecision{}
	}
	if !importedReadsOn() {
		count(importedOutcomeReadsOff)
		return importDecision{}
	}
	gen, ready, err := scope.MirrorGeneration(func() (string, bool, error) {
		return importedGenerationLookup(ctx, plan.Key)
	})
	if err != nil {
		// * A ClickHouse failure: the request is served by ClickHouse or not at all — it fails with
		// * the classified error (chdash.ClassifyError reads through the wrap), never a Postgres read.
		slog.Warn("imported history: generation lookup failed; the request fails (no postgres fallback)", "surface", g.surface, "siteID", scope.SiteID, "error", err)
		count(importedOutcomeMirrorError)
		return importDecision{ok: true, err: fmt.Errorf("imported history: generation lookup: %w", err)}
	}
	if !ready {
		count(importedOutcomeNotReady)
		if database.PostgresEventsRetired() {
			// * Postgres `events` receives nothing after the cut, so the Postgres path this outcome
			// * keeps before it is refused, as a 422 about the request's shape (cut gate 8). Nothing
			// * is wrong with the shape: the copy is being made. The request fails like one whose
			// * generation lookup failed, with a temporary error the ClickHouse build returns instead
			// * of building: numbers without the imported days would be silently low.
			return importDecision{ok: true, err: database.ErrImportedHistoryNotReady}
		}
		return importDecision{}
	}
	count(importedOutcomeMerged)
	return importDecision{ok: true, merge: plan.Merge(gen)}
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// importedMergeKey carries a request's merge on its context, from the gate that decided it to
// sharedBuildOrDirect, which puts it on the build's input and in the shared build's key.
type importedMergeKey struct{}

// withImportedMerge returns ctx carrying m (ctx unchanged for nil).
func withImportedMerge(ctx context.Context, m *database.ImportedMerge) context.Context {
	if m == nil {
		return ctx
	}
	return context.WithValue(ctx, importedMergeKey{}, m)
}

// importedMergeFrom returns the merge ctx carries, nil when none.
func importedMergeFrom(ctx context.Context) *database.ImportedMerge {
	m, _ := ctx.Value(importedMergeKey{}).(*database.ImportedMerge)
	return m
}

// importedErrKey carries a failed generation lookup (importDecision.err) on the request context.
type importedErrKey struct{}

// importedErrFrom returns the failed generation lookup ctx carries, nil when none. Every ClickHouse
// build a merging gate admits checks it first and returns it: a build without its merge would serve
// the site's history without the imported days, silently.
func importedErrFrom(ctx context.Context) error {
	err, _ := ctx.Value(importedErrKey{}).(error)
	return err
}

// importedReadSurfaces are the labels decideImportedRead counts under, warmed at boot.
var importedReadSurfaces = []string{
	"dashboard", CHStatsSurface, CHSeriesSurface, CHListsSurface, CHCampaignsSurface, CHGoalsSurface,
	CHPagesTableSurface, CHPublicAPISurface, CHMCPSurface, CHExportSurface, CHReportsSurface, chUnmarkedConsumerRead,
}

// WarmImportedReadMetrics creates every (surface, outcome) cell of the counter (cmd/server at boot).
func WarmImportedReadMetrics() { metrics.WarmImportedRead(importedReadSurfaces) }
