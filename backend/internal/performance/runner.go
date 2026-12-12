package performance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/installcheck"
	"github.com/ciphera/pulse-backend/internal/sitescan"
)

// * DefaultRunTimeout bounds a single Lighthouse run end to end.
// *
// * 🔑 IT IS ONE HALF OF A BUDGET WHOSE OTHER HALF LIVES IN runner/budget.mjs,
// * and the two must agree. The runner's worst case for ONE run is its Chrome
// * launch ceiling (30s) PLUS its Lighthouse ceiling (120s) = 150s — the launch
// * is raced separately and before the run, so they are additive. This is that
// * 150s plus 5s of HTTP overhead.
// *
// * It was 180s, described as "the runner's own 120s ceiling plus room for
// * queueing". That description was wrong twice: the runner's ceiling is 150s
// * not 120s, so the room for queueing was 30s against a run ahead that could
// * legitimately take 150s. The runner advertised eight queue slots the client
// * could never reach, so instead of a 503 saying "busy, not broken" the caller
// * timed out — and three timed-out runs write a status='error' row against a
// * perfectly healthy site. The runner now admits only what this budget can
// * actually wait out (runner/budget.mjs derives MAX_QUEUE from it).
// *
// * It also has to fit the sweep: RunsPerCheck (3) x 155s = 465s of RUN time,
// * inside the 8-minute strategyBudget. At the old 180s it did not — 3 x 180 =
// * 540s — so a slow site silently got two runs and a "median" of two samples.
// *
// * ⚠️ That arithmetic covers RUNNING only. Busy waiting (maxBusyWait, below) is
// * additional, so a check that collides on every attempt can exceed the strategy
// * budget. It degrades rather than overruns: RunAndStore's minRunBudget guard
// * declines to start a run it cannot finish, so the check lands with runs=1 or
// * runs=2 — recorded on the row, visible on the page, and honest. That is the
// * cheaper of the two wrong answers; the alternative is an error row for a site
// * that is fine.
const DefaultRunTimeout = 155 * time.Second

// * runnerBusyBackoff is how long to wait between attempts when the runner is
// * busy.
// *
// * A 503 from the runner means BUSY, NOT BROKEN: another check is mid-run and
// * the serialisation is doing its job. Consuming one of the three runs on it
// * would convert a scheduling collision into a degraded or failed check for a
// * site that is fine, which is precisely the failure this budget work exists to
// * remove. Retrying inside one attempt keeps the attempt count meaning
// * "measurements we tried to take".
const runnerBusyBackoff = 5 * time.Second

// * maxBusyWait is the longest ONE Run may spend waiting for the runner's
// * serialised slot.
// *
// * 🔑 IT IS A WALL-CLOCK BUDGET, NOT A RETRY COUNT, and the difference is the
// * whole point. A fixed 3 retries gave 15s of patience per run and 45s per
// * check — against a collision that lasts as long as the run ahead, measured at
// * ~20s in production and up to 150s in the worst case. So the common case (a
// * scheduled sweep and a manual check overlapping) exhausted all three runs on
// * 503s and wrote a status='error' row for a perfectly healthy site, plus the
// * both-strategies-failed operations alert. That is worse than the timeout it
// * replaced: it is the SAME wrong answer, delivered faster.
// *
// * 90s outlasts a typical run several times over. It does not outlast the 150s
// * worst case on purpose — beyond this the honest report is "we could not get a
// * slot", and the check still degrades to fewer runs rather than to a failure,
// * because each run is retried independently.
const maxBusyWait = 90 * time.Second

// * minRunRoom is how much of the caller's remaining budget must survive a busy
// * wait for the wait to be worth doing. Waiting until there is no time left to
// * RUN is the one way to turn backpressure into a guaranteed failure.
const minRunRoom = 60 * time.Second

// * maxRunnerErrorBody caps how much of a runner error response is quoted into
// * the stored error text. The message ends up in a customer-visible status line,
// * so an unbounded upstream body must not become the page's headline.
const maxRunnerErrorBody = 400

// ErrRunnerBusy is the runner's 503: its serial slot is taken. Busy, not broken: the caller asks again later rather
// than reporting the page, the check or the report as failed.
var ErrRunnerBusy = errors.New("runner busy")

// * Runner calls the self-hosted Lighthouse runner service.
// *
// * It replaces the Google PageSpeed Insights client (decision D1). PSI is
// * itself Lighthouse, so the wire shape is unchanged — what changes is that we
// * now control and PIN the version, get a real error instead of a rate limit,
// * and no longer send every customer's domain to a US API on a schedule.
type Runner struct {
	baseURL string
	token   string
	client  *http.Client

	// * busyBackoff and busyWaitBudget are fields rather than constants so tests
	// * can drive the retry path without actually sleeping. The alternative is a
	// * unit test that spends a real 90 seconds waiting, which is both how this
	// * was noticed and the reason nobody would run it locally.
	busyBackoff    time.Duration
	busyWaitBudget time.Duration
}

// * NewRunner builds a runner client, or returns nil when no URL is configured.
// * The nil-client idiom matches internal/relay: callers hold a possibly-nil
// * *Runner and the boot path decides whether the feature exists at all.
func NewRunner(baseURL, token string) *Runner {
	if baseURL == "" {
		return nil
	}
	return &Runner{
		baseURL:        strings.TrimRight(baseURL, "/"),
		token:          token,
		client:         &http.Client{Timeout: DefaultRunTimeout},
		busyBackoff:    runnerBusyBackoff,
		busyWaitBudget: maxBusyWait,
	}
}

// * runnerErrorText pulls the runner's JSON `error` field out of a failure body,
// * falling back to the raw text. The runner answers errors as {"error": "..."},
// * and quoting the whole JSON envelope into a status line reads as a bug.
func runnerErrorText(raw []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil && payload.Error != "" {
		return payload.Error
	}
	return strings.TrimSpace(string(raw))
}

// * CaptureResult is one capture-only render: the full-page screenshot and its
// * dimensions, or the reason there is none. `busy` mirrors CheckResult's —
// * backpressure from the runner's serialised slot, retried inside Capture.
type CaptureResult struct {
	Screenshot string
	Width      int
	Height     int
	// * Quality is the runner's self-assessment of what actually painted.
	// * Zero-valued (Graded=false) when the runner predates the grading
	// * contract or could not grade — see ShouldRejectCapture, which treats
	// * ungraded as no-evidence rather than as a failure.
	Quality CaptureQuality
	Err     error
	busy    bool
}

// * Capture executes ONE capture-only render (the runner's /capture: same
// * Chrome, same emulation, only the full-page-screenshot audit). The 503
// * busy-wait contract is Run's: a collision with an in-flight run means wait,
// * not fail — see runnerBusyBackoff and maxBusyWait.
func (r *Runner) Capture(ctx context.Context, targetURL string, strategy string) CaptureResult {
	if r == nil {
		return CaptureResult{Err: fmt.Errorf("capture: lighthouse runner is not configured")}
	}

	var (
		result  CaptureResult
		waited  time.Duration
		started = time.Now()
	)
	for {
		result = r.captureOnce(ctx, targetURL, strategy)
		if !result.busy {
			result.busy = false
			return result
		}

		waited = time.Since(started)
		if waited+r.busyBackoff > r.busyWaitBudget {
			result.busy = false
			return result
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline)-r.busyBackoff < minRunRoom {
			result.busy = false
			return result
		}

		timer := time.NewTimer(r.busyBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			result.busy = false
			return result
		case <-timer.C:
		}
	}
}

// * captureOnce is a single request/response exchange with the runner's
// * /capture endpoint.
func (r *Runner) captureOnce(ctx context.Context, targetURL string, strategy string) CaptureResult {
	body, err := json.Marshal(map[string]string{"url": targetURL, "strategy": strategy})
	if err != nil {
		return CaptureResult{Err: fmt.Errorf("capture: failed to encode request: %w", err)}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/capture", bytes.NewReader(body))
	if err != nil {
		return CaptureResult{Err: fmt.Errorf("capture: failed to create request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return CaptureResult{Err: fmt.Errorf("capture: runner request failed: %w", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRunnerErrorBody))
		out := CaptureResult{Err: fmt.Errorf("capture: runner returned %d: %s", resp.StatusCode, runnerErrorText(raw))}
		out.busy = resp.StatusCode == http.StatusServiceUnavailable
		return out
	}

	var payload struct {
		LighthouseVersion string `json:"lighthouseVersion"`
		Screenshot        struct {
			Data    string         `json:"data"`
			Width   int            `json:"width"`
			Height  int            `json:"height"`
			Quality CaptureQuality `json:"quality"`
		} `json:"screenshot"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return CaptureResult{Err: fmt.Errorf("capture: failed to decode runner response: %w", err)}
	}
	// * A 200 with no image is not a usable capture — the runner enforces this
	// * too (502), so reaching here means a contract break. Fail loudly.
	if payload.Screenshot.Data == "" {
		return CaptureResult{Err: fmt.Errorf("capture: runner response carried no screenshot")}
	}
	return CaptureResult{
		Screenshot: payload.Screenshot.Data,
		Width:      payload.Screenshot.Width,
		Height:     payload.Screenshot.Height,
		Quality:    payload.Screenshot.Quality,
	}
}

// runnerNoAnswerText are the runner's own words for an address whose name did not resolve: its check refuses such an
// address before any browser opens it (runner/public-address.mjs, assertPublicTarget).
var runnerNoAnswerText = []string{"dns lookup failed for ", "dns lookup returned no records for "}

// NoAnswer reports whether a runner's error says the address it was asked to open gave no answer: the runner's own
// lookup failed, or the browser named no name, no connection or no TLS session (installcheck.NoAnswerReason). An error
// reaching the runner itself, a busy runner, a page that answered with an error status or ran out of time is not one.
// The install check, the daily picture and the speed checks then open the address's twin (sitescan.Twin).
func NoAnswer(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	for _, w := range runnerNoAnswerText {
		if strings.Contains(text, w) {
			return true
		}
	}
	for _, word := range strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == ',' || r == ';' || r == '(' || r == ')' || r == '"' }) {
		if strings.HasPrefix(word, "net::ERR_") && installcheck.NoAnswerReason(strings.TrimRight(word, ".:")) {
			return true
		}
	}
	return false
}

// TwinTarget is the homepage URL of targetURL's twin ("https://www.example.com" for "https://example.com" and the
// reverse), or "" when targetURL is no https URL with a host.
func TwinTarget(targetURL string) string {
	u, err := url.Parse(targetURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || !strings.Contains(u.Hostname(), ".") {
		return ""
	}
	return "https://" + sitescan.Twin(u.Hostname())
}
