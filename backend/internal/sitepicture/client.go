// Package sitepicture draws and keeps the picture of an address somebody looked up before it is a site in Pulse
// (05-12-2026): the first screen of its home page, shown on the add-site screen and the sign-up page while the
// person decides. Design: an internal note
//
// The picture runner (runner/server.mjs in RUNNER_MODE=picture) draws; this package decides what is kept, for how
// long, and who may see it. Nothing here is stored past 30 minutes, and no address is logged or counted by name.
package sitepicture

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var (
	// ErrBusy: the picture runner's queue stayed full (it answered 503) for as long as the job could wait.
	ErrBusy = errors.New("sitepicture: the picture runner is busy")
	// ErrRefused: the runner refused the address (its own address and DNS checks, 400).
	ErrRefused = errors.New("sitepicture: the picture runner refused the address")
	// ErrNotAPage: the main document did not answer 2xx. A bot wall, a 404 or an error page draws a good-looking
	// page that is not the person's site, so it is never kept (the capture's lesson, runner/job-child.mjs).
	ErrNotAPage = errors.New("sitepicture: the address did not answer with a page")
	// ErrNotAPicture: the runner's answer was not a screenshot's WebP (webp.go) within the size limit.
	ErrNotAPicture = errors.New("sitepicture: the runner's answer is not a picture that can be kept")
)

const (
	// MaxPictureBytes bounds a kept picture. Measured on twelve public sites: 57 KB at most (the design, 2.1). Not
	// more: pictures share Redis with every service, whose oldest keys go when it fills (the review's M2).
	MaxPictureBytes = 128 * 1024
	// busyBackoff is how long a full runner is given before the next try.
	busyBackoff = 2 * time.Second
	// drawRoom is what one picture may need once admitted: the runner's 25 s and Chrome's start.
	drawRoom = 30 * time.Second
	// maxAnswerBytes bounds the runner's answer: a picture at the limit is 400 KiB of base64, plus the JSON.
	maxAnswerBytes = 512 * 1024
)

// Runner calls the picture runner's /picture. Its own token, never the Lighthouse runner's or the scan runner's.
type Runner struct {
	baseURL string
	token   string
	client  *http.Client
	backoff time.Duration
}

// NewRunner returns nil when no URL is configured: pictures are then absent (the pages keep the site's icon and
// name), never broken.
func NewRunner(baseURL, token string) *Runner {
	if baseURL == "" {
		return nil
	}
	return &Runner{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		// A backstop only: every call carries the job's own deadline.
		client:  &http.Client{Timeout: 90 * time.Second},
		backoff: busyBackoff,
	}
}

// Draw asks for the first screen of targetURL ("https://<host>/") and answers the WebP. A full runner is retried
// while the context leaves room for a picture; then ErrBusy.
func (r *Runner) Draw(ctx context.Context, targetURL string) ([]byte, error) {
	if r == nil {
		return nil, errors.New("sitepicture: no picture runner configured")
	}
	for {
		pic, busy, err := r.drawOnce(ctx, targetURL)
		if !busy {
			return pic, err
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < r.backoff+drawRoom {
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

func (r *Runner) drawOnce(ctx context.Context, targetURL string) ([]byte, bool, error) {
	body, _ := json.Marshal(struct {
		URL string `json:"url"`
	}{targetURL})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/picture", bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("sitepicture: building the request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	resp, err := r.client.Do(req)
	if err != nil {
		// The error names the runner's address, never the site's: the site is in the body.
		return nil, false, fmt.Errorf("sitepicture: runner request failed: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusServiceUnavailable:
		return nil, true, nil
	case http.StatusBadRequest:
		return nil, false, ErrRefused
	default:
		return nil, false, fmt.Errorf("sitepicture: runner answered %d", resp.StatusCode)
	}
	var payload struct {
		Picture *struct {
			Data   string `json:"data"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
			Status int    `json:"status"`
		} `json:"picture"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswerBytes)).Decode(&payload); err != nil || payload.Picture == nil {
		return nil, false, ErrNotAPicture
	}
	if payload.Picture.Status < 200 || payload.Picture.Status > 299 {
		return nil, false, ErrNotAPage
	}
	raw, err := base64.StdEncoding.DecodeString(payload.Picture.Data)
	if err != nil {
		return nil, false, ErrNotAPicture
	}
	// Only a screenshot's shape, served in WebP's simple form (webp.go): never the runner's bytes as they came.
	pic, err := simpleWebP(raw)
	if err != nil || len(pic) > MaxPictureBytes {
		return nil, false, ErrNotAPicture
	}
	return pic, false, nil
}
