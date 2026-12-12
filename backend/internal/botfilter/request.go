package botfilter

import (
	_ "embed"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed lists/crawler-patterns.txt
var crawlerPatterns string

//go:embed lists/referrer-spam.txt
var referrerSpam string

//go:embed lists/network-fallback.tsv
var networkFallback string

// automationTokens name automation tools that announce themselves in the user agent. Matched
// case-insensitively. The tracker separately refuses to send anything when navigator.webdriver is
// set, so stealth automation never reaches this check; this is for the honest ones.
var automationTokens = []string{"headlesschrome", "phantomjs", "slimerjs", "htmlunit", "puppeteer", "playwright", "selenium", "cypress/"}

// Request is what the ingest handler knows when an event arrives. Nothing in it is stored by this
// package; the client address in particular is only compared with the network list.
type Request struct {
	UserAgent    string
	ReferrerHost string // the referrer's host, lower case, "" when none
	IP           netip.Addr
	Device       Device
	At           time.Time
}

// Lists holds the data the request rules read. It is safe for concurrent use; the network list can
// be replaced while requests are being judged (SetNetwork).
type Lists struct {
	crawlers *patternSet
	spam     map[string]struct{}
	net      atomic.Pointer[network]
}

// NetworkInfo describes the network list in use, for metrics and the operator page.
type NetworkInfo struct {
	Source  string // "artefact" or "fallback"
	BuiltAt time.Time
	Spans   int
}

// LoadLists builds the request-time lists: the embedded crawler and referrer-spam lists, and the
// network list from networkArtefact. When the artefact is missing or unreadable it falls back to the
// embedded list and returns the error alongside a usable *Lists: a stale network list is a smaller
// lie than an empty one, and the caller reports the error.
func LoadLists(networkArtefact string) (*Lists, error) {
	l := &Lists{spam: map[string]struct{}{}}
	var pats []string
	for _, p := range strings.Split(crawlerPatterns, "\n") {
		if p = strings.TrimSpace(p); p != "" && !strings.HasPrefix(p, "#") {
			pats = append(pats, p)
		}
	}
	ps, err := compilePatterns(pats)
	if err != nil {
		return nil, fmt.Errorf("botfilter: crawler patterns: %w", err)
	}
	l.crawlers = ps
	for _, h := range strings.Split(referrerSpam, "\n") {
		if h = strings.TrimSpace(h); h != "" && !strings.HasPrefix(h, "#") {
			l.spam[strings.ToLower(h)] = struct{}{}
		}
	}

	fallback, err := parseNetwork(strings.NewReader(networkFallback), "fallback")
	if err != nil {
		return nil, fmt.Errorf("botfilter: embedded network list: %w", err)
	}
	l.net.Store(fallback)
	if networkArtefact == "" {
		return l, nil
	}
	if err := l.LoadNetwork(networkArtefact); err != nil {
		return l, err
	}
	return l, nil
}

// LoadNetwork replaces the network list with the artefact at path. On any error the current list
// stays in place.
func (l *Lists) LoadNetwork(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("botfilter: network artefact: %w", err)
	}
	defer f.Close()
	n, err := parseNetwork(f, "artefact")
	if err != nil {
		return fmt.Errorf("botfilter: network artefact %s: %w", path, err)
	}
	if len(n.spans) == 0 {
		return fmt.Errorf("botfilter: network artefact %s has no datacenter ranges; keeping the current list", path)
	}
	l.net.Store(n)
	return nil
}

// Network describes the network list in use.
func (l *Lists) Network() NetworkInfo {
	n := l.net.Load()
	if n == nil {
		return NetworkInfo{}
	}
	return NetworkInfo{Source: n.source, BuiltAt: n.builtAt, Spans: len(n.spans)}
}

// CheckRequest applies the request rules in order (known_bot, automation, datacenter,
// impossible_device) and returns the first that matches, or None.
func (l *Lists) CheckRequest(r Request) Rule {
	if l.KnownBot(r.UserAgent, r.ReferrerHost) {
		return KnownBot
	}
	if Automated(r.UserAgent) {
		return Automation
	}
	if l.Datacenter(r.IP) {
		return Datacenter
	}
	if r.Device.impossible(r.At) {
		return ImpossibleDevice
	}
	return None
}

// KnownBot reports whether the user agent is empty or on the crawler list, or the referrer host (or
// a parent domain of it) is on the referrer-spam list.
func (l *Lists) KnownBot(userAgent, referrerHost string) bool {
	if strings.TrimSpace(userAgent) == "" {
		return true
	}
	if l.crawlers.match(userAgent) {
		return true
	}
	h := strings.TrimSuffix(strings.ToLower(referrerHost), ".")
	for h != "" {
		if _, ok := l.spam[h]; ok {
			return true
		}
		_, rest, ok := strings.Cut(h, ".")
		if !ok || !strings.Contains(rest, ".") {
			break
		}
		h = rest
	}
	return false
}

// Automated reports whether the user agent names an automation tool.
func Automated(userAgent string) bool {
	ua := strings.ToLower(userAgent)
	for _, t := range automationTokens {
		if strings.Contains(ua, t) {
			return true
		}
	}
	return false
}

// Datacenter reports whether the address is in a hosting network.
func (l *Lists) Datacenter(ip netip.Addr) bool {
	return l.net.Load().contains(ip)
}
