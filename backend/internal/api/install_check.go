package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/installcheck"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/safelog"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * The install check (16-11-2026, option B; an internal note):
// * "Check now" on Settings → General → Tracking script. The runner opens the site's homepage in a test
// * browser and answers the visit itself, so nothing is counted; installcheck turns what it saw into
// * four steps. For every team since 23-11-2026 (it was a beta behind the install-check flag).
// *
// * The latest check per site lives in Redis for a day. It is a fact about a moment, so losing it costs
// * the customer one "Check now", never a wrong answer.

// InstallChecker is the runner's /verify (performance.Runner.Verify).
type InstallChecker interface {
	Verify(ctx context.Context, targetURL string) (json.RawMessage, error)
}

const (
	installCheckKeyPrefix  = "install-check:"
	installCheckLockPrefix = "install-check-lock:"
	installCheckTTL        = 24 * time.Hour
	// * The job's whole budget: the runner's 45 s plus at most one job in flight ahead of it (runner/job-queue.mjs)
	// * and the busy retries. The lock lives a little longer, so a pod that died mid-check frees it on its own.
	installCheckBudget  = 150 * time.Second
	installCheckLockTTL = installCheckBudget + 10*time.Second
)

// InstallCheckState is what GET answers and the page draws.
type InstallCheckState struct {
	// running | done | error | none
	Status string `json:"status"`
	// Host is the site's address the check ran for, or is running for. Absent on "none".
	//
	// 🔴 A state is kept under the site's id, and a site's address can be changed until its first visit. A state for
	// another address than the site has now is never shown, and neither is one that names no address (kept before
	// 04-12-2026, or by a server of the older build; it runs out within installCheckTTL): installCheckFor.
	Host       string              `json:"host,omitempty"`
	StartedAt  *time.Time          `json:"started_at,omitempty"`
	FinishedAt *time.Time          `json:"finished_at,omitempty"`
	Passed     *bool               `json:"passed,omitempty"`
	Steps      []installcheck.Step `json:"steps,omitempty"`
	// Error is a code, never a sentence: "busy" (the test browser was taken) or "failed".
	Error string `json:"error,omitempty"`
}

// MountInstallCheck mounts the two routes. A nil checker (no runner configured) mounts
// nothing, so the feature is absent rather than broken.
func MountInstallCheck(g *gin.RouterGroup, db SiteAccessStore, rdb *redis.Client,
	checker InstallChecker, requirePerm func(permissions.Permission) gin.HandlerFunc) bool {
	if checker == nil || rdb == nil {
		slog.Warn("install check routes are OFF: no lighthouse runner or no Redis")
		return false
	}
	g.GET("/sites/:id/install-check", GetInstallCheckHandler(db, rdb))
	g.POST("/sites/:id/install-check", requirePerm(permissions.SitesEdit), StartInstallCheckHandler(db, rdb, checker))
	return true
}

// installCheckLockKey is the lock of one site's check OF ONE ADDRESS. The address is in the key so that a check of
// the address a site left, which may run on for installCheckBudget, neither holds up a check of the address the site
// has now nor releases that check's lock when it ends.
func installCheckLockKey(siteID, host string) string {
	return installCheckLockPrefix + siteID + ":" + host
}

// installCheckFor is the state to show for site: st itself when it was kept for the address the site has now, and
// otherwise no check at all.
//
// The reader decides, on purpose. A check started for the old address can finish after a change of address and
// write its result then, when the change's own delete of the kept state failed; no order of writes can prevent
// that, and this cannot be outrun.
//
// 🔴 A state that names NO address is not shown either. Nothing says which address it was made for: it was kept
// before 04-12-2026, or by a server of the older build while a release rolled out, and the site's address may
// have been changed since. Not showing it costs a person one "Check now"; showing it could put another address's
// result on the page.
func installCheckFor(st InstallCheckState, site *database.Site) InstallCheckState {
	if st.Status == "none" || st.Host == site.Domain {
		return st
	}
	return InstallCheckState{Status: "none"}
}

func readInstallCheck(ctx context.Context, rdb *redis.Client, siteID string) (InstallCheckState, error) {
	raw, err := rdb.Get(ctx, installCheckKeyPrefix+siteID).Bytes()
	if errors.Is(err, redis.Nil) {
		return InstallCheckState{Status: "none"}, nil
	}
	if err != nil {
		return InstallCheckState{}, err
	}
	var st InstallCheckState
	if err := json.Unmarshal(raw, &st); err != nil {
		return InstallCheckState{}, err
	}
	return st, nil
}

// installCheckStart starts a check in ONE step: it claims the check of the site's address and keeps the check's
// running state as the site's, both or neither (R92, 12-12-2026). KEYS[1] is the site's kept state, KEYS[2] the
// check's claim; ARGV[1] the running state, ARGV[2] the claim's seconds. It returns 1 when the check was claimed and
// its state kept, and 0, writing nothing, when the claim is held (a check of the address runs already).
//
// 🔴 Why one step. As two (a SETNX of the claim, then a SET of the state), a start that Redis answered the claim of
// and then went away from, or a pod that ended between the two, kept the claim with no state beside it for
// installCheckLockTTL: every start in that time was answered "a check runs already" for a check that never ran, and
// the page showed none. installCheckFinish is the same step at the other end.
//
// 🔴 The running state lives exactly as long as the claim (ARGV[2] for both), never installCheckTTL. A check whose
// final step never comes (the process ended mid-check: a deploy's drain is shorter than a check; or a start whose
// answer was lost and was told 503 while the step ran) would otherwise stand as "running" for a day, with "Check
// now" off and the setup screen starting no check. The final step comes within installCheckBudget, inside the
// claim's time, and writes the result for installCheckTTL.
var installCheckStart = redis.NewScript(`
if redis.call("SET", KEYS[2], "1", "NX", "EX", ARGV[2]) then
	redis.call("SET", KEYS[1], ARGV[1], "EX", ARGV[2])
	return 1
end
return 0
`)

// installCheckFinish ends a check in ONE step: it puts the check's final state in the place of ITS OWN running
// state, and of nothing else (the kept state is replaced only while it still is exactly what this check wrote when
// it started), and it releases the check's claim. KEYS[1] is the site's kept state, KEYS[2] the check's claim. It
// returns 1 when the state was written.
//
// 🔴 Why compared and not just written. A check runs for up to installCheckBudget, and meanwhile the site's address
// can be changed (which deletes the kept state) and a check of the new address started (which writes its own
// running state). The old check's result must then go nowhere: written, it would stand in the newer check's place,
// and the page would show no check at all until the newer one ended. Read-then-write could not hold that, because
// the change and the new start can both fall between the read and the write.
//
// 🔴 Why the claim goes in the same step. Released as a step of its own after the result was written, there is a
// moment in which a reader is shown "done" while the claim is still held, and a start in that moment is answered
// "a check runs already" for a check that has ended. In one step, whoever can read a check's result can start the
// next one. (The claim is this check's own until installCheckLockTTL, which is longer than the check may run.)
var installCheckFinish = redis.NewScript(`
local stored = 0
if redis.call("GET", KEYS[1]) == ARGV[1] then
	redis.call("SET", KEYS[1], ARGV[2], "EX", ARGV[3])
	stored = 1
end
redis.call("DEL", KEYS[2])
return stored
`)

// GetInstallCheckHandler answers the site's latest check, or {"status":"none"}.
func GetInstallCheckHandler(db SiteAccessStore, rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}
		st, err := readInstallCheck(c.Request.Context(), rdb, siteID)
		if err != nil {
			slog.Error("failed to read install check", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the check"})
			return
		}
		c.JSON(http.StatusOK, installCheckFor(st, site))
	}
}

// StartInstallCheckHandler starts a check and answers 202 with the running state. One check per site and address
// at a time: a second start while one runs answers 409 with that check's state, so a double click shows the same
// check rather than an error.
func StartInstallCheckHandler(db SiteAccessStore, rdb *redis.Client, checker InstallChecker) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, db, siteID)
		if site == nil {
			return
		}
		st, outcome := startInstallCheck(c.Request.Context(), rdb, checker, site)
		switch outcome {
		case installCheckStarted:
			c.JSON(http.StatusAccepted, st)
		case installCheckAlreadyRunning:
			c.JSON(http.StatusConflict, st)
		default:
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Cannot start a check right now, please try again shortly"})
		}
	}
}

// installCheckOutcome is how a start of a site's check ended.
type installCheckOutcome int

const (
	// installCheckStarted: the check runs; the state returned is its running state.
	installCheckStarted installCheckOutcome = iota
	// installCheckAlreadyRunning: a check of the site's address runs already; the state returned is the site's
	// kept check, as a reader would be shown it.
	installCheckAlreadyRunning
	// installCheckStoreFault: Redis did not answer. Nothing was started.
	installCheckStoreFault
)

// startInstallCheck claims the check of the address site has now and starts it in the background. A member's "Check now"
// (StartInstallCheckHandler) starts a check through it: one claim per site and address, one budget, one way of
// keeping the result.
//
// 🔴 What the runner opens is "https://" and site.Domain, read from the site's own row by the caller. Nothing of a
// request reaches it: this function takes no address.
func startInstallCheck(ctx context.Context, rdb *redis.Client, checker InstallChecker, site *database.Site) (InstallCheckState, installCheckOutcome) {
	siteID, domain, siteKey := site.ID, site.Domain, site.SiteKey
	// * The caller refuses before this when there is no test browser or no Redis (the member's routes are not even
	// * mounted then). Held here too, because the check runs in a goroutine of its own, where a nil test browser
	// * would not fail one request: it would end the whole process.
	if checker == nil || rdb == nil {
		slog.Error("an install check was asked for without a test browser or Redis", "siteID", siteID)
		return InstallCheckState{}, installCheckStoreFault
	}
	lockKey := installCheckLockKey(siteID, domain)
	alreadyRunning := func() (InstallCheckState, installCheckOutcome) {
		st, _ := readInstallCheck(ctx, rdb, siteID)
		return installCheckFor(st, site), installCheckAlreadyRunning
	}
	started := time.Now().UTC()
	running := InstallCheckState{Status: "running", Host: domain, StartedAt: &started}
	runningRaw, err := json.Marshal(running)
	if err != nil {
		slog.Error("failed to record install check", "error", err, "siteID", siteID)
		return InstallCheckState{}, installCheckStoreFault
	}
	// * The claim and the running state, in one step (installCheckStart).
	claimed, err := installCheckStart.Run(ctx, rdb, []string{installCheckKeyPrefix + siteID, lockKey},
		runningRaw, int(installCheckLockTTL.Seconds())).Int()
	if err != nil {
		// * Whether the step ran is not known. No check is started by this request either way, and a step that did
		// * run left a claim with its running state beside it, both of which end with the claim's TTL.
		slog.Error("failed to claim install check", "error", err, "siteID", siteID)
		return InstallCheckState{}, installCheckStoreFault
	}
	if claimed == 0 {
		// * Another start won the claim: its check is the one that runs.
		return alreadyRunning()
	}

	go func() {
		bg, cancel := context.WithTimeout(context.Background(), installCheckBudget)
		defer cancel()
		// * The claim goes with the final state, in one step (installCheckFinish). This release is for the ways out
		// * that never reach that step, and for a step that failed. On a context of its own: bg is expired exactly
		// * when the check overran.
		defer func() {
			wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer wcancel()
			rdb.Del(wctx, lockKey)
		}()
		final := runInstallCheck(bg, checker, siteID, domain, siteKey, started)
		finalRaw, err := json.Marshal(final)
		if err != nil {
			slog.Error("failed to store install check", "error", err, "siteID", siteID)
			return
		}
		wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer wcancel()
		// * The result takes the place of this check's own running state, and only of that, and the claim is
		// * released with it (installCheckFinish). When the site's address was changed while it ran, that state is
		// * gone or another check's by now.
		stored, err := installCheckFinish.Run(wctx, rdb, []string{installCheckKeyPrefix + siteID, lockKey},
			runningRaw, finalRaw, int(installCheckTTL.Seconds())).Int()
		switch {
		case err != nil:
			slog.Error("failed to store install check", "error", err, "siteID", siteID)
		case stored == 0:
			slog.Info("install check dropped: it is no longer the site's running check", "siteID", siteID)
		}
	}()

	return running, installCheckStarted
}

// runInstallCheck runs one check of site siteID at domain (its key siteKey, which a tag naming an old address still
// carries: installcheck.Evaluate) and returns its final state; every failure is a state, never a panic. Its log lines name the site by its id and never by its address (R90): a failure is logged as its cause's
// class, because the runner's error text names the address.
//
// A site that answers only on www., or only without it (R90, 10-12-2026): when the address gives no answer at all (its
// name does not resolve, no connection, no TLS session: installcheck.Unanswered, performance.NoAnswer), the check opens
// its twin (sitescan.Twin), and the twin's evidence is judged when the twin answered. A page that answered with an
// error status is an answer and is judged as it is. The state keeps the site's address as its host.
func runInstallCheck(ctx context.Context, checker InstallChecker, siteID, domain, siteKey string, started time.Time) InstallCheckState {
	raw, err := checker.Verify(ctx, "https://"+domain)
	if installCheckUnanswered(raw, err) {
		if twinRaw, twinErr := checker.Verify(ctx, "https://"+sitescan.Twin(domain)); twinErr == nil && !installCheckUnanswered(twinRaw, nil) {
			raw, err = twinRaw, nil
			slog.Info("install check: the address gave no answer, its twin did", "siteID", siteID)
		}
	}
	finished := time.Now().UTC()
	st := InstallCheckState{Host: domain, StartedAt: &started, FinishedAt: &finished}
	if err != nil {
		st.Status = "error"
		st.Error = "failed"
		if errors.Is(err, performance.ErrRunnerBusy) {
			st.Error = "busy"
		}
		slog.Warn("install check did not run", "siteID", siteID, "outcome", st.Error, "cause", safelog.RequestCause(err))
		return st
	}
	ev, err := installcheck.Parse(raw)
	if err != nil {
		st.Status, st.Error = "error", "failed"
		slog.Error("install check evidence unreadable", "siteID", siteID, "error", err)
		return st
	}
	res := installcheck.Evaluate(ev, domain, siteKey)
	st.Status = "done"
	st.Passed = &res.Passed
	st.Steps = res.Steps
	slog.Info("install check finished", "siteID", siteID, "passed", res.Passed, "duration_ms", finished.Sub(started).Milliseconds())
	return st
}

// installCheckUnanswered reports whether one /verify of an address says it gave no answer at all: the runner refused it
// for a name that did not resolve (an older runner answers so), or the evidence says the browser got no answer.
func installCheckUnanswered(raw json.RawMessage, err error) bool {
	if err != nil {
		return performance.NoAnswer(err)
	}
	ev, perr := installcheck.Parse(raw)
	return perr == nil && installcheck.Unanswered(ev)
}
