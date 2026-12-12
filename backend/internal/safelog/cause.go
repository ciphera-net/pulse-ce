package safelog

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
)

// The classes a log line carries in the place of a failed request's error when that error's text names a site's
// address (R90, 10-12-2026). A failed lookup's text names the host, a test browser's error names the page, a probe's
// names the URL it asked: the class says what went wrong and nothing of where.
const (
	// CauseDNS: the site's name did not resolve (no such host, no record, the lookup itself failed).
	CauseDNS = "dns"
	// CauseTimeout: the request, or the page in the test browser, ran out of time.
	CauseTimeout = "timeout"
	// CauseStatus: the site answered, with an HTTP status the check does not accept. Set by a caller that holds the
	// status (an error alone never says the site answered).
	CauseStatus = "status"
	// CauseOther: anything else (a refused connection, a certificate, the test browser itself).
	CauseOther = "other"
)

// browserTimeout is how the test browsers (runner/) word a page or a step that ran out of time:
// "navigation exceeded 30000ms".
var browserTimeout = regexp.MustCompile(`exceeded \d+ ?ms`)

// RequestCause is the class of a failed request to a site (CauseDNS, CauseTimeout or CauseOther), read from err and
// never written out with it. Typed errors first (a *net.DNSError anywhere in the chain, a timeout), then the words the
// test browsers write into the error they answer with ("dns lookup failed for <host>: ENOTFOUND",
// "net::ERR_NAME_NOT_RESOLVED", "net::ERR_TIMED_OUT", "exceeded 45000ms"). nil is CauseOther.
func RequestCause(err error) string {
	if err == nil {
		return CauseOther
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return CauseDNS
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return CauseTimeout
	}
	text := strings.ToLower(err.Error())
	for _, word := range []string{"dns lookup", "no such host", "err_name_not_resolved", "err_name_resolution_failed", "enotfound", "eai_again"} {
		if strings.Contains(text, word) {
			return CauseDNS
		}
	}
	for _, word := range []string{"timeout", "timed out", "timed_out", "deadline exceeded"} {
		if strings.Contains(text, word) {
			return CauseTimeout
		}
	}
	if browserTimeout.MatchString(text) {
		return CauseTimeout
	}
	return CauseOther
}
