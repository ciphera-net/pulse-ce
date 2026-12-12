package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/safehttp"
)

// * The Client ID Metadata Document fetcher (draft-ietf-oauth-client-id-metadata-
// * document-02; threat model T22, D-TM1). It is the ONLY request pulse-backend
// * makes whose URL an unauthenticated caller influences, so its controls are
// * layered and each is enforced here, not assumed:
// *
// *   1. the exact-host allowlist (cimdClientURL) is checked BEFORE any network
// *      I/O — the fetcher can only ever connect to the hosts in mcpCIMDHosts
// *      (claude.ai, chatgpt.com, vscode.dev);
// *   2. internal/safehttp pins every dialled address to public space at
// *      connect time (RFC 1918, loopback, link-local incl. 169.254.169.254,
// *      CGNAT, ULA refused; ports 80/443), so a hostile resolver gains nothing;
// *   3. no redirects; 3 s; at most 5 KB (the draft's figure, §8.7);
// *   4. 200 + JSON only; client_id equal to the URL; client_name and
// *      redirect_uris present;
// *   5. a failure is NEVER cached (§5.2) — only a document that passed all of
// *      the above is written, with its Cache-Control capped at 24 h.

const (
	cimdTimeout     = 3 * time.Second
	cimdMaxBytes    = 5 << 10
	cimdMaxCache    = 24 * time.Hour
	cimdDefaultTTL  = 10 * time.Minute
	cimdMaxRedirect = 20
)

var errCIMDInvalid = errors.New("client metadata document is invalid")

// * CIMDFetcher fetches and validates client metadata documents.
type CIMDFetcher struct {
	client *http.Client
	now    func() time.Time
}

// * NewCIMDFetcher builds the production fetcher on internal/safehttp.
func NewCIMDFetcher() *CIMDFetcher {
	c := safehttp.NewClient(cimdTimeout)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CIMDFetcher{client: c, now: time.Now}
}

type cimdDocument struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

// * Fetch returns the validated document as a client row ready to cache. The
// * caller stores it; an error means nothing may be stored.
func (f *CIMDFetcher) Fetch(ctx context.Context, clientID string) (*database.MCPClient, error) {
	host := "refused"
	if !cimdClientURL(clientID) {
		metrics.MCPCIMDFetch.WithLabelValues(host, "refused").Inc()
		return nil, errCIMDInvalid
	}
	host = mustHost(clientID)
	doc, ttl, outcome, err := f.fetch(ctx, clientID)
	metrics.MCPCIMDFetch.WithLabelValues(host, outcome).Inc()
	if err != nil {
		return nil, err
	}
	now := f.now()
	until := now.Add(ttl)
	return &database.MCPClient{
		ClientID: clientID, Kind: database.MCPClientCIMD, ClientName: doc.ClientName,
		RedirectURIs: doc.RedirectURIs, Verified: true, FetchedAt: &now, CacheUntil: &until,
	}, nil
}

func (f *CIMDFetcher) fetch(ctx context.Context, clientID string) (*cimdDocument, time.Duration, string, error) {
	ctx, cancel := context.WithTimeout(ctx, cimdTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, 0, "invalid", errCIMDInvalid
	}
	req.Header.Set("Accept", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, 0, "unreachable", fmt.Errorf("fetch client metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// * A 3xx lands here too: redirects are never followed (§5.1).
		return nil, 0, "status_" + strconv.Itoa(resp.StatusCode/100) + "xx", errCIMDInvalid
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil ||
		(mt != "application/json" && !strings.HasSuffix(mt, "+json")) {
		return nil, 0, "not_json", errCIMDInvalid
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cimdMaxBytes+1))
	if err != nil {
		return nil, 0, "unreachable", fmt.Errorf("read client metadata: %w", err)
	}
	if len(body) > cimdMaxBytes {
		return nil, 0, "too_large", errCIMDInvalid
	}
	var doc cimdDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, 0, "invalid", errCIMDInvalid
	}
	// * §5.1: simple string comparison with the URL it was fetched from.
	if doc.ClientID != clientID {
		return nil, 0, "invalid", errCIMDInvalid
	}
	doc.ClientName = cleanClientName(doc.ClientName)
	if doc.ClientName == "" || len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > cimdMaxRedirect {
		return nil, 0, "invalid", errCIMDInvalid
	}
	for _, r := range doc.RedirectURIs {
		if _, ok := validRedirectURI(r); !ok {
			return nil, 0, "invalid", errCIMDInvalid
		}
	}
	return &doc, cimdCacheTTL(resp.Header.Get("Cache-Control")), "ok", nil
}

// * cimdCacheTTL honours the document's Cache-Control (§5.2): no-store or
// * no-cache means "fetch again next time", max-age is capped at 24 h, and
// * a document with no directive is kept for 10 minutes.
func cimdCacheTTL(cc string) time.Duration {
	cc = strings.ToLower(cc)
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
		return 0
	}
	for _, part := range strings.Split(cc, ",") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "max-age="); ok {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return cimdDefaultTTL
			}
			if d := time.Duration(n) * time.Second; d < cimdMaxCache {
				return d
			}
			return cimdMaxCache
		}
	}
	return cimdDefaultTTL
}

func mustHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "refused"
	}
	return u.Host
}
