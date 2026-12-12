package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// * DocsSearcher answers the search_docs tool.
type DocsSearcher interface {
	Search(ctx context.Context, query string) ([]mcpDocResult, error)
}

// * NewDocsSearcher queries docs.ciphera.net's public search endpoint (the same
// * one help.ciphera.net's ⌘K box reads). The host is a constant — only the
// * query varies, URL-encoded — so there is no SSRF surface; the client still
// * refuses redirects and caps time and size so a misbehaving upstream cannot
// * hold a tool call or push the fetch elsewhere.
func NewDocsSearcher() DocsSearcher {
	return &httpDocsSearcher{
		base: mcpDocsBaseURL,
		client: &http.Client{
			Timeout: 4 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("docs search: redirects are not followed")
			},
		},
	}
}

type httpDocsSearcher struct {
	base   string
	client *http.Client
}

const (
	docsMaxResults   = 8
	docsMaxBodyBytes = 1 << 20
)

// fumadocs search hit: {"id","type":"page|heading|text","content","url","breadcrumbs"}.
type docsHit struct {
	Type        string   `json:"type"`
	Content     string   `json:"content"`
	URL         string   `json:"url"`
	Breadcrumbs []string `json:"breadcrumbs"`
}

var docsTag = regexp.MustCompile(`<[^>]*>`)

func docsPlain(s string) string {
	return CleanVisitorString(html.UnescapeString(docsTag.ReplaceAllString(s, "")))
}

func (s *httpDocsSearcher) Search(ctx context.Context, query string) ([]mcpDocResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/api/search?query="+url.QueryEscape(query), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pulse-analytics-mcp (+https://docs.ciphera.net/pulse)")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docs search: status %d", resp.StatusCode)
	}
	var hits []docsHit
	if err := json.NewDecoder(io.LimitReader(resp.Body, docsMaxBodyBytes)).Decode(&hits); err != nil {
		return nil, fmt.Errorf("docs search: decode: %w", err)
	}
	return groupDocsHits(s.base, hits), nil
}

// * groupDocsHits folds fumadocs' page/heading/text hits into one result per
// * page, keeping the page's title and its first matching excerpt, in the
// * order the search ranked them.
func groupDocsHits(base string, hits []docsHit) []mcpDocResult {
	type acc struct{ title, excerpt string }
	order := []string{}
	pages := map[string]*acc{}
	for _, h := range hits {
		if h.URL == "" || !strings.HasPrefix(h.URL, "/") {
			continue // only this site's own pages
		}
		page := h.URL
		if i := strings.IndexByte(page, '#'); i >= 0 {
			page = page[:i]
		}
		a, seen := pages[page]
		if !seen {
			if len(order) == docsMaxResults {
				continue
			}
			a = &acc{}
			pages[page] = a
			order = append(order, page)
		}
		text := docsPlain(h.Content)
		switch h.Type {
		case "page":
			a.title = text
		default:
			if a.excerpt == "" {
				a.excerpt = text
			}
		}
		if a.title == "" && len(h.Breadcrumbs) > 0 {
			a.title = docsPlain(h.Breadcrumbs[len(h.Breadcrumbs)-1])
		}
	}
	out := make([]mcpDocResult, 0, len(order))
	for _, page := range order {
		a := pages[page]
		title := a.title
		if title == "" {
			title = page
		}
		out = append(out, mcpDocResult{Title: title, URL: base + page, Excerpt: a.excerpt})
	}
	return out
}
