package performance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// * verifyBusyWait bounds how long an install check retries a full runner queue. A person is waiting on
// * the settings page, so it is far shorter than a scheduled run's maxBusyWait.
const verifyBusyWait = 20 * time.Second

// * Verify runs ONE install check on the runner's /verify (16-11-2026,
// * an internal note): the homepage opened in a test browser, the
// * visit answered there so nothing is counted. It returns the runner's evidence as it came; the
// * installcheck package reads it. The runner puts a check ahead of waiting jobs (runner/job-queue.mjs),
// * so it waits for at most the job in flight.
func (r *Runner) Verify(ctx context.Context, targetURL string) (json.RawMessage, error) {
	if r == nil {
		return nil, fmt.Errorf("verify: lighthouse runner is not configured")
	}
	deadline := time.Now().Add(verifyBusyWait)
	for {
		ev, busy, err := r.verifyOnce(ctx, targetURL, false)
		if !busy {
			return ev, err
		}
		if time.Now().Add(r.busyBackoff).After(deadline) {
			return nil, ErrRunnerBusy
		}
		timer := time.NewTimer(r.busyBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// * VerifyInBackground runs ONE install check for a job nobody waits on: the look before an install reminder
// * (internal/jobs/install_look_job.go, 08-12-2026). One attempt, and ErrRunnerBusy at once when the runner is taken: the
// * job tries again at its next pass, and a person's "Check now", a Performance check or a picture never waits behind
// * it. The request is marked background, so the runner puts it behind every job already waiting instead of ahead of
// * them, and leaves the address out of its log lines (runner/verify-page.mjs, verifyRequest). An older runner ignores
// * the mark and runs it as it runs "Check now".
func (r *Runner) VerifyInBackground(ctx context.Context, targetURL string) (json.RawMessage, error) {
	if r == nil {
		return nil, fmt.Errorf("verify: lighthouse runner is not configured")
	}
	ev, busy, err := r.verifyOnce(ctx, targetURL, true)
	if busy {
		return nil, ErrRunnerBusy
	}
	return ev, err
}

// * verifyOnce asks the runner's /verify once. background marks a check nobody waits on ({"background": true}); a
// * person's check sends the body it always sent.
func (r *Runner) verifyOnce(ctx context.Context, targetURL string, background bool) (json.RawMessage, bool, error) {
	request := map[string]any{"url": targetURL}
	if background {
		request["background"] = true
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, false, fmt.Errorf("verify: failed to encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/verify", bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("verify: failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("verify: runner request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable {
		return nil, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRunnerErrorBody))
		return nil, false, fmt.Errorf("verify: runner returned %d: %s", resp.StatusCode, runnerErrorText(raw))
	}
	var payload struct {
		Evidence json.RawMessage `json:"evidence"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&payload); err != nil {
		return nil, false, fmt.Errorf("verify: failed to decode runner response: %w", err)
	}
	if len(payload.Evidence) == 0 || string(payload.Evidence) == "null" {
		return nil, false, fmt.Errorf("verify: runner response carried no evidence")
	}
	return payload.Evidence, false, nil
}
