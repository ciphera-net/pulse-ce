// Package matomo is the Matomo adapter (PULSE-117, M10; design
// an internal note §3.12m10, amended by §3.12c): a pasted
// token_auth and the customer's own Matomo address, reached through internal/safehttp only.
//
// Connect checks the address and the token before anything is stored; ListProperties is the picker;
// Plan finds the first day with data and cuts the range into calendar months; FetchStep reads a
// month's eighteen reports in one bulk call and maps them through the same server pipeline an upload's
// rows pass (internal/dataimport/upload); Revoke is a no-op, because Matomo cannot revoke a token over
// its API.
//
// 🔴 EVERY OUTBOUND REQUEST GOES THROUGH internal/safehttp, WITH NO LOOSENING OPTION (M10-b, design
// §3.12 rule 1): the address is the customer's, so the dial-time guard is what keeps a Matomo "at"
// 169.254.169.254 or 10.0.0.1 from being fetched. The token travels in the POST body and nowhere else,
// and a token-bearing call never follows a redirect.
package matomo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/textclean"
)

// The connect form's codes (§3.12m10 "Error codes this source adds"). Stable: the frontend maps each
// to a sentence.
const (
	CodeBadURL         = "bad_url"
	CodeNotMatomo      = "matomo_not_matomo"
	CodePrivateAddress = "matomo_private_address"
	CodeBadPort        = "matomo_bad_port"
	CodeBadToken       = "matomo_bad_token"
	// CodeBadSourceTimezone: the Matomo site's timezone is a manual UTC offset that is not a whole
	// hour ("UTC+5.5"), which no IANA zone spells. Shared with the upload path's code.
	CodeBadSourceTimezone = "bad_source_timezone"
)

// Report is the one report name a Matomo plan step carries: every step reads all eighteen shapes.
const Report = "bulk"

// Flags a step raises (sticky, recorded under Report).
const (
	// FlagOtherRow: an archive-cap summary row ("Others") was imported as the (other) row.
	FlagOtherRow = "other_row"
	// FlagBotRow: rows Matomo marked as bots were left out of the OS breakdown.
	FlagBotRow = "bot_row"
	// FlagVisitorsAreVisits: the instance reports no day-level unique visitors, so visitors are visits.
	FlagVisitorsAreVisits = "visitors_are_visits"
)

// SiteReader is what FetchStep reads about the Pulse site it imports into: its collection settings,
// page rules and history window, and the day Pulse's own measurement starts. *database.Client is one.
type SiteReader interface {
	GetSiteByID(ctx context.Context, siteID string) (*database.Site, error)
	FirstCountedPageviewAt(ctx context.Context, siteID string) (*time.Time, error)
}

// Adapter is the Matomo source. Register it in the pull-adapter registry at boot, whatever the flags
// say: the worker needs it to finish a Matomo import and the revoker to settle its credential.
type Adapter struct {
	sites  SiteReader
	client httpClientFunc
	now    func() time.Time
}

// New returns the Matomo adapter.
func New(sites SiteReader) *Adapter {
	return &Adapter{sites: sites, client: productionClient, now: time.Now}
}

var (
	_ dataimport.Adapter        = (*Adapter)(nil)
	_ dataimport.KeyConnector   = (*Adapter)(nil)
	_ dataimport.PropertyLister = (*Adapter)(nil)
	_ dataimport.Unrevocable    = (*Adapter)(nil)
)

// Source implements dataimport.Adapter.
func (a *Adapter) Source() string { return sourceid.Matomo }

// Kind implements dataimport.Adapter.
func (a *Adapter) Kind() dataimport.Kind { return dataimport.KindAPIKey }

// options is what a Matomo import keeps in data_imports.source_options: not secret, so not in the
// sealed credential (M10-b step 4).
type options struct {
	BaseURL       string `json:"base_url"`
	MatomoVersion string `json:"matomo_version"`
}

// NormaliseBaseURL is the address a customer typed as Pulse stores and calls it: https only (the token
// travels to it), no credentials, no query or fragment, a trailing "/index.php" and slashes removed,
// the host lower-cased. A port is kept for the dial-time guard to refuse. Anything else is bad_url.
func NormaliseBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.Hostname() == "" {
		return "", dataimport.Terminal(CodeBadURL, errors.New("the address is not an https:// URL"))
	}
	if u.User != nil {
		return "", dataimport.Terminal(CodeBadURL, errors.New("the address carries credentials"))
	}
	if strings.ContainsAny(u.Host, " \t\r\n") {
		return "", dataimport.Terminal(CodeBadURL, errors.New("the address has a space in its host"))
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	path = strings.TrimSuffix(path, "/index.php")
	path = strings.TrimRight(path, "/")
	return "https://" + strings.ToLower(u.Host) + path, nil
}

// instanceFor is the customer's Matomo an import reaches, from its options and credential.
func (a *Adapter) instanceFor(job dataimport.Job) (*instance, error) {
	var o options
	if err := json.Unmarshal(job.Options, &o); err != nil || o.BaseURL == "" {
		return nil, errors.New("the import has no Matomo address in its source options")
	}
	base, err := NormaliseBaseURL(o.BaseURL)
	if err != nil {
		return nil, err
	}
	if len(job.Credential) == 0 {
		return nil, dataimport.Terminal(dataimport.CodeReconnectRequired, errors.New("no token"))
	}
	return &instance{base: base, token: job.Credential, client: a.client}, nil
}

// Connect implements dataimport.KeyConnector (M10-b), in its order: the address must be https; the
// unauthenticated version probe must find Matomo there — the dial-time guard refusing a private,
// loopback, CGNAT or link-local address or a port other than 80/443 on the way, at every redirect hop;
// the token must list at least one site. Every failure is a *dataimport.TerminalError naming what the
// customer must fix. Nothing is stored here.
func (a *Adapter) Connect(ctx context.Context, baseURL string, key []byte) (*dataimport.KeyConnection, error) {
	base, err := NormaliseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(key))
	if token == "" {
		return nil, dataimport.Terminal(CodeBadToken, errors.New("no token was given"))
	}
	in := &instance{base: base, token: []byte(token), client: a.client}

	version, answeredAt, err := in.probeVersion(ctx)
	if err != nil {
		return nil, connectFailure(err)
	}
	// * A server that redirected the probe is answering somewhere else. The token goes only to the
	// * address that answered as Matomo, and only when it is https and still Matomo's API entry point.
	if answeredAt != nil {
		if adopted, ok := adoptRedirect(base, answeredAt); ok {
			in.base = adopted
		} else {
			return nil, dataimport.Terminal(CodeNotMatomo, errors.New("the address redirects away from Matomo's API"))
		}
	}

	sites, err := in.listSites(ctx, connectTimeout, 0)
	if err != nil {
		if msg, ok := isTokenRefusal(err); ok {
			if msg == "" {
				return nil, dataimport.Terminal(CodeBadToken, err)
			}
			return nil, dataimport.Terminal(CodeBadToken, &dataimport.SourceDetail{Text: msg})
		}
		switch ssrfRefusal(err) {
		case "private":
			// * The name answered publicly for the probe and privately now: a rebinding, refused.
			return nil, dataimport.Terminal(CodePrivateAddress, err)
		case "port":
			return nil, dataimport.Terminal(CodeBadPort, err)
		}
		if errors.Is(err, errRedirected) {
			return nil, dataimport.Terminal(CodeNotMatomo, err)
		}
		// * Matomo answered the probe, so a failure now — a timeout, a 5xx, an answer that is not the
		// * site list — is Matomo unavailable, not Matomo absent.
		return nil, dataimport.Terminal(dataimport.CodeSourceUnavailable, err)
	}
	if len(sites) == 0 {
		return nil, dataimport.Terminal(dataimport.CodeNoProperties, errors.New("the token can see no site"))
	}
	if version == "" {
		// * Best effort: a default install hides the version from an anonymous caller.
		if body, err := in.post(ctx, url.Values{"method": {"API.getMatomoVersion"}}, connectTimeout, 0, versionBodyCap); err == nil {
			var v versionAnswer
			if json.Unmarshal(body, &v) == nil && v.Value != nil && isVersion(*v.Value) {
				version = *v.Value
			}
		}
	}
	opts, err := json.Marshal(options{BaseURL: in.base, MatomoVersion: version})
	if err != nil {
		return nil, err
	}
	return &dataimport.KeyConnection{Options: opts, Properties: sites}, nil
}

// adoptRedirect is the base URL a redirected probe answered at, when it is still https, still the
// version call, and still Matomo's index.php: a host that moved (example.com → www.example.com) keeps
// working, and anything else is not Matomo's API. answeredAt == the probe's own URL is not a redirect.
func adoptRedirect(base string, answeredAt *url.URL) (string, bool) {
	if answeredAt.Scheme != "https" || answeredAt.Query().Get("method") != "API.getMatomoVersion" ||
		!strings.HasSuffix(answeredAt.EscapedPath(), "/index.php") || answeredAt.User != nil {
		return "", false
	}
	adopted := "https://" + strings.ToLower(answeredAt.Host) + strings.TrimSuffix(answeredAt.EscapedPath(), "/index.php")
	if adopted == base {
		return base, true
	}
	normalised, err := NormaliseBaseURL(adopted)
	return normalised, err == nil
}

// connectFailure is the connect form's code for a call that failed before the token was judged.
func connectFailure(err error) error {
	var te *transportError
	switch {
	case ssrfRefusal(err) == "private":
		return dataimport.Terminal(CodePrivateAddress, err)
	case ssrfRefusal(err) == "port":
		return dataimport.Terminal(CodeBadPort, err)
	case errors.Is(err, errNotMatomo), errors.Is(err, errRedirected), errors.Is(err, errTooLarge),
		errors.As(err, &te):
		// * An address that does not answer — no such host, a refused connection, a certificate that
		// * does not verify, a redirect loop — is, to the customer, an address Matomo is not at.
		return dataimport.Terminal(CodeNotMatomo, err)
	}
	return dataimport.Terminal(dataimport.CodeSourceUnavailable, err)
}

// listSites is SitesManager.getSitesWithAtLeastViewAccess: every site the token can see, with what the
// picker needs, in one call (M10-c).
func (in *instance) listSites(ctx context.Context, timeout, headerTimeout time.Duration) ([]dataimport.Property, error) {
	body, err := in.post(ctx, url.Values{"method": {"SitesManager.getSitesWithAtLeastViewAccess"}}, timeout, headerTimeout, reportBodyCap)
	if err != nil {
		return nil, err
	}
	var rows []siteRow
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("the site list is not what Matomo answers: %w", err)
	}
	out := make([]dataimport.Property, 0, len(rows))
	for _, r := range rows {
		out = append(out, dataimport.Property{
			ID:       strconv.FormatInt(int64(r.IDSite), 10),
			Name:     textclean.Clean(r.Name.str()),
			URL:      textclean.Clean(r.MainURL.str()),
			Timezone: strings.TrimSpace(r.Timezone.str()),
		})
	}
	return out, nil
}

// ListProperties implements dataimport.PropertyLister: the sites the stored token can see now.
func (a *Adapter) ListProperties(ctx context.Context, job dataimport.Job) ([]dataimport.Property, error) {
	in, err := a.instanceFor(job)
	if err != nil {
		return nil, err
	}
	sites, err := in.listSites(ctx, reportTimeout, reportHeaderTimeout)
	if err != nil {
		return nil, classify(err, a.now())
	}
	return sites, nil
}

// Revoke implements dataimport.Adapter: always nil (M10-j). Matomo cannot revoke a token over its API
// — creating one needs the account's password, and deleting one is a session-only web action — so a
// TerminalError here would page RevocationsOverdue for EVERY Matomo import that ever finishes, a
// watcher crying wolf on a permanent, non-actionable fact. The revocation queue row settles; the
// token stays valid at Matomo until the customer deletes it, which the finished-import screen says.
func (a *Adapter) Revoke(context.Context, []byte) error { return nil }

// CannotRevoke implements dataimport.Unrevocable: the revoker logs a settled Matomo token as
// forgotten, not revoked, because it is still valid at Matomo.
func (a *Adapter) CannotRevoke() bool { return true }

// classify sorts a report-call error for the worker (and the confirm routes): a token Matomo refused
// is reconnect_required; a 429 waits (Retry-After when given, else the shared minimum backoff); every
// other failure is transient and retried with backoff until the tenth, which fails the import as
// source_unavailable.
func classify(err error, now time.Time) error {
	if _, ok := isTokenRefusal(err); ok {
		return dataimport.Terminal(dataimport.CodeReconnectRequired, err)
	}
	var se *statusError
	if errors.As(err, &se) && se.status == 429 {
		wait := se.retryAfter
		if wait <= 0 {
			wait = 10 * time.Second
		}
		return dataimport.Wait(now.Add(wait), "matomo answered 429")
	}
	return err
}
