package api

import (
	"log/slog"
	"sync"
	"time"
)

// * unknownDomainLog says in the log that ingest refuses events because no site is registered under their domain or
// * its www twin (CreateEventHandler's 404), so a mismatch shows without a customer asking. Before 06-11-2026 such a
// * refusal left no trace but an access-log status, and a site losing every event to one looked exactly like a site
// * that had never installed the tag (an internal note).
// *
// * 🔴 It names no address (R90, 10-12-2026). Until then each line carried the claimed domain and the page's host, and
// * that is a site's address, often a customer's, in a log kept for days. Now it counts: per replica and window, one
// * line at the window's first refusal, and, when the next window opens, one line with how many events the window
// * refused and how many distinct domains they claimed (counted up to `max`; past it the count is a floor, and the line
// * says so). The domains are held in memory for that count only, and dropped with the window. The rate is
// * pulse_ingest_unknown_domain_events_total. Find the lines in Loki with |= "no site is registered under".
var unknownDomainLog = newUnknownDomainLogger(10*time.Minute, 50)

type unknownDomainLogger struct {
	window time.Duration
	max    int
	now    func() time.Time
	logger func() *slog.Logger

	mu     sync.Mutex
	start  time.Time
	events int
	seen   map[string]struct{}
	// beyond: a domain arrived that `seen` had no room for, so the window's distinct count is a floor.
	beyond bool
}

func newUnknownDomainLogger(window time.Duration, max int) *unknownDomainLogger {
	return &unknownDomainLogger{window: window, max: max, now: time.Now, logger: slog.Default, seen: map[string]struct{}{}}
}

// * unknownDomainWindow is what one window counted.
type unknownDomainWindow struct {
	events, domains int
	beyond          bool
}

// * note records one refused event; domain is the claim. It is counted, never logged.
func (l *unknownDomainLogger) note(domain string) {
	now := l.now()

	l.mu.Lock()
	var closed unknownDomainWindow
	if l.start.IsZero() || now.Sub(l.start) >= l.window {
		closed = unknownDomainWindow{events: l.events, domains: len(l.seen), beyond: l.beyond}
		l.start, l.events, l.seen, l.beyond = now, 0, map[string]struct{}{}, false
	}
	l.events++
	first := l.events == 1
	if _, seen := l.seen[domain]; !seen {
		if len(l.seen) < l.max {
			l.seen[domain] = struct{}{}
		} else {
			l.beyond = true
		}
	}
	l.mu.Unlock()

	log := l.logger()
	if closed.events > 0 {
		log.Warn("ingest refused events in the last window: no site is registered under their domains or their www twins",
			"refused_events", closed.events, "distinct_domains", closed.domains, "distinct_domains_at_least", closed.beyond,
			"window", l.window.String())
	}
	if first {
		log.Warn("ingest refused an event: no site is registered under its domain or its www twin",
			"window", l.window.String())
	}
}
