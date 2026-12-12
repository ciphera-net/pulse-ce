package ga4

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/googleoauth"
)

// Endpoints are the two Google Analytics APIs' bases. Tests point them at a fake.
type Endpoints struct {
	Admin string
	Data  string
}

// Google is the production Admin API v1beta and Data API v1beta.
var Google = Endpoints{
	Admin: "https://analyticsadmin.googleapis.com/v1beta",
	Data:  "https://analyticsdata.googleapis.com/v1beta",
}

const (
	// adminTimeout bounds an Admin API call and a checkCompatibility call (M5-a's 20 s).
	adminTimeout = googleoauth.CallTimeout
	// reportTimeout bounds one runReport page: a month-wide report on a busy property takes Google a
	// few seconds; the worker's own step timeout (2 min) bounds the step around it.
	reportTimeout = 60 * time.Second
	// refreshMargin is how close to expiry an access token is refreshed, before every request (§3.3).
	refreshMargin = 5 * time.Minute
	// maxErrorText bounds the part of a Google error message kept in an error.
	maxErrorText = 300
)

// propertyIDPattern is a GA4 property's resource name. Checked before it is put in a URL.
var propertyIDPattern = regexp.MustCompile(`^properties/[0-9]{1,20}$`)

// credential is what a GA4 import seals (data_imports.encrypted_credential): the refresh token that
// IS the grant, and the access token it last minted.
//
// GoogleSub is the Google account the grant belongs to, sealed WITH the token so the revocation queue
// knows whose grant a queued token is even after its import row is gone (a site or account delete
// cascades the row away; the queue keeps the sealed bytes): the reference count's key (GrantShareKey).
type credential struct {
	RefreshToken string    `json:"refresh_token"`
	AccessToken  string    `json:"access_token"`
	Expiry       time.Time `json:"expiry"`
	GoogleSub    string    `json:"google_sub,omitempty"`
}

// EncodeCredential is the plaintext a GA4 import seals, from a token Google issued to the account sub.
// It needs a refresh token: an import that holds only an access token dies within the hour.
func EncodeCredential(tok *googleoauth.Token, sub string) ([]byte, error) {
	if tok == nil || tok.RefreshToken == "" {
		return nil, errors.New("ga4: a credential needs a refresh token")
	}
	return json.Marshal(credential{RefreshToken: tok.RefreshToken, AccessToken: tok.AccessToken, Expiry: tok.Expiry.UTC(), GoogleSub: sub})
}

func decodeCredential(raw []byte) (*credential, error) {
	var c credential
	if err := json.Unmarshal(raw, &c); err != nil || c.RefreshToken == "" {
		// * The bytes are never quoted: they are a credential.
		return nil, errors.New("ga4: the stored credential does not decode")
	}
	return &c, nil
}

// apiError is a Google API error envelope ({"error": {"code", "message", "status", "details"}}), or a
// non-2xx without one.
type apiError struct {
	HTTPStatus int
	Status     string
	Message    string
	Reasons    []string
}

func (e *apiError) Error() string {
	if e.Status == "" {
		return fmt.Sprintf("google analytics: HTTP %d", e.HTTPStatus)
	}
	return fmt.Sprintf("google analytics: HTTP %d %s: %s", e.HTTPStatus, e.Status, e.Message)
}

func (e *apiError) hasReason(r string) bool {
	for _, x := range e.Reasons {
		if x == r {
			return true
		}
	}
	return false
}

func parseAPIError(status int, body []byte) *apiError {
	var env struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	e := &apiError{HTTPStatus: status}
	if json.Unmarshal(body, &env) == nil {
		e.Status, e.Message = env.Error.Status, googleoauth.Truncate(env.Error.Message, maxErrorText)
		for _, d := range env.Error.Details {
			if d.Reason != "" {
				e.Reasons = append(e.Reasons, d.Reason)
			}
		}
	}
	return e
}

// session is one job's credential while it is used: the access token is refreshed whenever under
// refreshMargin of it is left, before EVERY request (§3.3 step 1), and the refreshed credential is
// handed back to the worker to reseal (StepResult.Credential).
type session struct {
	a         *Adapter
	cred      *credential
	refreshed bool
}

func (a *Adapter) open(job dataimport.Job) (*session, error) {
	if len(job.Credential) == 0 {
		return nil, dataimport.Terminal(dataimport.CodeReconnectRequired, errors.New("ga4: no credential"))
	}
	c, err := decodeCredential(job.Credential)
	if err != nil {
		return nil, dataimport.Terminal(dataimport.CodeReconnectRequired, err)
	}
	return &session{a: a, cred: c}, nil
}

// accessToken is a token with at least refreshMargin left, refreshing first when needed. A grant
// Google no longer honours is reconnect_required, never a retry.
func (s *session) accessToken(ctx context.Context, force bool) (string, error) {
	if !force && s.cred.AccessToken != "" && s.cred.Expiry.Sub(s.a.now()) > refreshMargin {
		return s.cred.AccessToken, nil
	}
	tok, err := s.a.oauth.Refresh(ctx, s.cred.RefreshToken)
	if err != nil {
		if errors.Is(err, googleoauth.ErrInvalidGrant) {
			return "", dataimport.Terminal(dataimport.CodeReconnectRequired, err)
		}
		return "", err
	}
	s.cred.AccessToken, s.cred.Expiry, s.refreshed = tok.AccessToken, tok.Expiry.UTC(), true
	return s.cred.AccessToken, nil
}

// refreshedCredential is the credential to reseal, nil when nothing was refreshed.
func (s *session) refreshedCredential() []byte {
	if !s.refreshed {
		return nil
	}
	b, err := json.Marshal(s.cred)
	if err != nil {
		return nil
	}
	return b
}

// call makes one API request: the token refreshed first if due, the body read through the 32 MiB
// LimitReader, a 401 answered by ONE forced refresh and retry (a token revoked early, or a clock that
// disagrees with Google's), and any other non-2xx an *apiError.
func (s *session) call(ctx context.Context, method, url string, in, out any, timeout time.Duration) error {
	var payload []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("ga4: encode the request: %w", err)
		}
		payload = b
	}
	for attempt := 0; ; attempt++ {
		token, err := s.accessToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		status, body, err := s.a.send(ctx, method, url, payload, token, timeout)
		if err != nil {
			return err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if status < 200 || status > 299 {
			return parseAPIError(status, body)
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("ga4: the answer to %s does not decode: %w", endpointPath(url), err)
		}
		return nil
	}
}

func (a *Adapter) send(ctx context.Context, method, url string, payload []byte, token string, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body *bytes.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	var req *http.Request
	var err error
	if body != nil {
		req, err = http.NewRequestWithContext(ctx, method, url, body)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, url, nil)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("ga4: build the request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("ga4: %s %s: %w", method, endpointPath(url), unwrapURL(err))
	}
	defer resp.Body.Close()
	b, err := googleoauth.ReadCapped(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, b, nil
}

// classify sorts a Google failure for the worker and the confirm routes (M5-f):
//
//   - a grant Google no longer honours (invalid_grant, a 401 after a fresh token) → reconnect_required;
//   - the user-metrics 403 → user_metrics_disabled; any other permission 403 → reconnect_required (the
//     connected account cannot read the property any more) — except the API not enabled on OUR
//     project, which is ours to fix and retried;
//   - a 429 or RESOURCE_EXHAUSTED → wait: the daily quota to the next Pacific midnight, anything else
//     to the top of the next hour (quota_waiting);
//   - a 404 → source_unavailable, now: the property is gone and no retry brings it back;
//   - anything else (5xx, a transport failure) is transient and retried with backoff.
func classify(err error, now time.Time) error {
	if err == nil {
		return nil
	}
	var te *dataimport.TerminalError
	var we *dataimport.WaitError
	if errors.As(err, &te) || errors.As(err, &we) {
		return err
	}
	if errors.Is(err, googleoauth.ErrInvalidGrant) {
		return dataimport.Terminal(dataimport.CodeReconnectRequired, err)
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		return err
	}
	switch {
	case ae.HTTPStatus == http.StatusTooManyRequests || ae.Status == "RESOURCE_EXHAUSTED":
		if isDailyQuota(ae.Message) {
			return dataimport.Wait(nextPacificMidnight(now), dataimport.CodeQuotaWaiting)
		}
		return dataimport.Wait(nextHour(now), dataimport.CodeQuotaWaiting)
	case ae.HTTPStatus == http.StatusUnauthorized:
		return dataimport.Terminal(dataimport.CodeReconnectRequired, err)
	case ae.HTTPStatus == http.StatusForbidden:
		if isUserMetricsDisabled(ae.Message) {
			return dataimport.Terminal(dataimport.CodeUserMetricsDisabled, err)
		}
		if ae.hasReason("SERVICE_DISABLED") || ae.hasReason("API_DISABLED") {
			return err
		}
		return dataimport.Terminal(dataimport.CodeReconnectRequired, err)
	case ae.HTTPStatus == http.StatusNotFound:
		return dataimport.Terminal(dataimport.CodeSourceUnavailable, err)
	}
	return err
}

// isUserMetricsDisabled recognises the Data API's refusal of a user metric (totalUsers) on a property
// whose "user metric reporting" is off. ⚠️ Matched on the message: Google gives this refusal no reason
// code of its own. The wording is confirmed by the live contract run (M5-l gate 2).
func isUserMetricsDisabled(message string) bool {
	m := strings.ToLower(message)
	return strings.Contains(m, "user metric")
}

// isDailyQuota recognises the daily token quota among RESOURCE_EXHAUSTED answers.
func isDailyQuota(message string) bool {
	m := strings.ToLower(message)
	return strings.Contains(m, "per day")
}

// nextHour is the top of the next hour: Google's hourly quotas refill on the hour (§3.3 pacing).
func nextHour(now time.Time) time.Time {
	return now.UTC().Truncate(time.Hour).Add(time.Hour)
}

// nextPacificMidnight is the next midnight in America/Los_Angeles, when Google's daily quotas refill.
// Without a zone database, 07:00 UTC (Pacific daylight midnight): an hour early in winter at worst,
// which a second 429 simply extends.
func nextPacificMidnight(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PDT", -7*3600)
	}
	t := now.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
}

func endpointPath(url string) string {
	if i := strings.Index(url, "://"); i >= 0 {
		url = url[i+3:]
	}
	if i := strings.IndexByte(url, '?'); i >= 0 {
		url = url[:i]
	}
	return url
}

func unwrapURL(err error) error {
	type causer interface{ Unwrap() error }
	if u, ok := err.(causer); ok && u.Unwrap() != nil {
		return u.Unwrap()
	}
	return err
}
