package api

import (
	"net/url"
	"strings"
)

// The roots of the anonymous routes whose next path segment is a bearer token, and the request log's redaction of
// them. Split from reports_keys.go on 07-12-2026: the report links are part of the paid editions (Community Edition
// plan, D12), the redaction is not. Every build keeps every root on the list, so a request that names one is redacted
// even on a server that does not serve it.

const (
	// reportPublicPathRoot is where a growth report's link is served (reports_public.go, paid editions).
	reportPublicPathRoot = "/api/v1/public/reports/"
	// installPublicPathRoot is where the removed install page's routes were mounted. The routes are gone, but a link
	// already sent may still be requested, and its next path segment is a token: the root stays on tokenPathRoots so
	// the request log redacts it and the tracer makes no span.
	installPublicPathRoot = "/api/v1/public/install/"
	// wpRequestsPathRoot is where a WordPress connect request is read, previewed, cancelled and approved
	// (wordpress_connect.go). Its next path segment is the request id, which opens the preview and the cancel with no
	// session, and the approval to anyone signed in, for 30 minutes (the security review's S4 and S22).
	wpRequestsPathRoot = wpRequestsPath + "/"
)

// tokenPathRoots are the roots of the anonymous routes whose next path segment is a bearer token: a report link's
// (PULSE-133), a removed install link's (the routes are gone; the root stays for links already sent) and a WordPress
// connect request's id. Whoever holds such a token holds what it opens, so the token
// must not sit in the request log for the retention window, nor travel to the tracer in a span's url.path.
//
// 🔴 A new anonymous route with a token in its path goes on this list in the change that mounts it. The request
// log and the tracer both read the list, and their tests replay every root on it.
var tokenPathRoots = []string{reportPublicPathRoot, installPublicPathRoot, wpRequestsPathRoot}

// tokenRouteWords are the path segments the token routes have AFTER their token: they stay readable in the log.
var tokenRouteWords = map[string]bool{"check": true, "picture": true, "pdf": true, "unlock": true,
	"preview": true, "cancel": true, "approve": true}

// redactTokenPath replaces the token after every one of tokenPathRoots in a request path with [REDACTED], for the
// request log. A path that holds none of them comes back as it is.
//
// 🔴 Every segment after a root goes, up to the next root, except the route words above (the second read of
// 06-12-2026, its finding 3): a client that swaps a route word and the token (/install/picture/<token>), or doubles
// a slash (/install//<token>/picture), puts the token in a later segment, and redacting only the first one left it
// in the log.
//
// 🔴 Every root, wherever it stands and however often. A request for a route that does not exist is logged too,
// and its path can hold a token after a second root, or after the same root twice: redacting the first one found
// and stopping would leave the other in the log.
//
// 🔴 A segment goes whole, up to the next "/". The function is given a PATH, without its query (the loggers split
// that off first, logQueryFor and privacyLogPath), so a "?" in it is part of the path: a client sent it
// percent-encoded, and what stands after it can be the token.
func redactTokenPath(path string) string {
	const redacted = "[REDACTED]"
	// nextRoot is where the first root at or after from stands, and which one; -1 when none.
	nextRoot := func(from int) (int, string) {
		at, root := -1, ""
		for _, r := range tokenPathRoots {
			if i := strings.Index(path[from:], r); i >= 0 && (at < 0 || from+i < at) {
				at, root = from+i, r
			}
		}
		return at, root
	}
	for from := 0; from < len(path); {
		at, root := nextRoot(from)
		if at < 0 {
			break
		}
		start := at + len(root)
		// The region this root governs ends where the next root begins, or at the end of the path.
		end := len(path)
		if next, _ := nextRoot(start); next >= 0 {
			end = next
		}
		segs := strings.Split(path[start:end], "/")
		for k, seg := range segs {
			// The first segment is the token's place: it goes whatever it holds (an empty one too). A later one goes
			// unless it is a route word or empty.
			if k == 0 || (seg != "" && !tokenRouteWords[seg]) {
				segs[k] = redacted
			}
		}
		region := strings.Join(segs, "/")
		path = path[:start] + region + path[end:]
		from = start + len(region)
	}
	return path
}

// IsTokenPublicPath reports whether a request path holds one of the roots whose next segment is a bearer token
// (tokenPathRoots), wherever in the path it stands, as redactTokenPath reads it. The tracer uses it to leave these
// requests out of spans altogether, and the request log to leave their queries out.
func IsTokenPublicPath(path string) bool {
	for _, root := range tokenPathRoots {
		if strings.Contains(path, root) {
			return true
		}
	}
	return false
}

// tokenRouteQueryRedacted is all a log line carries of the query of a request that names a token root.
const tokenRouteQueryRedacted = "[REDACTED]"

// namesTokenRoot reports whether a request names one of tokenPathRoots, in its path or anywhere in its query (as
// it was sent, or percent-decoded once). The request log then carries NOTHING of that query, not even its
// parameters' names (logQueryFor).
//
// 🔴 Why none of it, where every other redacted surface keeps the names. On these routes the secret is the token
// itself, and a client that puts it in the query by mistake can write it as a value (`?token=<token>`), as a
// parameter with no value at all (`?<token>`), or as a name. Only dropping the whole query covers all three. The
// install page's routes read no query; the report read takes a print key as `?pk=`, itself a credential. And a
// request to another route that carries a token route's address in its query (`?next=/api/v1/public/install/…`)
// would otherwise have the token logged with that address.
func namesTokenRoot(urlPath, rawQuery string) bool {
	if IsTokenPublicPath(urlPath) || IsTokenPublicPath(rawQuery) {
		return true
	}
	decoded, err := url.QueryUnescape(rawQuery)
	return err == nil && IsTokenPublicPath(decoded)
}
