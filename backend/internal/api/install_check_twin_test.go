package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/installcheck"
)

// urlChecker answers each URL from its own entry and records the URLs it was asked, in order.
type urlChecker struct {
	mu      sync.Mutex
	answers map[string]struct {
		raw json.RawMessage
		err error
	}
	urls []string
}

func (f *urlChecker) Verify(_ context.Context, u string) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.urls = append(f.urls, u)
	a, ok := f.answers[u]
	if !ok {
		return nil, errors.New("verify: the test did not expect " + u)
	}
	return a.raw, a.err
}

// TestTheInstallCheckOfASiteOnlyOnWWW (R90, 10-12-2026): when the address gives no answer at all (no name, no
// connection, no TLS session, in the evidence or in an older runner's refusal), the check opens its twin and judges the
// twin's evidence when the twin answered; a page that answered with an error status is judged as it is and the twin is
// never asked; a twin that gives no answer either leaves the address's own result. The state's host stays the site's
// address.
//
// MUTATION CHECK: drop the twin from runInstallCheck and the first three cases fail on the page; try the twin on an
// error status and the 404 case asks for it; read an older runner's refusal as an answer and its case stays failed.
func TestTheInstallCheckOfASiteOnlyOnWWW(t *testing.T) {
	read := func(name string) json.RawMessage {
		t.Helper()
		b, err := os.ReadFile("../installcheck/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	pass, unreachable := read("pass.json"), read("unreachable.json")
	notFound := json.RawMessage(`{"page":{"status":404,"ms":120,"error":null},"scripts":[],"sends":[],"read":null}`)
	refusedCert := json.RawMessage(`{"page":{"status":0,"ms":null,"error":"net::ERR_CERT_COMMON_NAME_INVALID"},"scripts":[],"sends":[],"read":null}`)
	type answer = struct {
		raw json.RawMessage
		err error
	}
	const bare, www = "https://ciphera.net", "https://www.ciphera.net"
	for _, tc := range []struct {
		name      string
		domain    string
		answers   map[string]answer
		passed    bool
		pageCause string
		twinAsked bool
	}{
		{"no name, the twin answers", "ciphera.net", map[string]answer{bare: {raw: unreachable}, www: {raw: pass}}, true, "", true},
		{"a certificate for the twin alone", "ciphera.net", map[string]answer{bare: {raw: refusedCert}, www: {raw: pass}}, true, "", true},
		{"an older runner's refusal", "ciphera.net", map[string]answer{bare: {err: errors.New("verify: runner returned 400: dns lookup failed for ciphera.net: ENOTFOUND")}, www: {raw: pass}}, true, "", true},
		{"registered with www., answers without", "www.ciphera.net", map[string]answer{www: {raw: unreachable}, bare: {raw: pass}}, true, "", true},
		{"an error status is an answer", "ciphera.net", map[string]answer{bare: {raw: notFound}}, false, installcheck.CauseHTTPStatus, false},
		{"the twin gives none either", "ciphera.net", map[string]answer{bare: {raw: unreachable}, www: {raw: unreachable}}, false, installcheck.CauseUnreachable, true},
	} {
		f := &urlChecker{answers: tc.answers}
		st := runInstallCheck(context.Background(), f, icSiteID, tc.domain, "", time.Now().UTC())
		if st.Status != "done" || st.Passed == nil || *st.Passed != tc.passed {
			t.Errorf("%s: status %q passed %v, want done and %v (asked %v)", tc.name, st.Status, st.Passed, tc.passed, f.urls)
			continue
		}
		if tc.pageCause != "" && (len(st.Steps) == 0 || st.Steps[0].Cause != tc.pageCause) {
			t.Errorf("%s: page step %+v, want cause %s", tc.name, st.Steps, tc.pageCause)
		}
		if got := len(f.urls) == 2; got != tc.twinAsked {
			t.Errorf("%s: asked %v, want the twin asked %v", tc.name, f.urls, tc.twinAsked)
		}
		if st.Host != tc.domain {
			t.Errorf("%s: host %q, want the site's address %q", tc.name, st.Host, tc.domain)
		}
	}
}
