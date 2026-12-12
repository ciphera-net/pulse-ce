package safelog

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

// RequestCause reads the class of a failed request from the error's type, then from the words the test browsers
// write, and the class is all a log line gets. The errors below are the shapes production produces, each naming a
// host the way the real one does.
//
// MUTATION CHECK: drop the *net.DNSError check and Go's own lookup failure reads as other; drop a browser word and its
// case goes red; classify by the text before the type and the DNS timeout reads as a timeout.
func TestRequestCauseReadsTheClassNotTheText(t *testing.T) {
	dnsLookup := &url.Error{Op: "Get", URL: "https://dead.example", Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: "dead.example", IsNotFound: true}}}
	dnsTimeout := &url.Error{Op: "Get", URL: "https://slow-dns.example", Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "i/o timeout", Name: "slow-dns.example", IsTimeout: true}}}
	clientTimeout := &url.Error{Op: "Get", URL: "https://slow.example", Err: context.DeadlineExceeded}
	refused := &url.Error{Op: "Get", URL: "https://closed.example", Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, CauseOther},
		{"Go's lookup of a name that does not exist", dnsLookup, CauseDNS},
		{"a lookup that ran out of time is a lookup", dnsTimeout, CauseDNS},
		{"the client's timeout", clientTimeout, CauseTimeout},
		{"a context that ran out, wrapped", fmt.Errorf("verify: %w", context.DeadlineExceeded), CauseTimeout},
		{"a refused connection", refused, CauseOther},
		{"the runner's own lookup", errors.New("capture: runner returned 400: dns lookup failed for dead.example: ENOTFOUND"), CauseDNS},
		{"the runner's lookup with no record", errors.New("verify: runner returned 400: dns lookup returned no records for dead.example"), CauseDNS},
		{"Chrome's lookup", errors.New("capture: runner returned 502: capture: navigation failed: net::ERR_NAME_NOT_RESOLVED"), CauseDNS},
		{"Chrome's timeout", errors.New("capture: runner returned 502: capture: navigation failed: net::ERR_TIMED_OUT"), CauseTimeout},
		{"Chrome's connection timeout", errors.New("capture: navigation failed: net::ERR_CONNECTION_TIMED_OUT"), CauseTimeout},
		{"the runner's step timeout", errors.New("capture: runner returned 502: navigation exceeded 30000ms"), CauseTimeout},
		{"a certificate", errors.New("capture: runner returned 502: capture: navigation failed: net::ERR_CERT_DATE_INVALID"), CauseOther},
		{"the runner busy", errors.New("capture: runner returned 503: runner busy (1 in flight, max 1)"), CauseOther},
	} {
		if got := RequestCause(tc.err); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
