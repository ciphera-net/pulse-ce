package sitescan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var (
	// ErrBusy: the scan runner's queue stayed full (it answered 503) for as long as the job could wait.
	ErrBusy = errors.New("sitescan: the scan runner is busy")
	// ErrRefused: the runner refused the target (its own address and DNS checks, 400).
	ErrRefused = errors.New("sitescan: the scan runner refused the target")
)

const (
	// busyBackoff is how long a full queue is given before the next try.
	busyBackoff = 5 * time.Second
	// scanRoom is what one scan may need once admitted: the runner's 30 s plus Chrome's start.
	scanRoom = 40 * time.Second
	// maxEvidenceBytes bounds the runner's answer (its own caps keep it near 60 KiB).
	maxEvidenceBytes = 1 << 20
)

// Runner calls the scan runner's /scan (runner/server.mjs in RUNNER_MODE=scan). Its own token,
// never the Lighthouse runner's (review C1).
type Runner struct {
	baseURL string
	token   string
	client  *http.Client
	backoff time.Duration
}

// NewRunner returns nil when no URL is configured: the routes are then not mounted (absent, never
// broken), the install check's rule.
func NewRunner(baseURL, token string) *Runner {
	if baseURL == "" {
		return nil
	}
	return &Runner{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		// A backstop only: every call carries the job's own deadline.
		client:  &http.Client{Timeout: 2 * time.Minute},
		backoff: busyBackoff,
	}
}

// Scan asks for one scan of targetURL (TargetURL(host)). A full queue is retried while the context
// leaves room for a scan; then ErrBusy.
func (r *Runner) Scan(ctx context.Context, targetURL string) (*Evidence, error) {
	if r == nil {
		return nil, errors.New("sitescan: no scan runner configured")
	}
	for {
		ev, busy, err := r.scanOnce(ctx, targetURL)
		if !busy {
			return ev, err
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < r.backoff+scanRoom {
			return nil, ErrBusy
		}
		t := time.NewTimer(r.backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ErrBusy
		case <-t.C:
		}
	}
}

func (r *Runner) scanOnce(ctx context.Context, targetURL string) (*Evidence, bool, error) {
	body, _ := json.Marshal(struct {
		URL     string   `json:"url"`
		Globals []string `json:"globals"`
	}{targetURL, Globals()})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/scan", bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("sitescan: building the request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("sitescan: runner request failed: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusServiceUnavailable:
		return nil, true, nil
	case http.StatusBadRequest:
		return nil, false, ErrRefused
	default:
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		return nil, false, fmt.Errorf("sitescan: runner answered %d: %s", resp.StatusCode, Clean(string(raw)))
	}
	var payload struct {
		Evidence json.RawMessage `json:"evidence"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxEvidenceBytes)).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("sitescan: runner answer unreadable: %w", err)
	}
	if len(payload.Evidence) == 0 || string(payload.Evidence) == "null" {
		return nil, false, errors.New("sitescan: runner answer carried no evidence")
	}
	ev, err := Decode(payload.Evidence)
	return ev, false, err
}
