// Package staan is a client for Staan's web search API (https://docs.staan.ai), the web lookup of Pulse's AI analyst
// (PUL-78, an internal note §4c). Staan is a European web index on Qwant's
// search stack, hosted with OVHcloud in France. One call, Search, on its "Web Search for AI" tier: the ranked results
// plus passages of each result's page, scored against the query.
package staan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is Staan's API, version 2.
	DefaultBaseURL = "https://api.staan.ai/v2"
	// MaxQueryRunes is the longest query Staan takes; it refuses a longer one.
	MaxQueryRunes = 400
	// timeout is the whole call. Staan fetches each result's page for the passages (3.5 s a page, 4 s in all) and
	// asks for an 8 to 10 s client timeout when it does.
	timeout = 10 * time.Second
	// maxResponseBytes bounds what is read: ten results with two passages each are a few tens of kilobytes.
	maxResponseBytes = 4 << 20
	// maxRetryWait caps a Retry-After before the one retry a 429 gets, so a question never waits long on it.
	maxRetryWait = 2 * time.Second
	// passagesPerResult and minPassageScore shape the passages: two a result, scored 0.2 or more (Staan's suggested
	// baseline is 0.2; its default 0.1 lets noise through).
	passagesPerResult = 2
	minPassageScore   = 0.2
)

// retryPause is the wait before the one retry when Staan names none. A var so the tests can shorten it.
var retryPause = time.Second

// Markets are the language and region pairs Staan serves (its default is fr-fr).
var Markets = []string{"en-us", "fr-fr", "de-de"}

var (
	// ErrUnauthorized is a 401 or 403: the key is missing, wrong or revoked. A configuration fault, never retried.
	ErrUnauthorized = errors.New("staan: the API key was refused")
	// ErrRateLimited is a 429 that was still a 429 after the one retry.
	ErrRateLimited = errors.New("staan: too many requests")
)

// StatusError is any other answer that is not a 200, with the message Staan gave.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("staan: HTTP %d: %s", e.Status, e.Message)
}

// Passage is one scored piece of a result's page.
type Passage struct {
	Chunk string  `json:"chunk"`
	Score float64 `json:"score"`
}

// Result is one web result. PublishedDate and ExtraSnippets are empty when Staan could not fetch the page or found
// no date or no passage that scored.
type Result struct {
	Title         string    `json:"title"`
	URL           string    `json:"url"`
	Snippet       string    `json:"snippet"`
	DisplayURL    string    `json:"display_url"`
	Hostname      string    `json:"hostname"`
	PublishedDate string    `json:"published_date"`
	ExtraSnippets []Passage `json:"extra_snippets"`
}

// Response is a search's answer, in Staan's shape. AlteredQuery is set when the engine rewrote the query.
type Response struct {
	SearchID string `json:"search_id"`
	Query    struct {
		Q            string `json:"q"`
		AlteredQuery string `json:"altered_query"`
		Market       string `json:"market"`
	} `json:"query"`
	Web struct {
		Results []Result `json:"results"`
	} `json:"web"`
}

// Client calls Staan with one API key.
type Client struct {
	base string
	key  string
	hc   *http.Client
}

// New is a client for baseURL (DefaultBaseURL when empty) with key.
func New(key, baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), key: key, hc: &http.Client{Timeout: timeout}}
}

// Search asks Staan for the first page of results for query in market, each with up to two passages of its page
// scored 0.2 or more. A 429 is retried once after a short pause; every other failure is returned as it came. No
// error ever holds the key, which travels only in the Authorization header.
func (c *Client) Search(ctx context.Context, query, market string) (*Response, error) {
	body, err := json.Marshal(map[string]any{
		"q": query, "market": market,
		"extra_snippets": true, "max_snippets": passagesPerResult, "min_score": minPassageScore,
	})
	if err != nil {
		return nil, fmt.Errorf("staan: the request could not be written: %w", err)
	}
	for attempt := 0; ; attempt++ {
		res, wait, err := c.do(ctx, body)
		if !errors.Is(err, ErrRateLimited) || attempt > 0 {
			return res, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// do makes one request. On a 429 it also says how long to wait before trying again.
func (c *Client) do(ctx context.Context, body []byte) (*Response, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/search/web", bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("staan: the request could not be built: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("staan: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("staan: the answer could not be read: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return nil, 0, fmt.Errorf("staan: the answer was over %d bytes", maxResponseBytes)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var out Response
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, 0, fmt.Errorf("staan: the answer is not the JSON expected: %w", err)
		}
		return &out, 0, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, 0, ErrUnauthorized
	case http.StatusTooManyRequests:
		return nil, retryWait(resp.Header.Get("Retry-After")), ErrRateLimited
	default:
		return nil, 0, &StatusError{Status: resp.StatusCode, Message: errorMessage(raw, resp.StatusCode)}
	}
}

// retryWait reads a Retry-After given in seconds, capped at maxRetryWait; anything else waits retryPause.
func retryWait(h string) time.Duration {
	s, err := strconv.Atoi(strings.TrimSpace(h))
	if err != nil || s < 0 {
		return retryPause
	}
	return min(time.Duration(s)*time.Second, maxRetryWait)
}

// errorMessage is the message in Staan's error body ({"message": ..., "statusCode": ...}), cut to 200 characters, or
// the status's own text.
func errorMessage(raw []byte, status int) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil && strings.TrimSpace(e.Message) != "" {
		m := strings.TrimSpace(e.Message)
		if r := []rune(m); len(r) > 200 {
			m = string(r[:200]) + "…"
		}
		return m
	}
	return http.StatusText(status)
}
