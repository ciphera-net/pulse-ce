package matomo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"code.dny.dev/ssrf"

	"github.com/ciphera/pulse-backend/internal/safehttp"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

const (
	// connectTimeout bounds each call the connect form waits on (M10-b).
	connectTimeout = 10 * time.Second
	// versionBodyCap: the version probe's answer is a few bytes; 1 MiB only guards against a server that
	// is not Matomo answering with a large page.
	versionBodyCap = 1 << 20
	// reportBodyCap is the design's cap on every response from a source (§3.3 step 3), reused because
	// what a customer's server sends is the customer's to shape.
	reportBodyCap = 32 << 20
	// reportTimeout and reportHeaderTimeout bound a report call, which may make the customer's Matomo
	// archive a month it never archived before (M10-l) — computed in full BEFORE it sends a header, so
	// safehttp's 5 s default header wait would cut off every cold month. Both sit under the worker's
	// 2-minute step budget, which bounds a whole step.
	reportTimeout       = 100 * time.Second
	reportHeaderTimeout = 90 * time.Second
	// messageCap bounds a Matomo message Pulse keeps (a detail shown to the customer, a log line).
	messageCap = 200
)

// httpClientFunc builds the guarded client for one kind of call. Production is safehttp's, with no
// loosening option; tests in this package swap it to reach an httptest server.
type httpClientFunc func(timeout, headerTimeout time.Duration) *http.Client

func productionClient(timeout, headerTimeout time.Duration) *http.Client {
	return safehttp.NewClientWithHeaderTimeout(timeout, headerTimeout)
}

// instance is one customer Matomo: its base URL (https, normalised), the token, and the clients.
type instance struct {
	base   string
	token  []byte
	client httpClientFunc
}

// Errors a call ends in, classified by what reached Pulse — never by Matomo's message text, which is
// translated into the token owner's language.
var (
	// errTooLarge: the answer passed its cap. Never parsed: a prefix of JSON is not the report.
	errTooLarge = errors.New("the response is larger than Pulse reads")
	// errRedirected: a token-bearing call was answered with a redirect. It is never followed: a
	// 307/308 would re-send the body, which carries the token, to wherever the server pointed.
	errRedirected = errors.New("the server answered an API call with a redirect")
)

// statusError is an HTTP answer that is not a usable 200: its status, and Matomo's own message when
// the body was Matomo's error shape.
type statusError struct {
	status     int
	message    string
	envelope   bool
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	if e.envelope {
		return fmt.Sprintf("matomo answered %d: %s", e.status, e.message)
	}
	return fmt.Sprintf("matomo answered %d", e.status)
}

// transportError is a call that got no answer: the guard refused the address, DNS, TLS, a timeout.
type transportError struct{ err error }

func (e *transportError) Error() string { return "matomo could not be reached: " + e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

// cleanMessage is a message from the customer's server made safe to keep: cleaned of control,
// invisible and markup characters and cut short. It names no secret of Pulse's: the token is never in
// a URL Pulse sends, and Matomo's refusals do not echo it (verified on 5.14.0's four error shapes).
func cleanMessage(s string) string {
	return textclean.TruncateBytes(textclean.Clean(s), messageCap)
}

// probeVersion is the unauthenticated GET of API.getMatomoVersion (M10-b step 2). It follows safehttp's
// redirect policy — every hop re-checked by the guard — because it carries nothing secret. It returns
// the version, "" when Matomo answered but would not say (a default install refuses anonymous callers
// with 401 and its error shape, measured on 5.14.0), and the URL that answered, which differs from the
// probe's when the server redirected it.
func (in *instance) probeVersion(ctx context.Context) (version string, answeredAt *url.URL, err error) {
	q := url.Values{"module": {"API"}, "method": {"API.getMatomoVersion"}, "format": {"JSON"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.base+"/index.php?"+q.Encode(), nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := in.client(connectTimeout, 0).Do(req)
	if err != nil {
		return "", nil, &transportError{err}
	}
	defer resp.Body.Close()
	body, err := readCapped(resp.Body, versionBodyCap)
	if err != nil {
		return "", nil, err
	}
	answeredAt = resp.Request.URL
	switch resp.StatusCode {
	case http.StatusOK:
		var v versionAnswer
		if json.Unmarshal(body, &v) != nil || v.Value == nil || !isVersion(*v.Value) {
			return "", answeredAt, errNotMatomo
		}
		return *v.Value, answeredAt, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		if _, ok := asErrorEnvelope(body); ok {
			return "", answeredAt, nil
		}
	}
	return "", answeredAt, errNotMatomo
}

// errNotMatomo: the address answered, but not as Matomo does.
var errNotMatomo = errors.New("the address does not answer as Matomo does")

// isVersion is a version string as Matomo writes one: "5.14.0", "4.16.1-b2", "5.0.0-rc3".
func isVersion(v string) bool {
	if len(v) == 0 || len(v) > 32 {
		return false
	}
	main, _, _ := strings.Cut(v, "-")
	parts := strings.Split(main, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if _, err := strconv.ParseUint(p, 10, 16); err != nil {
			return false
		}
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

// post is one token-bearing API call: module=API, format=JSON and the token in the POST body with the
// call's own fields — never in the URL, where the customer's access log or a proxy in front of their
// Matomo would keep it (M10-e), and never followed through a redirect. It returns the body of a 200
// that is not Matomo's error shape; anything else is a *statusError, a *transportError, errTooLarge or
// errRedirected.
func (in *instance) post(ctx context.Context, fields url.Values, timeout, headerTimeout time.Duration, cap int64) ([]byte, error) {
	return in.postOrdered(ctx, fields, nil, timeout, headerTimeout, cap)
}

// postOrdered is post with a bulk call's nested URLs appended AFTER the other fields, in their order,
// as urls[0], urls[1], ….
//
// 🔴 THE ORDER OF THE BODY IS THE ORDER OF THE ANSWER. PHP builds $_POST['urls'] in the order the
// pairs arrive, whatever their indexes say, and API.getBulkRequest answers in that order. url.Values
// sorts its keys, which puts urls[10]…urls[17] before urls[2]: the answer to getOsVersions came back
// where Actions.get's belongs (measured live on 5.14.0, 27-09-2026). So the nested URLs are never in
// the url.Values.
func (in *instance) postOrdered(ctx context.Context, fields url.Values, nested []string, timeout, headerTimeout time.Duration, cap int64) ([]byte, error) {
	form := url.Values{}
	for k, v := range fields {
		form[k] = v
	}
	form.Set("module", "API")
	form.Set("format", "JSON")
	form.Set("token_auth", string(in.token))
	var encoded strings.Builder
	encoded.WriteString(form.Encode())
	for i, u := range nested {
		encoded.WriteString("&" + url.QueryEscape("urls["+strconv.Itoa(i)+"]") + "=" + url.QueryEscape(u))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, in.base+"/index.php", strings.NewReader(encoded.String()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	c := in.client(timeout, headerTimeout)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errRedirected }
	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, errRedirected) {
			return nil, errRedirected
		}
		return nil, &transportError{err}
	}
	defer resp.Body.Close()
	body, err := readCapped(resp.Body, cap)
	if err != nil {
		return nil, err
	}
	msg, envelope := asErrorEnvelope(body)
	if resp.StatusCode == http.StatusOK && !envelope {
		return body, nil
	}
	se := &statusError{status: resp.StatusCode, envelope: envelope, message: cleanMessage(msg)}
	if resp.StatusCode == http.StatusTooManyRequests {
		if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && secs > 0 {
			se.retryAfter = time.Duration(secs) * time.Second
		}
	}
	return nil, se
}

// readCapped reads at most cap bytes; more is errTooLarge, however the server declared its length.
func readCapped(r io.Reader, cap int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, cap+1))
	if err != nil {
		return nil, &transportError{err}
	}
	if int64(len(body)) > cap {
		return nil, errTooLarge
	}
	return body, nil
}

// ssrfRefusal names the guard's refusal inside a call's error: "private" for an address outside the
// public internet, "port" for a port other than 80 and 443, "" when the guard did not refuse.
func ssrfRefusal(err error) string {
	switch {
	case errors.Is(err, ssrf.ErrProhibitedPort):
		return "port"
	case errors.Is(err, ssrf.ErrProhibitedIP), errors.Is(err, ssrf.ErrProhibitedNetwork), errors.Is(err, ssrf.ErrInvalidHostPort):
		return "private"
	}
	return ""
}

// isTokenRefusal reports a call Matomo refused for the token: the token is invalid, expired or
// deleted, or can no longer see the site. Classified by status, which does not change with the token
// owner's language: a 401 whatever its body — 5.14.0 answers a bad token with its JSON error shape,
// the public demo's 5.13.0 with an HTML error page, both 401 (measured 27-09-2026) — and a 403 only in
// Matomo's own error shape, since a firewall in front of the instance answers 403 too. The message is
// Matomo's own, for the customer's "Details", only when it came in that shape.
func isTokenRefusal(err error) (string, bool) {
	var se *statusError
	if !errors.As(err, &se) {
		return "", false
	}
	if se.status == http.StatusUnauthorized || se.status == http.StatusForbidden && se.envelope {
		return se.message, true
	}
	return "", false
}

// jsonArray reports whether body is a JSON array.
func jsonArray(body []byte) bool {
	t := bytes.TrimSpace(body)
	return len(t) > 0 && t[0] == '['
}
