package classify

import "strings"

// JA4Class is the coarse shape of the TLS handshake, derived at the edge by bunny.net and handed
// to us in the CDN-JA4 header.
//
// 🔑 THIS IS THE ONLY SIGNAL IN EventSignals THE CLIENT DOES NOT AUTHOR. The User-Agent, the screen
// dimensions, Accept-Language, the timezone and the human_signals bitmask are all whatever the
// caller chose to send. A JA4 fingerprint is computed from the ClientHello, before any application
// data exists to lie in.
//
// What is stored is one of five category words. The raw fingerprint is never persisted: it is a
// property of the TLS stack rather than of a person, but it is still the highest-entropy thing that
// would be on the row, and this is a cookieless product. Only JA4_a — the readable prefix — is
// parsed; the two hash components are discarded unread.
//
// ⚠️ NOTHING CONVICTS ON THIS YET, DELIBERATELY. The vocabulary is descriptive, not accusatory. It
// ships in shadow, the way the C1 sweep did: emitted, counted, accumulating. See the note on
// JA4NoALPN for the specific trap.
type JA4Class string

const (
	// JA4BrowserModern — TLS 1.3, SNI present, ALPN negotiated to HTTP/2 or HTTP/3.
	// The shape every current mainstream browser produces. Expect this to be the overwhelming
	// majority of real traffic, which is exactly what makes it useless on its own.
	JA4BrowserModern JA4Class = "browser_modern"

	// JA4BrowserLegacy — TLS 1.2 or older, SNI present, some ALPN negotiated.
	// Older browsers, embedded webviews, and a great deal of corporate TLS interception. It is
	// ⚠️ CONTRIBUTING ONLY: plenty of real people are behind a middlebox that downgrades them, and
	// a rule treating "old TLS" as automation would convict the least technical half of an
	// audience first.
	JA4BrowserLegacy JA4Class = "browser_legacy"

	// JA4NoALPN — the handshake advertised no ALPN at all.
	//
	// ⚠️ THE ONE WITH REAL DETECTION POTENTIAL, AND THE ONE MOST LIKELY TO FALSE-POSITIVE. No
	// mainstream browser omits ALPN, so a request whose UA claims Chrome and whose handshake
	// carries no ALPN is a genuine contradiction. But a TLS-inspecting middlebox in front of a real
	// person produces the same observable, and so does an unusual corporate proxy.
	//
	// It may NOT become a sole conviction signal on reasoning alone. The precedent is
	// ASNDatacenter, which is the largest realised false positive in this system's history and was
	// argued for on exactly this kind of logic. Measure the population first.
	JA4NoALPN JA4Class = "no_alpn"

	// JA4NoSNI — the handshake carried no server name.
	//
	// Expected to be near-empty in practice: the Bunny edge routes on SNI, so a request reaching
	// our origin generally had one. Kept because the JA4 grammar can express it and a vocabulary
	// that cannot represent an observable value stores garbage instead. A non-trivial count here
	// means an assumption about the edge is wrong and is worth investigating on its own.
	JA4NoSNI JA4Class = "no_sni"

	// JA4Unknown — a CDN-JA4 header was present and did not parse as JA4.
	//
	// 🔑 `unknown` IS NOT NULL. NULL means no header was observed at all, which is every request
	// that reached the origin by some path other than the Bunny edge. Collapsing the two would let
	// a rule read "skipped the CDN" as "nothing suspicious". It may not contribute to a score in
	// either direction.
	JA4Unknown JA4Class = "unknown"
)

// Valid reports whether c is one of the five.
func (c JA4Class) Valid() bool {
	switch c {
	case JA4BrowserModern, JA4BrowserLegacy, JA4NoALPN, JA4NoSNI, JA4Unknown:
		return true
	}
	return false
}

// AllJA4Classes is the enum, for tests and metric warming.
func AllJA4Classes() []JA4Class {
	return []JA4Class{JA4BrowserModern, JA4BrowserLegacy, JA4NoALPN, JA4NoSNI, JA4Unknown}
}

// JA4 derives the class from a raw CDN-JA4 header value.
//
// It returns the empty string — NOT JA4Unknown — when raw is empty, so that "no header observed"
// stays distinguishable from "a header arrived and made no sense". The caller stores NULL for the
// former. Those are different facts about the request and the column is designed to keep them apart.
//
// JA4_a is a fixed 10-character grammar, verified against live edge output:
//
//	t 13 d 49 07 h2      ->  t13d4907h2
//	│  │  │  │  │  └── first ALPN value; "00" when none was advertised
//	│  │  │  │  └───── extension count
//	│  │  │  └──────── cipher count
//	│  │  └─────────── "d" = SNI present, "i" = connected to an IP literal
//	│  └────────────── TLS version: 13, 12, 11, 10, s3, s2, "00" when unknown
//	└───────────────── transport: t = TCP, q = QUIC, d = DTLS
//
// Only this prefix is read. The two underscore-separated hash components that follow are the
// higher-entropy part of the fingerprint and are never parsed, never returned and never stored.
func JA4(raw string) JA4Class {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	// * Take JA4_a only. A value with no separator is still worth parsing — the prefix is the
	// * whole of what we read — but it must still satisfy the grammar below.
	a := raw
	if i := strings.IndexByte(a, '_'); i >= 0 {
		a = a[:i]
	}
	if len(a) != 10 {
		return JA4Unknown
	}

	transport, version, sni, alpn := a[0], a[1:3], a[3], a[8:10]

	// * QUIC is carried as "q" and is genuinely TLS 1.3; anything outside the known transports is
	// * a grammar we do not recognise rather than a client we can describe.
	switch transport {
	case 't', 'q', 'd':
	default:
		return JA4Unknown
	}

	switch sni {
	case 'i':
		// * No server name. Checked BEFORE ALPN: it is the more surprising of the two and the one
		// * that indicates an edge assumption is wrong, so it must not be masked by no_alpn.
		return JA4NoSNI
	case 'd':
	default:
		return JA4Unknown
	}

	// * "00" is JA4's encoding for "no ALPN advertised", and it is checked before the version
	// * bucket because a handshake with no ALPN is the more specific observation. A browser that
	// * negotiated nothing is a stronger statement than a browser on an old TLS version.
	if alpn == "00" {
		return JA4NoALPN
	}

	switch version {
	case "13":
		return JA4BrowserModern
	case "12", "11", "10", "s3", "s2":
		return JA4BrowserLegacy
	case "00":
		// * Version genuinely unknown to the edge. Not "legacy" — that would assert something the
		// * handshake did not say.
		return JA4Unknown
	}

	// * QUIC always implies TLS 1.3, but the version field is authoritative; an unrecognised
	// * two-character version is a grammar change, not a client we can classify.
	return JA4Unknown
}
