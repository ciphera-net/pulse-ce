// Package googleoauth is Pulse's client for Google's OAuth 2.0 endpoints: the authorization URL, the
// code exchange, refresh, revocation and OpenID userinfo (PULSE-140, M5-a; design
// an internal note §3.12m5, §3.3, §3.9).
//
// It is hand-rolled REST, the house style (§2.2: no golang.org/x/oauth2), and it closes the four gaps
// the Search Console client it replaces for new code has (internal/gsc/google.go, which is NOT
// migrated here — a follow-up):
//
//   - 🔴 invalid_grant is TYPED (ErrInvalidGrant). A revoked or expired grant can never be retried into
//     working; a caller that cannot tell it from a blip retries it for hours and never tells the
//     customer to reconnect.
//   - 🔴 every call has its own timeout (CallTimeout, 20 s) on top of the caller's context.
//   - 🔴 every body is read through a LimitReader (ReadCapped, 32 MiB) — never an unbounded read.
//   - 🔴 it logs only through internal/safelog, and it never puts a token in an error or a log line.
//
// No token, code or secret ever travels in a URL: every credential-bearing call is a POST form or an
// Authorization header.
package googleoauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/safelog"
)

// ScopeAnalyticsReadonly is Google Analytics' read-only scope ("sensitive", not "restricted": design
// §2.3). A GA4 import holds it and nothing wider.
const ScopeAnalyticsReadonly = "https://www.googleapis.com/auth/analytics.readonly"

// CallTimeout bounds every call this package makes, whatever the caller's context allows.
const CallTimeout = 20 * time.Second

// MaxResponseBytes is the most this package (and the GA4 adapter, which reads through ReadCapped)
// reads of any Google response: the design's cap for every source response (§3.3 step 3).
const MaxResponseBytes = 32 << 20

// maxErrorText bounds the part of a Google error description kept in an error.
const maxErrorText = 200

var (
	// ErrInvalidGrant is Google's invalid_grant: the refresh token (or the code) is revoked, expired or
	// was never valid. Retrying cannot help; only a new consent can.
	ErrInvalidGrant = errors.New("google oauth: invalid_grant")
	// ErrTokenInvalid is the revoke endpoint's invalid_token: the token is already dead, which, for
	// the revocation queue, is success.
	ErrTokenInvalid = errors.New("google oauth: the token is already invalid")
	// ErrResponseTooLarge is a response past MaxResponseBytes.
	ErrResponseTooLarge = errors.New("google: the response is larger than 32 MiB")
)

// Endpoints are Google's OAuth URLs. Tests point them at a fake.
type Endpoints struct {
	Auth, Token, Revoke, UserInfo string
}

// Google is the production endpoints.
var Google = Endpoints{
	Auth:     "https://accounts.google.com/o/oauth2/v2/auth",
	Token:    "https://oauth2.googleapis.com/token",
	Revoke:   "https://oauth2.googleapis.com/revoke",
	UserInfo: "https://openidconnect.googleapis.com/v1/userinfo",
}

// Client is a confidential OAuth client (no PKCE: the same as Search Console, §3.9).
type Client struct {
	id, secret string
	ep         Endpoints
	http       *http.Client
	timeout    time.Duration
}

// New returns a client for Google's production endpoints.
func New(clientID, clientSecret string) *Client {
	return NewWithEndpoints(clientID, clientSecret, Google, nil)
}

// NewWithEndpoints returns a client for these endpoints; hc nil is a plain client with CallTimeout.
func NewWithEndpoints(clientID, clientSecret string, ep Endpoints, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: CallTimeout}
	}
	return &Client{id: clientID, secret: clientSecret, ep: ep, http: hc, timeout: CallTimeout}
}

// Configured reports whether the client has an id and a secret.
func (c *Client) Configured() bool { return c != nil && c.id != "" && c.secret != "" }

// AuthCodeURL is the consent URL: offline access and a forced consent screen, so Google issues a
// refresh token on every connect (a re-consent without prompt=consent issues none: GSC's
// no_refresh_token).
func (c *Client) AuthCodeURL(redirectURI, state string, scopes []string) string {
	q := url.Values{
		"client_id":     {c.id},
		"redirect_uri":  {redirectURI},
		"response_type": {"code"},
		"scope":         {strings.Join(scopes, " ")},
		"access_type":   {"offline"},
		"prompt":        {"consent"},
		"state":         {state},
	}
	return c.ep.Auth + "?" + q.Encode()
}

// Token is a token response. RefreshToken is empty when Google issued none.
type Token struct {
	AccessToken  string
	RefreshToken string
	Expiry       time.Time
	// Scopes are the scopes Google says it GRANTED, which with granular consent may be fewer than
	// were asked for.
	Scopes []string
}

// HasScope reports whether the token was granted scope.
func (t *Token) HasScope(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Error is an OAuth error answer ({"error": …, "error_description": …}) or a non-2xx with none.
type Error struct {
	Status      int
	Code        string
	Description string
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("google oauth: HTTP %d", e.Status)
	}
	if e.Description == "" {
		return fmt.Sprintf("google oauth: HTTP %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("google oauth: HTTP %d %s: %s", e.Status, e.Code, e.Description)
}

// Is makes errors.Is(err, ErrInvalidGrant) and errors.Is(err, ErrTokenInvalid) hold for the matching
// codes.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrInvalidGrant:
		return e.Code == "invalid_grant"
	case ErrTokenInvalid:
		return e.Code == "invalid_token"
	}
	return false
}

type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// Exchange trades an authorization code for tokens.
func (c *Client) Exchange(ctx context.Context, code, redirectURI string) (*Token, error) {
	return c.token(ctx, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {redirectURI},
	})
}

// Refresh mints a fresh access token. Google does not repeat the refresh token on a refresh, so the
// one given is carried over. ErrInvalidGrant when the grant is gone.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	tok, err := c.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = refreshToken
	}
	return tok, nil
}

func (c *Client) token(ctx context.Context, form url.Values) (*Token, error) {
	form.Set("client_id", c.id)
	form.Set("client_secret", c.secret)
	body, status, err := c.do(ctx, http.MethodPost, c.ep.Token, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, oauthError(status, body)
	}
	var a tokenAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, fmt.Errorf("google oauth: the token answer does not decode: %w", err)
	}
	if a.AccessToken == "" {
		return nil, errors.New("google oauth: the token answer has no access token")
	}
	return &Token{
		AccessToken:  a.AccessToken,
		RefreshToken: a.RefreshToken,
		Expiry:       time.Now().Add(time.Duration(a.ExpiresIn) * time.Second),
		Scopes:       strings.Fields(a.Scope),
	}, nil
}

// Revoke revokes a token — a refresh token revokes the whole grant. ErrTokenInvalid when Google says
// it is already dead.
func (c *Client) Revoke(ctx context.Context, token string) error {
	body, status, err := c.do(ctx, http.MethodPost, c.ep.Revoke, strings.NewReader(url.Values{"token": {token}}.Encode()),
		"application/x-www-form-urlencoded", "")
	if err != nil {
		return err
	}
	if status == http.StatusOK {
		return nil
	}
	e := oauthError(status, body)
	if !errors.Is(e, ErrTokenInvalid) {
		safelog.Printf("google oauth: revoke answered %s", e.Error())
	}
	return e
}

// UserInfo is the OpenID Connect userinfo of the account a token belongs to: its stable subject id
// and its address.
type UserInfo struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
}

// UserInfo reads the token's account. An answer without a subject is an error: the subject is what
// tells a reconnect by another account apart.
func (c *Client) UserInfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	body, status, err := c.do(ctx, http.MethodGet, c.ep.UserInfo, nil, "", "Bearer "+accessToken)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, oauthError(status, body)
	}
	var u UserInfo
	if err := json.Unmarshal(body, &u); err != nil {
		return nil, fmt.Errorf("google oauth: userinfo does not decode: %w", err)
	}
	if u.Sub == "" {
		return nil, errors.New("google oauth: userinfo carries no subject")
	}
	return &u, nil
}

func (c *Client) do(ctx context.Context, method, endpoint string, body io.Reader, contentType, authorization string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, 0, fmt.Errorf("google oauth: build the request: %w", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// * A transport error names the URL, which carries no credential here, never the body.
		return nil, 0, fmt.Errorf("google oauth: %s %s: %w", method, endpointName(endpoint), stripURL(err))
	}
	defer resp.Body.Close()
	b, err := ReadCapped(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return b, resp.StatusCode, nil
}

// oauthError is a non-2xx answer as an *Error, the description cut short.
func oauthError(status int, body []byte) error {
	var a struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	e := &Error{Status: status}
	if json.Unmarshal(body, &a) == nil {
		e.Code, e.Description = a.Error, Truncate(a.ErrorDescription, maxErrorText)
	}
	return e
}

// ReadCapped reads r through a LimitReader: at most MaxResponseBytes, ErrResponseTooLarge past it.
func ReadCapped(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("google: read the response: %w", err)
	}
	if len(b) > MaxResponseBytes {
		return nil, ErrResponseTooLarge
	}
	return b, nil
}

// Truncate cuts s to at most n bytes at a rune boundary.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && !isRuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

func endpointName(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "google"
	}
	return u.Host + u.Path
}

// stripURL keeps a *url.Error's cause without its URL (a URL here never carries a secret, but the
// cause is all a log needs).
func stripURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
