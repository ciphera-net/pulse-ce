// Package sourceid names the analytics tools Pulse imports history from: the stable ids stored in
// data_imports.source, served as `imported.source` on the public surfaces, and accepted by
// MCP_EXCLUDED_IMPORT_SOURCES.
//
// 🔑 The ONE place the ids are spelled (design an internal note,
// ruling D6). A leaf package with no imports, on purpose: internal/config validates the
// exclusion setting against this list at boot, and config cannot import internal/dataimport
// (dataimport → database → config would be a cycle).
//
// An id is a wire value once an import of that source exists: it may be added, never renamed.
// pulse-api-go deliberately does not enumerate them (M4-j): a client treats `source` as opaque.
package sourceid

// The v1 sources (D6), one per adapter.
const (
	GA4             = "ga4"
	Plausible       = "plausible"
	Umami           = "umami"
	Fathom          = "fathom"
	SimpleAnalytics = "simple_analytics"
	Matomo          = "matomo"
)

// All returns every known source id, in D6's order. A function rather than an exported slice, so
// no importer can append to the list the boot validation reads.
func All() []string {
	return []string{GA4, Plausible, Umami, Fathom, SimpleAnalytics, Matomo}
}

// DisplayName is the tool's name as a customer reads it ("Google Analytics", "Simple Analytics"),
// the same labels pulse's lib/import/source-display.ts shows. M13's notifications carry it as
// source_name at produce time, so Iris maps nothing (design §3.10c M13-g). An id this package does
// not know (a test's fake adapter) is returned as itself rather than guessed.
func DisplayName(id string) string {
	switch id {
	case GA4:
		return "Google Analytics"
	case Plausible:
		return "Plausible"
	case Umami:
		return "Umami"
	case Fathom:
		return "Fathom"
	case SimpleAnalytics:
		return "Simple Analytics"
	case Matomo:
		return "Matomo"
	}
	return id
}

// Known reports whether id is one of All.
func Known(id string) bool {
	for _, s := range All() {
		if s == id {
			return true
		}
	}
	return false
}

// The kinds, stored in data_imports.kind (migration 197's CHECK): how an import reaches its source
// (design §3.12, split by D6's two upload shapes). Spelled here, beside the ids, because a kind is a
// property of the source: internal/dataimport's Kind and the database's SQL both take them from here.
const (
	// KindOAuth holds a refresh token while the import is live; the worker pulls (GA4).
	KindOAuth = "oauth"
	// KindAPIKey holds a pasted key; the worker pulls (Matomo).
	KindAPIKey = "api_key"
	// KindUploadAggregate is a per-day aggregate export the customer's browser parses and pushes in
	// batches (Plausible, Fathom).
	KindUploadAggregate = "upload_aggregate"
	// KindUploadRaw is a per-pageview export the browser folds into per-day aggregates while it reads
	// it, then pushes like an aggregate one (Umami, Simple Analytics). Raw rows never reach Pulse.
	KindUploadRaw = "upload_raw"
)

// KindOf is the static source → kind map (design §3.12b M2-a). Migration 197's backfill spells the
// same map in SQL; TestTheMigrationBackfillsEveryKindLikeKindOf holds the two together.
func KindOf(id string) (string, bool) {
	switch id {
	case GA4:
		return KindOAuth, true
	case Matomo:
		return KindAPIKey, true
	case Plausible, Fathom:
		return KindUploadAggregate, true
	case Umami, SimpleAnalytics:
		return KindUploadRaw, true
	}
	return "", false
}

// IsUploadKind reports whether imports of this kind are pushed by the customer's browser. The worker
// never steps them (M2-b): they have nothing to fetch, and a running upload must not hold its
// organization's one per-tick turn away from a pull import.
func IsUploadKind(kind string) bool {
	return kind == KindUploadAggregate || kind == KindUploadRaw
}

// UploadEnabled reports whether a source's export may be uploaded yet (design §3.12b M2-h(1)): a
// code-level set, not a flag, that each source's milestone joins once its parser and vocabulary have
// shipped (M6–M9). M2 enables Plausible only, its reference consumer (M2-o).
func UploadEnabled(id string) bool {
	switch id {
	case Plausible:
		return true
	case SimpleAnalytics, Umami:
		return true
	}
	return false
}
