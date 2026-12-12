package api

// * The JWT audiences pulse-backend ever validates or mints, on the one
// * JWT_SECRET shared across the estate (see CLAUDE.md — Environment Variables).
// *
// * AudienceSession is what ciphera-id puts in the "aud" claim of every access
// * token it mints: "aud": ["ciphera:id", "ciphera:pulse"] (id-backend has
// * three mint sites, all with the same claim). Requiring it here costs pulse
// * nothing — refresh tokens are opaque strings, so every access token that can
// * ever reach this service already carries it — and it stops a token minted
// * for a DIFFERENT audience (warden, id itself) from being replayed here.
// *
// * AudienceShareSession and AudienceGSCState are pulse's OWN mints
// * (public_auth.go, gsc_handlers.go). Each gets a distinct audience so a
// * share-session cookie cannot be presented as a login session, a GSC OAuth
// * state cannot be presented as either, and so on in every direction — all
// * three are HS256 over the same secret, so without a per-purpose audience
// * they would be interchangeable by construction.
const (
	AudienceSession      = "ciphera:pulse"
	AudienceShareSession = "ciphera:pulse:share"
	AudienceGSCState     = "ciphera:pulse:gsc-state"
	// AudienceGA4ImportState is the GA4 import's OAuth state (PULSE-140, M5-b; design §3.9): a fourth
	// purpose over the same secret, so a GSC state cannot start a GA4 import, nor either be a session.
	AudienceGA4ImportState = "ciphera:pulse:ga4-import-state"
)
