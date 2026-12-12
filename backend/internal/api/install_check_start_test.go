package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
)

// icRedisAway fails the commands that come after a check's claim, once armed: the separate write of the running
// state and the release of the claim, as when Redis goes away (or the pod ends) right after answering the claim. It
// sees every command, so a test can also say what a start sent.
type icRedisAway struct {
	mu    sync.Mutex
	armed bool
	sent  []string
}

func (h *icRedisAway) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *icRedisAway) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.mu.Lock()
		armed := h.armed
		if name := strings.ToLower(cmd.Name()); name != "hello" && name != "client" {
			h.sent = append(h.sent, name)
		}
		h.mu.Unlock()
		if armed {
			name := strings.ToLower(cmd.Name())
			args := cmd.Args()
			key := ""
			if len(args) > 1 {
				key, _ = args[1].(string)
			}
			if (name == "set" && strings.HasPrefix(key, installCheckKeyPrefix)) || (name == "del" && strings.HasPrefix(key, installCheckLockPrefix)) {
				err := errors.New("i/o timeout")
				cmd.SetErr(err)
				return err
			}
		}
		return next(ctx, cmd)
	}
}

func (h *icRedisAway) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// * A check's claim and its "running" state are written in ONE step (installCheckStart; R92, 12-12-2026). As two
// * steps, a start that Redis answered the claim of and then went away from (or a pod that ended between the two)
// * kept the claim with no state beside it for installCheckLockTTL: every start in that time was answered "a check
// * runs already" (409) for a check that never ran, and the page showed no check at all. The answers stay what they
// * were: 202 with the running state, 409 with the kept check, 503 when Redis does not answer.
// *
// * MUTATION CHECK: claim with SETNX and write the state with a SET of its own again and the claim outlives the
// * failed start (the second start answers 409 for nothing); write the state outside the script and the start sends
// * a SET of its own.
func TestInstallCheckClaimAndRunningStateAreOneStep(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org-1"
	release := make(chan struct{})
	r, rdb := icRouterFor(t, &icChecker{raw: raw, release: release}, "org-1", &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID})
	away := &icRedisAway{armed: true}
	rdb.AddHook(away)
	side := redis.NewClient(&redis.Options{Addr: rdb.Options().Addr})
	t.Cleanup(func() { _ = side.Close() })
	ctx := context.Background()
	held := func() (claim, state bool) {
		return side.Exists(ctx, installCheckLockKey(icSiteID, "ciphera.net")).Val() == 1,
			side.Exists(ctx, installCheckKeyPrefix+icSiteID).Val() == 1
	}

	code, st := icDo(r, http.MethodPost)
	away.mu.Lock()
	away.armed = false
	sent := strings.Join(away.sent, ",")
	away.mu.Unlock()
	if claim, state := held(); claim != state {
		t.Fatalf("the start answered %d and left the claim held: %v, the running state kept: %v; a claim never stands without its check", code, claim, state)
	}
	if strings.Contains(sent, "setnx") || strings.Contains(sent, "set,") || strings.HasSuffix(sent, "set") {
		t.Errorf("the start sent %s: the claim and the running state went in more than one step", sent)
	}
	if code != http.StatusAccepted || st.Status != "running" || st.Host != "ciphera.net" {
		t.Fatalf("the start answered %d %+v, want 202 with the running check", code, st)
	}
	// * Today's answers: a second start while it runs is shown that check (409), and once it ended a new one starts.
	if code, st := icDo(r, http.MethodPost); code != http.StatusConflict || st.Status != "running" {
		t.Errorf("a second start while the check runs answered %d %+v, want 409 with the running check", code, st)
	}
	close(release)
	icWaitFor(t, r, "done")
	if claim, _ := held(); claim {
		t.Fatal("the claim is held after the check ended")
	}
	if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted {
		t.Errorf("a start after the check ended answered %d, want 202", code)
	}
}

// * A start that Redis does not answer starts nothing and says so: 503, as before.
func TestInstallCheckStartWithoutRedisIsAFault(t *testing.T) {
	orgID := "org-1"
	r, rdb := icRouterFor(t, &icChecker{}, "org-1", &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID})
	_ = rdb.Close()
	if code, _ := icDo(r, http.MethodPost); code != http.StatusServiceUnavailable {
		t.Fatalf("a start without Redis answered %d, want 503", code)
	}
}

// * A check whose final step never comes (the process ends mid-check, a deploy's drain is shorter than a check; or a
// * start whose answer was lost and was told 503 while its step ran) must not stand as "running" for a day: the page
// * then shows a check under way, keeps "Check now" off, and the setup screen starts no check of its own. The running
// * state is kept exactly as long as the check's claim (installCheckLockTTL), so when the claim's time is up the site
// * shows no check and a new one starts. A finished check's result is still kept for installCheckTTL.
// *
// * MUTATION CHECK: keep the running state for installCheckTTL again and the site still reads "running" after the
// * claim's time.
func TestARunningCheckThatNeverEndsIsGoneWithItsClaim(t *testing.T) {
	raw, err := os.ReadFile("../installcheck/testdata/pass.json")
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org-1"
	release := make(chan struct{})
	r, _, mr := icRouterWithServer(t, &icChecker{raw: raw, release: release}, "org-1", &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID})
	t.Cleanup(func() { close(release) })

	if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Status != "running" {
		t.Fatalf("the start answered %d %+v, want 202 with the running check", code, st)
	}
	// * The check's final step never comes: its runner call never returns. The claim's time passes.
	mr.FastForward(installCheckLockTTL + time.Second)
	if code, st := icDo(r, http.MethodGet); code != http.StatusOK || st.Status != "none" {
		t.Errorf("after the claim's time the site shows %d %+v; want no check, not one that runs for a day", code, st)
	}
	if code, st := icDo(r, http.MethodPost); code != http.StatusAccepted || st.Status != "running" {
		t.Errorf("a start after the claim's time answered %d %+v, want 202 with a new running check", code, st)
	}
}
