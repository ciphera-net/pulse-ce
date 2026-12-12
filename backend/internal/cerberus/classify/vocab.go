package classify

// The remaining derived vocabularies, and the one rule they all share: THE VALUE IS ENFORCED IN
// GO, NOT IN THE DATABASE, and an invalid value is stored as NULL rather than as a garbage string.
//
// No Postgres ENUM and no CHECK, for three reasons that were argued rather than assumed: a
// database-level enum bakes our vocabulary into an adopter's schema, TEXT keeps the forensic SQL
// readable, and the partition-propagation semantics of a NOT VALID CHECK across a 14-partition
// parent could not be rehearsed on a read-only standby. What replaces them is an exhaustive
// Valid(), a totality test, and a counter that fires when something invalid is produced — so the
// failure is visible instead of being a row nobody can interpret.

// ASNClass is the coarse network category derived from the client IP at the moment of the request.
// The IP itself is never stored.
type ASNClass string

const (
	// ASNDatacenter — hosting, cloud or colocation.
	//
	// ⚠️ CONTRIBUTING ONLY. It may never be the sole automation signal opening a pre-storage
	// delete: a datacenter IP describes a VPN user as accurately as a bot, and CGNAT and hosting
	// are indistinguishable at prefix granularity. This is the signal behind the largest realised
	// false positive in the system's history.
	ASNDatacenter ASNClass = "datacenter"
	// ASNMobileCarrier — a mobile network operator.
	//
	// 🔑 IT BEATS `datacenter` WHEN A PREFIX RESOLVES TO BOTH. Deliberately asymmetric: a mobile
	// ASN with a hosting sub-allocation still egresses real humans, and misclassifying them costs
	// us the exact population we have already false-positived.
	ASNMobileCarrier ASNClass = "mobile_carrier"
	// ASNResidential — consumer fixed-line.
	ASNResidential ASNClass = "residential"
	// ASNUnknown — no entry in the prefix table.
	//
	// ⚠️ `unknown` IS NOT `residential`. It may not contribute to a score in either direction. The
	// carrier list will be incomplete at launch, so an unlisted carrier must land somewhere
	// harmless — and that is what makes the incomplete side the safe side, by construction.
	ASNUnknown ASNClass = "unknown"
)

// Valid reports whether c is one of the four.
func (c ASNClass) Valid() bool {
	switch c {
	case ASNDatacenter, ASNMobileCarrier, ASNResidential, ASNUnknown:
		return true
	}
	return false
}

// AllASNClasses is the enum, for tests and metric warming.
func AllASNClasses() []ASNClass {
	return []ASNClass{ASNDatacenter, ASNMobileCarrier, ASNResidential, ASNUnknown}
}

// ReferrerSource records WHERE a referrer label came from.
//
// The column exists because synthesized and observed provenance currently write the same column,
// so an allowlist cannot distinguish evidence it OBSERVED from evidence it INVENTED. Three of the
// four known referrer bypasses close on this distinction alone, without touching the matching code.
type ReferrerSource string

const (
	// RefDocumentReferrer — the host of a real document.referrer.
	//
	// 🔑 THE ONLY OBSERVED PROVENANCE. No allowlist or known-good exemption may be granted on any
	// other value. Even this one arrives as a JSON body field, so it is attacker-ASSERTABLE:
	// provenance downgrades trust, it never upgrades guilt.
	RefDocumentReferrer ReferrerSource = "document_referrer"
	// RefDocumentReferrerCorrected — a real referrer was observed and the label was then
	// overwritten from the User-Agent (l.facebook.com plus an Instagram UA becomes "Instagram").
	// 1,853 accepted events carry a label minted this way.
	RefDocumentReferrerCorrected ReferrerSource = "document_referrer_corrected"
	// RefUTM — from utm_source, or from `source`, or from `ref`. All three are query parameters
	// the visitor's own URL supplies.
	RefUTM ReferrerSource = "utm"
	// RefUAInference — a label invented purely from the User-Agent, with no referrer anywhere in
	// the request. Sixteen branches produce these.
	RefUAInference ReferrerSource = "ua_inference"
	// RefSticky — copied out of a 30-minute Redis cache keyed on the session.
	RefSticky ReferrerSource = "sticky"
	// RefFallback — Direct or Shared Link.
	RefFallback ReferrerSource = "fallback"
)

// Valid reports whether s is one of the six.
func (s ReferrerSource) Valid() bool {
	switch s {
	case RefDocumentReferrer, RefDocumentReferrerCorrected, RefUTM, RefUAInference, RefSticky, RefFallback:
		return true
	}
	return false
}

// Observed reports whether this provenance is evidence Pulse OBSERVED rather than invented.
//
// It is a method rather than a comparison at each call site so that the contract lives in one
// place: adding a value forces a decision here, instead of the new value silently defaulting to
// whatever `== RefDocumentReferrer` happens to say.
func (s ReferrerSource) Observed() bool { return s == RefDocumentReferrer }

// AllReferrerSources is the enum, for tests and metric warming.
func AllReferrerSources() []ReferrerSource {
	return []ReferrerSource{RefDocumentReferrer, RefDocumentReferrerCorrected, RefUTM,
		RefUAInference, RefSticky, RefFallback}
}
