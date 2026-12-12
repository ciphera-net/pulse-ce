// Package sitescan is the server half of the cookie and tracker scanner and the analytics detector
// (pulse.ciphera.net/tools, 18-11-2026): what a visitor may ask us to scan, the client of the scan
// runner, and the classifier that turns the runner's evidence into an answer.
//
// Design: an internal note
// Review: an internal note (T1, T2, T11, T12; C3, C10).
//
// 🔴 The checks in this file give a quick, clear answer. They are not the control: DNS can answer
// differently when Chrome resolves the name a moment later, and a redirect or a script can send
// Chrome anywhere. The scan runner's egress NetworkPolicy is what holds (review T1, T2).
package sitescan

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"code.dny.dev/ssrf"
	"golang.org/x/net/idna"
)

// Errors a visitor can be told about. Each maps to a code the website turns into a sentence.
var (
	// ErrNotAHost: the input names no scannable host (empty, an IP address, a single label, too long,
	// characters a host cannot hold).
	ErrNotAHost = errors.New("not a host")
	// ErrNotPublic: an internal name, or a name that resolves to an address that is not public.
	ErrNotPublic = errors.New("not a public site")
	// ErrNoSuchSite: the name does not resolve.
	ErrNoSuchSite = errors.New("no such site")
)

// MaxInputLength bounds what a visitor may type before anything is parsed.
const MaxInputLength = 300

// internalSuffixes are names that never reach the public internet. Site registration refuses the same
// list: it reads a typed address through SiteHost.
var internalSuffixes = []string{
	".localhost", ".local", ".internal", ".corp", ".lan", ".home", ".intranet", ".test", ".example", ".invalid",
	".home.arpa", ".svc", ".cluster.local", ".onion",
}

// NormalizeHost turns what a visitor typed ("Example.com", "https://www.example.com/page?x=1",
// "www.exämple.de") into the lower-case ASCII host we scan, or ErrNotAHost or ErrNotPublic. Only
// the host survives: a path, a query, a port and user information are dropped here, so a pasted link
// carrying a token never reaches the cache, the logs or the runner (design §2).
func NormalizeHost(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" || len(s) > MaxInputLength {
		return "", ErrNotAHost
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", ErrNotAHost
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", ErrNotAHost
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", ErrNotAHost
	}
	// An address is never scanned: a site is a name (the runner refuses literals too).
	if _, err := netip.ParseAddr(host); err == nil {
		return "", ErrNotAHost
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", ErrNotAHost
	}
	if len(ascii) > 253 || !strings.Contains(ascii, ".") {
		return "", ErrNotAHost
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > 63 {
			return "", ErrNotAHost
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", ErrNotAHost
			}
		}
	}
	// A browser reads a host whose last label is a number ("127.1", "0x7f.1") as an IPv4 address
	// (the URL standard's ends-in-a-number rule), so such a name would reach an address unchecked.
	// No top-level domain is numeric.
	labels := strings.Split(ascii, ".")
	if last := labels[len(labels)-1]; isNumericLabel(last) {
		return "", ErrNotAHost
	}
	if ascii == "localhost" {
		return "", ErrNotPublic
	}
	for _, suffix := range internalSuffixes {
		if strings.HasSuffix(ascii, suffix) {
			return "", ErrNotPublic
		}
	}
	return ascii, nil
}

// SiteHost is the address a site is registered under: NormalizeHost's host without one leading "www.".
// Every door that takes a site's address from a person reads it through this one function (the sign-up
// page's look-up, the app's look-up, site registration), so the same typed text names the same site at
// each of them (an internal note, 3.1). What it returns holds only
// a to z, 0 to 9, hyphens and dots, which is what makes it safe to write into the install snippet's
// attribute.
func SiteHost(input string) (string, error) {
	host, err := NormalizeHost(input)
	if err != nil {
		return "", err
	}
	return WithoutWWW(host), nil
}

// WithoutWWW drops one leading "www." when a host with a dot is left: Pulse registers example.com for
// what a person types as www.example.com, and the tracker reports a page's host the same way.
func WithoutWWW(host string) string {
	if rest, ok := strings.CutPrefix(host, "www."); ok && strings.Contains(rest, ".") {
		return rest
	}
	return host
}

// Twin is a site's other spelling: "www." taken off an address that starts with it, or put in front of one that does
// not. The site look-up, the install look, the install check, the daily picture and the speed checks open it when the
// address itself gives no answer (a site that answers only on www., or only without it); the address Pulse stores stays
// the one the person typed.
func Twin(host string) string {
	if bare := WithoutWWW(host); bare != host {
		return bare
	}
	return "www." + host
}

// Resolver is the lookup CheckPublic uses: net.DefaultResolver in production, a stub in tests.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// guardian is code.dny.dev/ssrf's default policy: public unicast addresses only (the package
// internal/safehttp dials through), which covers every special-purpose range the review names.
var guardian = ssrf.New(ssrf.WithAnyPort())

// CheckPublic resolves host and requires EVERY answer to be public: one private address in a set is
// enough for Chrome to reach it, so "any public answer" would not be a check.
func CheckPublic(ctx context.Context, r Resolver, host string) error {
	addrs, err := r.LookupNetIP(ctx, "ip", host)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return ErrNoSuchSite
		}
		return fmt.Errorf("sitescan: resolving %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return ErrNoSuchSite
	}
	for _, a := range addrs {
		if err := guardian.SafeAddr(a.Unmap()); err != nil {
			return ErrNotPublic
		}
	}
	return nil
}

// isNumericLabel is the URL standard's "ends in a number" test for one label: decimal digits, or
// 0x followed by hex digits.
func isNumericLabel(label string) bool {
	if strings.HasPrefix(label, "0x") {
		for _, r := range label[2:] {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				return false
			}
		}
		return true
	}
	if label == "" {
		return false
	}
	for _, r := range label {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// TargetURL is the one address the runner is given for host (it accepts nothing else).
func TargetURL(host string) string { return "https://" + host + "/" }
