//go:build !community

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dittofeed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// feedStore is lifecycle_feed_state and the workspaces, in memory.
type feedStore struct {
	workspaces []database.LifecycleFeedWorkspace
	state      map[string]database.LifecycleFeedState
	exists     map[string]bool
	recordErr  error
	facts      map[string]*database.SegmentFacts
	factsErr   error
	// workspacesErr and stateErr fail those two reads, for the stray sweep's own (a pass's would fail first).
	workspacesErr error
	stateErr      error
}

func newFeedStore(ws ...database.LifecycleFeedWorkspace) *feedStore {
	s := &feedStore{workspaces: ws, state: map[string]database.LifecycleFeedState{}, exists: map[string]bool{}}
	for _, w := range ws {
		s.exists[w.OrganizationID] = true
	}
	return s
}

func (s *feedStore) ListSegmentFacts(context.Context, time.Time, int) (map[string]*database.SegmentFacts, error) {
	return s.facts, s.factsErr
}

// addWorkspace is a workspace created now.
func (s *feedStore) addWorkspace(id string) {
	s.workspaces = append(s.workspaces, database.LifecycleFeedWorkspace{OrganizationID: id})
	s.exists[id] = true
}

func (s *feedStore) ListLifecycleFeedWorkspaces(context.Context) ([]database.LifecycleFeedWorkspace, error) {
	if s.workspacesErr != nil {
		return nil, s.workspacesErr
	}
	var out []database.LifecycleFeedWorkspace
	for _, w := range s.workspaces {
		if s.exists[w.OrganizationID] {
			out = append(out, w)
		}
	}
	return out, nil
}

func (s *feedStore) ListLifecycleFeedState(context.Context) ([]database.LifecycleFeedState, error) {
	if s.stateErr != nil {
		return nil, s.stateErr
	}
	var out []database.LifecycleFeedState
	for id, st := range s.state {
		st.WorkspaceExists = s.exists[id]
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OrganizationID < out[j].OrganizationID })
	return out, nil
}

func (s *feedStore) RecordLifecycleFeedSent(_ context.Context, orgID, hash string, at time.Time) error {
	if s.recordErr != nil {
		return s.recordErr
	}
	s.state[orgID] = database.LifecycleFeedState{OrganizationID: orgID, TraitsHash: hash, SentAt: at}
	return nil
}

func (s *feedStore) ForgetLifecycleFeedWorkspace(_ context.Context, orgID string) error {
	if !s.exists[orgID] {
		delete(s.state, orgID)
	}
	return nil
}

// feedSender is Dittofeed, recording what it was told. It holds users, as the real one does: ListUserIDs reads them and
// DeleteUsers removes the ones it erases.
type feedSender struct {
	identified [][]dittofeed.Identify
	deleted    [][]string
	idErr      error
	delErr     error
	users      []string
	listErr    error
	// lists and delCalls count the requests, whatever their answer.
	lists    int
	delCalls int
	// delFailFirst fails the first DeleteUsers and then works again.
	delFailFirst bool
	// onList runs as Dittofeed is read, to change what Pulse holds at that instant.
	onList func()
}

func (f *feedSender) Identify(_ context.Context, msgs []dittofeed.Identify) error {
	if f.idErr != nil {
		return f.idErr
	}
	f.identified = append(f.identified, msgs)
	return nil
}

func (f *feedSender) DeleteUsers(_ context.Context, ids []string) error {
	f.delCalls++
	if f.delFailFirst {
		f.delFailFirst = false
		return errors.New("503")
	}
	if f.delErr != nil {
		return f.delErr
	}
	f.deleted = append(f.deleted, ids)
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	var kept []string
	for _, u := range f.users {
		if !gone[u] {
			kept = append(kept, u)
		}
	}
	f.users = kept
	return nil
}

func (f *feedSender) ListUserIDs(context.Context) ([]string, error) {
	f.lists++
	if f.onList != nil {
		f.onList()
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]string(nil), f.users...), nil
}

func (f *feedSender) sentTo() []string {
	var ids []string
	for _, b := range f.identified {
		for _, m := range b {
			ids = append(ids, m.UserID)
		}
	}
	sort.Strings(ids)
	return ids
}

func feedJob(store *feedStore, sender *feedSender, now *time.Time) *LifecycleFeedJob {
	j := newLifecycleFeedJob(store, sender, nil, featurestest.New())
	j.now = func() time.Time { return *now }
	n := 0
	j.newID = func() string { n++; return fmt.Sprintf("msg-%d", n) }
	return j
}

func tptr(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func TestLifecycleFeedSendsOnceThenOnlyWhatChanged(t *testing.T) {
	now := *tptr("2026-11-05T10:00:00Z")
	store := newFeedStore(
		database.LifecycleFeedWorkspace{OrganizationID: "org-a", Sites: 1},
		database.LifecycleFeedWorkspace{OrganizationID: "org-b", Sites: 0},
	)
	sender := &feedSender{}
	j := feedJob(store, sender, &now)

	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sender.sentTo(); fmt.Sprint(got) != "[org-a org-b]" {
		t.Fatalf("first pass sent to %v, want both", got)
	}
	if len(store.state) != 2 {
		t.Fatalf("state rows = %d, want 2", len(store.state))
	}

	// * Nothing changed, 15 minutes later: nothing is sent.
	now = now.Add(15 * time.Minute)
	sender.identified = nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sender.identified) != 0 {
		t.Fatalf("an unchanged pass sent %v", sender.sentTo())
	}

	// * One workspace changes: only it is sent.
	store.workspaces[1].Sites = 1
	sender.identified = nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sender.sentTo(); fmt.Sprint(got) != "[org-b]" {
		t.Fatalf("after a change sent to %v, want only org-b", got)
	}

	// * A day after its last send an unchanged workspace is sent again: Dittofeed converges after a loss.
	now = now.Add(24 * time.Hour)
	sender.identified = nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sender.sentTo(); fmt.Sprint(got) != "[org-a org-b]" {
		t.Fatalf("the daily refresh sent to %v, want both", got)
	}
}

func TestLifecycleFeedRecordsNothingDittofeedRefused(t *testing.T) {
	now := *tptr("2026-11-05T10:00:00Z")
	store := newFeedStore(database.LifecycleFeedWorkspace{OrganizationID: "org-a"})
	sender := &feedSender{idErr: errors.New("401")}
	j := feedJob(store, sender, &now)

	before := testutil.ToFloat64(metrics.LifecycleFeedLastSuccess)
	if err := j.runOnce(context.Background()); err == nil {
		t.Fatal("a refused batch was reported as a clean pass")
	}
	if len(store.state) != 0 {
		t.Fatalf("a refused send was recorded: %v", store.state)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) != before {
		t.Error("the heartbeat advanced on a pass that delivered nothing")
	}

	// * Dittofeed back: the next pass sends it.
	sender.idErr = nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sender.sentTo(); fmt.Sprint(got) != "[org-a]" {
		t.Fatalf("the retry sent to %v", got)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) == before {
		t.Error("the heartbeat did not advance on a clean pass")
	}
}

func TestLifecycleFeedErasesADeletedWorkspaceThenForgetsIt(t *testing.T) {
	now := *tptr("2026-11-05T10:00:00Z")
	store := newFeedStore(
		database.LifecycleFeedWorkspace{OrganizationID: "org-a"},
		database.LifecycleFeedWorkspace{OrganizationID: "org-gone"},
	)
	sender := &feedSender{}
	j := feedJob(store, sender, &now)
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// * The workspace is deleted. Dittofeed refuses the erasure first: the row stays, the pass is not clean.
	store.exists["org-gone"] = false
	sender.delErr = errors.New("503")
	if err := j.runOnce(context.Background()); err == nil {
		t.Fatal("a failed erasure was reported as a clean pass")
	}
	if _, ok := store.state["org-gone"]; !ok {
		t.Fatal("the row of a workspace Dittofeed did not erase was forgotten")
	}
	if v := testutil.ToFloat64(metrics.LifecycleFeedErasuresPending); v != 1 {
		t.Errorf("erasures pending = %v, want 1", v)
	}

	// * Then it succeeds: erased, forgotten, nothing pending, and the live workspace untouched.
	sender.delErr = nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[org-gone]" {
		t.Fatalf("deleted = %v, want [[org-gone]]", sender.deleted)
	}
	if _, ok := store.state["org-gone"]; ok {
		t.Error("the erased workspace is still remembered")
	}
	if _, ok := store.state["org-a"]; !ok {
		t.Error("the live workspace's row was touched")
	}
	if v := testutil.ToFloat64(metrics.LifecycleFeedErasuresPending); v != 0 {
		t.Errorf("erasures pending = %v, want 0", v)
	}
}

// ---- The stray sweep: Dittofeed users that are no workspace (an erased id a journey run wrote back under).

// strayRig is a feed job whose Dittofeed holds users and whose Pulse holds live workspaces, and its clock.
func strayRig(users []string, live ...string) (*LifecycleFeedJob, *feedStore, *feedSender, *time.Time) {
	now := *tptr("2026-11-11T10:00:00Z")
	var ws []database.LifecycleFeedWorkspace
	for _, id := range live {
		ws = append(ws, database.LifecycleFeedWorkspace{OrganizationID: id})
	}
	store := newFeedStore(ws...)
	sender := &feedSender{users: users}
	return feedJob(store, sender, &now), store, sender, &now
}

// strayIDs are n ids no workspace has.
func strayIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("stray-%03d", i+1)
	}
	return ids
}

// workspaceIDs are n ids of workspaces that exist.
func workspaceIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("org-%03d", i+1)
	}
	return ids
}

func strayCounts() map[string]float64 {
	out := map[string]float64{}
	for _, o := range []string{"erased", "error", "refused"} {
		out[o] = testutil.ToFloat64(metrics.LifecycleFeedStrayUsers.WithLabelValues(o))
	}
	return out
}

// strayMoved is how far each outcome of the stray counter has moved since before, as "erased=2 error=0 refused=0".
func strayMoved(before map[string]float64) string {
	now := strayCounts()
	return fmt.Sprintf("erased=%v error=%v refused=%v", now["erased"]-before["erased"], now["error"]-before["error"], now["refused"]-before["refused"])
}

// TestLifecycleFeedErasesStrayUsers: a pass erases the users that are no workspace, keeps the workspace and the probe's
// user, and still sends: the sweep is the end of the pass, never a reason to skip the rest of it.
func TestLifecycleFeedErasesStrayUsers(t *testing.T) {
	j, store, sender, _ := strayRig([]string{"org-a", "stray-1", ProbeUserID, "stray-2"}, "org-a")
	before := strayCounts()
	metrics.LifecycleFeedLastSuccess.Set(0)

	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[stray-1 stray-2]" {
		t.Fatalf("deleted = %v, want one batch of the two strays", sender.deleted)
	}
	if fmt.Sprint(sender.users) != fmt.Sprintf("[org-a %s]", ProbeUserID) {
		t.Errorf("Dittofeed still holds %v, want the workspace and the probe user", sender.users)
	}
	if _, ok := store.state["org-a"]; !ok {
		t.Error("the live workspace was not sent: the sweep must not cost the pass its sends")
	}
	if got := strayMoved(before); got != "erased=2 error=0 refused=0" {
		t.Errorf("stray counter moved %s, want erased=2 only", got)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) == 0 {
		t.Error("a pass whose sweep erased its strays did not advance the heartbeat")
	}
}

// TestLifecycleFeedStrayKeepsWhatIsNotStray: beside a real stray, each of these is a listed user the sweep must leave:
// a workspace Pulse holds, a row of the feed's memory (live or of a deleted workspace: erase() erases and forgets that
// one), and the latency probe's user.
func TestLifecycleFeedStrayKeepsWhatIsNotStray(t *testing.T) {
	for _, tc := range []struct {
		name string
		kept string
		prep func(*feedStore)
	}{
		{"a workspace Pulse holds", "org-held", func(s *feedStore) { s.addWorkspace("org-held") }},
		{"the feed-state row of a deleted workspace", "org-gone", func(s *feedStore) {
			s.state["org-gone"] = database.LifecycleFeedState{OrganizationID: "org-gone"}
		}},
		// * The workspace read keeps this one too, so it pins the behaviour and not the feed-state guard: the deleted one does.
		{"the feed-state row of a live workspace", "org-sent", func(s *feedStore) {
			s.addWorkspace("org-sent")
			s.state["org-sent"] = database.LifecycleFeedState{OrganizationID: "org-sent"}
		}},
		{"the latency probe's user", ProbeUserID, func(*feedStore) {}},
		{"the broadcasts' user", database.SystemBroadcastUserID, func(*feedStore) {}},
		{"the programme emails' user", database.SystemProgrammeUserID, func(*feedStore) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, store, sender, now := strayRig([]string{tc.kept, "org-b", "org-c", "stray-1"}, "org-b", "org-c")
			tc.prep(store)
			found, erased, err := j.eraseStrays(context.Background(), *now)
			if err != nil || found != 1 || erased != 1 {
				t.Fatalf("found %d erased %d err %v, want the one real stray found and erased", found, erased, err)
			}
			if len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[stray-1]" {
				t.Errorf("deleted = %v, want only [stray-1], never %s", sender.deleted, tc.kept)
			}
		})
	}
}

// TestLifecycleFeedStrayFailsClosed: a list or a read that fails ends the sweep with nothing erased, an error for the
// pass, and the sweep not marked done. The population is built so that carrying on with the failed read's answer taken as
// empty WOULD erase something: org-new is live and in no feed-state row, org-gone is only a feed-state row.
func TestLifecycleFeedStrayFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*feedStore, *feedSender)
	}{
		{"Dittofeed cannot be listed", func(_ *feedStore, d *feedSender) { d.listErr = errors.New("503") }},
		{"the workspaces cannot be read", func(s *feedStore, _ *feedSender) { s.workspacesErr = errors.New("connection reset by peer") }},
		{"the feed state cannot be read", func(s *feedStore, _ *feedSender) { s.stateErr = errors.New("connection reset by peer") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users := []string{"org-a", "org-b", "org-c", "org-gone", "org-new", "stray-1", ProbeUserID}
			j, store, sender, now := strayRig(users, "org-a", "org-b", "org-c", "org-new")
			for _, id := range []string{"org-a", "org-b", "org-c", "org-gone"} {
				store.state[id] = database.LifecycleFeedState{OrganizationID: id}
			}
			tc.fail(store, sender)
			before := strayCounts()

			found, erased, err := j.eraseStrays(context.Background(), *now)
			if err == nil {
				t.Fatal("a sweep that could not read what it needs reported success")
			}
			if found != 0 || erased != 0 || len(sender.deleted) != 0 || sender.delCalls != 0 {
				t.Errorf("found %d erased %d deleted %v after a failed read, want nothing", found, erased, sender.deleted)
			}
			if !j.lastStray.IsZero() {
				t.Error("a failed sweep was marked done, so the next pass would not try again")
			}
			if got := strayMoved(before); got != "erased=0 error=0 refused=0" {
				t.Errorf("stray counter moved %s after a failed read, want nothing", got)
			}
		})
	}
}

// TestLifecycleFeedStrayReadsDittofeedBeforePulse: a workspace created as Dittofeed is read (its user exists there from
// an event Pulse sent for it) is in Pulse's read, because that read is made after the list; read before it, the same
// workspace would be a stray and be erased.
func TestLifecycleFeedStrayReadsDittofeedBeforePulse(t *testing.T) {
	j, store, sender, now := strayRig([]string{"org-a", "org-new", ProbeUserID}, "org-a")
	sender.onList = func() { store.addWorkspace("org-new") }

	found, erased, err := j.eraseStrays(context.Background(), *now)
	if err != nil || found != 0 || erased != 0 || len(sender.deleted) != 0 {
		t.Fatalf("found %d erased %d deleted %v err %v: a workspace created as Dittofeed was listed was erased as a stray", found, erased, sender.deleted, err)
	}
}

// TestLifecycleFeedStrayCapRefuses: more than strayMax strays, or more than half of the users Dittofeed holds, and none is
// erased; each bound's edge is pinned. A refusal is counted and returned, and the sweep is not marked done.
func TestLifecycleFeedStrayCapRefuses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		strays, live int
		wantRefused  bool
	}{
		{"ten strays of a hundred users: the most there is", 10, 90, false},
		{"eleven strays of a hundred users: one over", 11, 89, true},
		{"two strays of four users: exactly half", 2, 2, false},
		{"three strays of five users: more than half", 3, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := workspaceIDs(tc.live)
			j, _, sender, now := strayRig(append(append([]string(nil), live...), strayIDs(tc.strays)...), live...)
			before := strayCounts()

			found, erased, err := j.eraseStrays(context.Background(), *now)
			if found != tc.strays {
				t.Errorf("found %d strays, want %d", found, tc.strays)
			}
			if !tc.wantRefused {
				if err != nil || erased != tc.strays || len(sender.deleted) == 0 {
					t.Errorf("erased %d err %v deleted %v, want all %d erased", erased, err, sender.deleted, tc.strays)
				}
				if want := fmt.Sprintf("erased=%d error=0 refused=0", tc.strays); strayMoved(before) != want {
					t.Errorf("stray counter moved %s, want %s", strayMoved(before), want)
				}
				return
			}
			if err == nil {
				t.Error("a refused sweep reported success")
			}
			if erased != 0 || len(sender.deleted) != 0 || sender.delCalls != 0 {
				t.Errorf("erased %d, deleted %v: a refused sweep erases nothing", erased, sender.deleted)
			}
			if !j.lastStray.IsZero() {
				t.Error("a refused sweep was marked done, so the next pass would not look again")
			}
			if want := fmt.Sprintf("erased=0 error=0 refused=%d", tc.strays); strayMoved(before) != want {
				t.Errorf("stray counter moved %s, want %s", strayMoved(before), want)
			}
		})
	}
}

// TestLifecycleFeedStrayCountsAUserListedTwiceOnce: a user two pages both name is one user, erased once.
func TestLifecycleFeedStrayCountsAUserListedTwiceOnce(t *testing.T) {
	j, _, sender, now := strayRig([]string{"org-a", "stray-1", "org-b", "org-c", "stray-1", "org-a"}, "org-a", "org-b", "org-c")
	before := strayCounts()
	found, erased, err := j.eraseStrays(context.Background(), *now)
	if err != nil || found != 1 || erased != 1 || len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[stray-1]" {
		t.Fatalf("found %d erased %d deleted %v err %v, want [stray-1] once", found, erased, sender.deleted, err)
	}
	if got := strayMoved(before); got != "erased=1 error=0 refused=0" {
		t.Errorf("stray counter moved %s, want erased=1", got)
	}
}

// TestLifecycleFeedStrayRunsOncePerHour: the sweep reads Dittofeed on the first pass and then not again until an hour has
// passed, however many passes come between; within the hour a new stray waits.
func TestLifecycleFeedStrayRunsOncePerHour(t *testing.T) {
	j, _, sender, now := strayRig([]string{"org-a", ProbeUserID}, "org-a")
	ctx := context.Background()
	start := *now
	if err := j.runOnce(ctx); err != nil || sender.lists != 1 {
		t.Fatalf("first pass: err %v, Dittofeed listed %d times, want once", err, sender.lists)
	}
	sender.users = append(sender.users, "stray-1")

	for _, after := range []time.Duration{15 * time.Minute, 30 * time.Minute, 45 * time.Minute, 59*time.Minute + 59*time.Second} {
		*now = start.Add(after)
		if err := j.runOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if sender.lists != 1 || len(sender.deleted) != 0 {
			t.Fatalf("%v after the sweep: listed %d times, deleted %v, want the sweep not to run again within the hour", after, sender.lists, sender.deleted)
		}
	}

	*now = start.Add(time.Hour)
	if err := j.runOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if sender.lists != 2 || len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[stray-1]" {
		t.Fatalf("an hour after: listed %d times, deleted %v, want a second sweep that erased the stray", sender.lists, sender.deleted)
	}
	// * And the hour is counted from that sweep.
	sender.users = append(sender.users, "stray-2")
	*now = now.Add(30 * time.Minute)
	if err := j.runOnce(ctx); err != nil || sender.lists != 2 {
		t.Fatalf("half an hour after the second sweep: err %v, listed %d times, want it not to run", err, sender.lists)
	}
}

// TestLifecycleFeedStrayFailureFailsThePassAndIsRetried: a sweep that cannot list, or cannot erase, fails the pass like a
// failed erase() does (the heartbeat does not advance) but costs it none of its sends, and the very next pass tries
// again instead of waiting an hour.
func TestLifecycleFeedStrayFailureFailsThePassAndIsRetried(t *testing.T) {
	j, store, sender, now := strayRig([]string{"org-a", "stray-1", ProbeUserID}, "org-a")
	ctx := context.Background()
	before := strayCounts()

	// * Dittofeed cannot be listed.
	sender.listErr = errors.New("503")
	metrics.LifecycleFeedLastSuccess.Set(0)
	if err := j.runOnce(ctx); err == nil {
		t.Fatal("a pass whose sweep could not list Dittofeed reported success")
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) != 0 {
		t.Error("the heartbeat advanced on a pass whose sweep failed")
	}
	if _, ok := store.state["org-a"]; !ok || len(sender.identified) != 1 {
		t.Error("the workspace was not sent: a failed sweep must not cost the pass its sends")
	}

	// * Listed now, but Dittofeed refuses the erasure.
	*now = now.Add(15 * time.Minute)
	sender.listErr = nil
	sender.delErr = errors.New("503")
	if err := j.runOnce(ctx); err == nil || sender.lists != 2 {
		t.Fatalf("next pass: err %v, listed %d times, want it to try again and fail", err, sender.lists)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) != 0 {
		t.Error("the heartbeat advanced on a pass whose stray erasure failed")
	}
	if got := strayMoved(before); got != "erased=0 error=1 refused=0" {
		t.Errorf("stray counter moved %s, want error=1", got)
	}

	// * Dittofeed back: erased on the next pass, which is clean.
	*now = now.Add(15 * time.Minute)
	sender.delErr = nil
	if err := j.runOnce(ctx); err != nil || sender.lists != 3 {
		t.Fatalf("third pass: err %v, listed %d times, want a clean pass that listed again", err, sender.lists)
	}
	if len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[stray-1]" {
		t.Errorf("deleted = %v, want [stray-1]", sender.deleted)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) == 0 {
		t.Error("the heartbeat did not advance on the clean pass")
	}
}

// TestLifecycleFeedStrayRefusalFailsThePassUntilItClears: a refusal is an error for the pass too (a guard that blocks
// erasure unseen is the failure to avoid), is tried again every pass, and clears once the strays are gone.
func TestLifecycleFeedStrayRefusalFailsThePassUntilItClears(t *testing.T) {
	users := append([]string{"org-a", ProbeUserID}, strayIDs(11)...)
	j, _, sender, now := strayRig(users, "org-a")
	ctx := context.Background()
	before := strayCounts()
	metrics.LifecycleFeedLastSuccess.Set(0)

	for pass := 1; pass <= 2; pass++ {
		if err := j.runOnce(ctx); err == nil {
			t.Fatalf("pass %d: a refused sweep reported success", pass)
		}
		if sender.lists != pass || len(sender.deleted) != 0 {
			t.Fatalf("pass %d: listed %d times, deleted %v, want a look every pass and no erasure", pass, sender.lists, sender.deleted)
		}
		*now = now.Add(15 * time.Minute)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) != 0 {
		t.Error("the heartbeat advanced while the sweep was refusing")
	}
	if got := strayMoved(before); got != "erased=0 error=0 refused=22" {
		t.Errorf("stray counter moved %s, want refused=22 (11 on each of two passes)", got)
	}

	// * Somebody erases them by hand: the next pass is clean.
	sender.users = []string{"org-a", ProbeUserID}
	if err := j.runOnce(ctx); err != nil || sender.lists != 3 {
		t.Fatalf("after the strays are gone: err %v, listed %d times, want a clean pass", err, sender.lists)
	}
	if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) == 0 {
		t.Error("the heartbeat did not advance once the refusal cleared")
	}
}

// TestLifecycleFeedStrayBatchesLikeErase: strays go to Dittofeed MaxBatch at a time, and a batch it refuses does not stop
// the ones after it; the one that failed is tried again by the next sweep.
func TestLifecycleFeedStrayBatchesLikeErase(t *testing.T) {
	live := workspaceIDs(450)
	strays := strayIDs(250)
	j, _, sender, now := strayRig(append(append([]string(nil), live...), strays...), live...)
	j.strayMax = 1000
	sender.delFailFirst = true
	before := strayCounts()

	found, erased, err := j.eraseStrays(context.Background(), *now)
	if err == nil || found != 250 || erased != 150 {
		t.Fatalf("found %d erased %d err %v, want 250 found, 150 erased and the first batch's error", found, erased, err)
	}
	var sizes []int
	for _, b := range sender.deleted {
		sizes = append(sizes, len(b))
	}
	if want := []int{dittofeed.MaxBatch, 50}; sender.delCalls != 3 || fmt.Sprint(sizes) != fmt.Sprint(want) {
		t.Errorf("%d requests, batches of %v, want 3 requests (the first refused) and batches of %v", sender.delCalls, sizes, want)
	}
	if got := strayMoved(before); got != "erased=150 error=100 refused=0" {
		t.Errorf("stray counter moved %s, want erased=150 error=100", got)
	}
	if !j.lastStray.IsZero() {
		t.Error("a sweep with a refused batch was marked done")
	}

	found, erased, err = j.eraseStrays(context.Background(), *now)
	if err != nil || found != 100 || erased != 100 || !j.lastStray.Equal(*now) {
		t.Fatalf("second sweep: found %d erased %d err %v lastStray %v, want the 100 left erased and the sweep done", found, erased, err, j.lastStray)
	}
}

// TestLifecycleFeedLeavesADeletedWorkspaceToItsErasure: a deleted workspace Dittofeed still holds is erased and forgotten
// by erase() and by nothing else: the sweep that follows in the same pass finds no stray and sends no second erasure.
func TestLifecycleFeedLeavesADeletedWorkspaceToItsErasure(t *testing.T) {
	j, store, sender, now := strayRig([]string{"org-a", "org-gone", ProbeUserID}, "org-a", "org-gone")
	ctx := context.Background()
	if err := j.runOnce(ctx); err != nil {
		t.Fatal(err)
	}
	store.exists["org-gone"] = false
	*now = now.Add(time.Hour) // the sweep is due again
	before := strayCounts()

	if err := j.runOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.deleted) != 1 || fmt.Sprint(sender.deleted[0]) != "[org-gone]" {
		t.Fatalf("deleted = %v, want exactly the one erasure erase() makes", sender.deleted)
	}
	if _, ok := store.state["org-gone"]; ok {
		t.Error("the erased workspace is still remembered")
	}
	if got := strayMoved(before); got != "erased=0 error=0 refused=0" {
		t.Errorf("stray counter moved %s: a deleted workspace is no stray", got)
	}
}

// TestLifecycleFeedStrayThroughTheRealClient: the sweep against the real client and a Dittofeed that answers as its admin
// API does, two users a page. The strays on every page are found, and erased with the admin key in the delete request the
// feed's other erasure sends.
func TestLifecycleFeedStrayThroughTheRealClient(t *testing.T) {
	users := []string{"org-a", "stray-1", ProbeUserID, "org-b", "stray-2", "org-c"}
	var deleted []string
	lists := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/public/apps/batch":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/admin/users":
			var req struct {
				WorkspaceID string `json:"workspaceId"`
				Cursor      string `json:"cursor"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.Header.Get("Authorization") != "Bearer admin-key" || req.WorkspaceID != "ws-1" {
				http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			lists++
			from, _ := strconv.Atoi(req.Cursor)
			to := min(from+2, len(users))
			page := []map[string]any{}
			for _, id := range users[from:to] {
				page = append(page, map[string]any{"id": id, "properties": map[string]any{}})
			}
			reply := map[string]any{"users": page}
			if to < len(users) {
				reply["nextCursor"] = strconv.Itoa(to)
			}
			_ = json.NewEncoder(w).Encode(reply)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/admin/users":
			var req struct {
				WorkspaceID string   `json:"workspaceId"`
				UserIDs     []string `json:"userIds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if r.Header.Get("Authorization") != "Bearer admin-key" || req.WorkspaceID != "ws-1" {
				http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			deleted = append(deleted, req.UserIDs...)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := dittofeed.New(dittofeed.Config{URL: srv.URL, WriteKey: "write-key", AdminKey: "admin-key", WorkspaceID: "ws-1"})
	if err != nil {
		t.Fatal(err)
	}
	now := *tptr("2026-11-11T10:00:00Z")
	store := newFeedStore(
		database.LifecycleFeedWorkspace{OrganizationID: "org-a"},
		database.LifecycleFeedWorkspace{OrganizationID: "org-b"},
		database.LifecycleFeedWorkspace{OrganizationID: "org-c"},
	)
	j := newLifecycleFeedJob(store, client, nil, featurestest.New())
	j.now = func() time.Time { return now }

	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if lists != 3 {
		t.Errorf("Dittofeed was listed in %d requests, want 3 (six users, two a page)", lists)
	}
	if fmt.Sprint(deleted) != "[stray-1 stray-2]" {
		t.Errorf("deleted = %v, want [stray-1 stray-2]: the strays of both pages, and nothing else", deleted)
	}
}

// lockedBuffer is a log sink that a goroutine left over from another test can write to while this one reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logsOf runs fn with the default logger writing JSON lines, and returns the lines decoded and as text.
func logsOf(t *testing.T, fn func()) ([]map[string]any, string) {
	t.Helper()
	var buf lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	fn()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line is not JSON: %q: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines, buf.String()
}

// logLine is the one line whose message contains msg, or a failure.
func logLine(t *testing.T, lines []map[string]any, msg string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, l := range lines {
		if m, _ := l["msg"].(string); strings.Contains(m, msg) {
			found = append(found, l)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d log lines contain %q, want exactly one: %v", len(found), msg, lines)
	}
	return found[0]
}

// TestLifecycleFeedStrayLogsCountsNeverIDs: a pass that found strays says how many in its one summary line (even when
// that is all it did), a refusal and a failed erasure say how many in an error line, and no line names a stray's id.
func TestLifecycleFeedStrayLogsCountsNeverIDs(t *testing.T) {
	j, _, sender, now := strayRig([]string{"org-a", ProbeUserID}, "org-a")
	ctx := context.Background()
	start := *now
	if err := j.runOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// * Erased, an hour later, on a pass that sends nothing else.
	sender.users = append(sender.users, "stray-1", "stray-2")
	*now = start.Add(time.Hour)
	lines, raw := logsOf(t, func() {
		if err := j.runOnce(ctx); err != nil {
			t.Error(err)
		}
	})
	done := logLine(t, lines, "lifecycle feed pass complete")
	if done["strays"] != float64(2) || done["strays_erased"] != float64(2) || done["sent"] != float64(0) || done["level"] != "INFO" {
		t.Errorf("summary line = %v, want an info line with sent 0, strays 2 and strays_erased 2", done)
	}
	if strings.Contains(raw, "stray-") {
		t.Errorf("the log names a stray's id: %s", raw)
	}

	// * Refused: eleven strays.
	sender.users = append([]string{"org-a", ProbeUserID}, strayIDs(11)...)
	*now = start.Add(2 * time.Hour)
	lines, raw = logsOf(t, func() {
		if err := j.runOnce(ctx); err == nil {
			t.Error("a refused sweep reported success")
		}
	})
	refused := logLine(t, lines, "refused to erase stray Dittofeed users")
	if refused["level"] != "ERROR" || refused["strays"] != float64(11) || refused["listed"] != float64(13) || refused["most"] != float64(lifecycleFeedStrayMax) {
		t.Errorf("refusal line = %v, want an error line with strays 11, listed 13 and most %d", refused, lifecycleFeedStrayMax)
	}
	if strings.Contains(raw, "stray-") {
		t.Errorf("the log names a stray's id: %s", raw)
	}

	// * Dittofeed refuses the erasure of two.
	sender.users = []string{"org-a", ProbeUserID, "stray-1", "stray-2"}
	sender.delErr = errors.New("503")
	*now = start.Add(2*time.Hour + 15*time.Minute)
	lines, raw = logsOf(t, func() {
		if err := j.runOnce(ctx); err == nil {
			t.Error("a failed stray erasure reported success")
		}
	})
	failed := logLine(t, lines, "did not erase stray users")
	if failed["level"] != "ERROR" || failed["users"] != float64(2) {
		t.Errorf("failure line = %v, want an error line with users 2", failed)
	}
	done = logLine(t, lines, "lifecycle feed pass complete")
	if done["strays"] != float64(2) || done["strays_erased"] != float64(0) {
		t.Errorf("summary line = %v, want strays 2 and strays_erased 0: found is not erased", done)
	}
	if strings.Contains(raw, "stray-") {
		t.Errorf("the log names a stray's id: %s", raw)
	}
}

func TestLifecycleFeedTraitsCarryEveryKeyAndNoName(t *testing.T) {
	traits := lifecycleFeedTraits(database.LifecycleFeedWorkspace{OrganizationID: "org-a"}, *tptr("2026-11-05T10:00:00Z"))
	want := []string{"beta", "days_since_data", "first_data_at", "last_data_at", "owner_joined_at", "pending_site_created_at",
		"pending_site_days", "pending_site_filter_reason", "pending_site_id", "pending_site_traffic", "plan", "sites", "sites_without_data"}
	var keys []string
	for k := range traits {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if fmt.Sprint(keys) != fmt.Sprint(want) {
		t.Fatalf("trait keys = %v, want %v (a new key needs a decision: no name, domain, address or person id)", keys, want)
	}
	if traits["plan"] != "free" {
		t.Errorf("a workspace with no billing plan is %v, want free", traits["plan"])
	}
	for _, k := range []string{"days_since_data", "first_data_at", "last_data_at", "owner_joined_at", "pending_site_id", "pending_site_traffic"} {
		if v, ok := traits[k]; !ok || v != nil {
			t.Errorf("%s = %v, want an explicit null", k, v)
		}
	}
}

func TestLifecycleFeedTraitsClassifyThePendingSite(t *testing.T) {
	created := *tptr("2026-11-01T09:30:00+01:00")
	for _, tc := range []struct {
		name            string
		pending         database.StalledInstall
		traffic, reason any
	}{
		{"nothing arrived", database.StalledInstall{}, "none", nil},
		{"every event automated", database.StalledInstall{Verified: true, Dropped: map[string]int64{string(ingestdrops.ReasonQuarantined): 87}}, "filtered", "automated"},
		{"refused by the limit", database.StalledInstall{Verified: true, Dropped: map[string]int64{string(ingestdrops.ReasonOverHardCeiling): 3}}, "refused", nil},
	} {
		p := tc.pending
		p.SiteID = "site-1"
		p.CreatedAt = created
		traits := lifecycleFeedTraits(database.LifecycleFeedWorkspace{
			OrganizationID: "org-a", PlanID: "business", Sites: 2, SitesWithoutData: 1,
			OwnerJoinedAt: tptr("2026-10-30T08:00:00Z"), Pending: &p,
		}, *tptr("2026-11-05T10:00:00Z"))
		if traits["pending_site_traffic"] != tc.traffic || traits["pending_site_filter_reason"] != tc.reason {
			t.Errorf("%s: traffic %v reason %v, want %v %v", tc.name, traits["pending_site_traffic"], traits["pending_site_filter_reason"], tc.traffic, tc.reason)
		}
		if traits["pending_site_id"] != "site-1" || traits["pending_site_created_at"] != "2026-11-01T08:30:00Z" {
			t.Errorf("%s: pending site %v at %v (times are UTC RFC 3339)", tc.name, traits["pending_site_id"], traits["pending_site_created_at"])
		}
		if traits["plan"] != "business" || traits["owner_joined_at"] != "2026-10-30T08:00:00Z" {
			t.Errorf("%s: plan %v owner_joined_at %v", tc.name, traits["plan"], traits["owner_joined_at"])
		}
	}
}

// TestLifecycleFeedDaysSinceData pins the dormancy clock: whole days since the last data at the pass, counted
// in elapsed time (not calendar days), never negative, null before any data. Dittofeed's dormant segment reads
// it as 60 <= days_since_data < 67, the dormant segment's window.
func TestLifecycleFeedDaysSinceData(t *testing.T) {
	now := *tptr("2026-11-05T10:00:00Z")
	for _, tc := range []struct {
		name string
		last *time.Time
		want any
	}{
		{"never had data", nil, nil},
		{"data a minute ago", tptr("2026-11-05T09:59:00Z"), 0},
		{"23 hours 59 minutes ago is still day 0", tptr("2026-11-04T10:01:00Z"), 0},
		{"exactly 24 hours ago is day 1", tptr("2026-11-04T10:00:00Z"), 1},
		{"60 days ago", tptr("2026-09-06T10:00:00Z"), 60},
		{"one minute short of 60 days is 59", tptr("2026-09-06T10:01:00Z"), 59},
		{"a clock behind the database's is today, never negative", tptr("2026-11-05T10:05:00Z"), 0},
	} {
		got := lifecycleFeedTraits(database.LifecycleFeedWorkspace{OrganizationID: "org-a", LastDataAt: tc.last}, now)["days_since_data"]
		if got != tc.want {
			t.Errorf("%s: days_since_data = %v (%T), want %v", tc.name, got, got, tc.want)
		}
	}
}

func TestLifecycleFeedGivesEveryMessageItsOwnID(t *testing.T) {
	now := *tptr("2026-11-05T10:00:00Z")
	store := newFeedStore(
		database.LifecycleFeedWorkspace{OrganizationID: "org-a"},
		database.LifecycleFeedWorkspace{OrganizationID: "org-b"},
		database.LifecycleFeedWorkspace{OrganizationID: "org-c"},
	)
	sender := &feedSender{}
	if err := feedJob(store, sender, &now).runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, b := range sender.identified {
		for _, m := range b {
			if seen[m.MessageID] {
				t.Errorf("message id %s used twice", m.MessageID)
			}
			seen[m.MessageID] = true
		}
	}
	if len(seen) != 3 {
		t.Errorf("%d ids for 3 messages", len(seen))
	}
}

// 🔴 While the kill switch is engaged, or before its rules load, a tick sends and erases nothing and still
// advances the heartbeat. The job has no store and no lock: a tick that ran its pass would panic.
func TestLifecycleFeedTickSkipsWhileItsKillSwitchIsEngaged(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*featurestest.Fake)
	}{
		{"its switch", func(f *featurestest.Fake) { f.Set(features.LifecycleFeedDisabled, true) }},
		{"rules not loaded", func(f *featurestest.Fake) { f.SetReady(false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			tc.set(flags)
			sender := &feedSender{}
			j := newLifecycleFeedJob(nil, sender, nil, flags)
			metrics.LifecycleFeedLastSuccess.Set(0)
			j.tick(context.Background())
			if len(sender.identified)+len(sender.deleted)+sender.lists != 0 {
				t.Fatal("a skipped tick reached Dittofeed")
			}
			if testutil.ToFloat64(metrics.LifecycleFeedLastSuccess) == 0 {
				t.Error("a deliberately idle tick did not advance the heartbeat")
			}
		})
	}
	// * The umbrella over customer email does not stop the feed: it sends no email.
	flags := featurestest.New()
	flags.Set(features.CustomerEmailDisabled, true)
	store := newFeedStore(database.LifecycleFeedWorkspace{OrganizationID: "org-a"})
	sender := &feedSender{}
	newLifecycleFeedJob(store, sender, nil, flags).tick(context.Background())
	if len(sender.identified) != 1 {
		t.Error("customer-email-disabled stopped the feed")
	}
}

func TestStartLifecycleFeedIsOffWithoutDittofeed(t *testing.T) {
	metrics.LifecycleFeedEnabled.Set(0)
	if j := StartLifecycleFeed(context.Background(), nil, nil, LifecycleFeedConfig{Flags: featurestest.New()}); j != nil {
		t.Fatal("the feed started with no Dittofeed client")
	}
	if testutil.ToFloat64(metrics.LifecycleFeedEnabled) != 0 {
		t.Error("an unconfigured feed reports itself enabled")
	}
}

// The enabled gauge is what lets the staleness alert see a configured feed that never once succeeded.
func TestStartLifecycleFeedReportsItselfEnabled(t *testing.T) {
	metrics.LifecycleFeedEnabled.Set(0)
	c, err := dittofeed.New(dittofeed.Config{URL: "http://127.0.0.1:1", WriteKey: "w", AdminKey: "a", WorkspaceID: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	flags := featurestest.New()
	flags.SetReady(false) // * the first pass waits for the rules, so nothing reaches the closed URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if j := StartLifecycleFeed(ctx, nil, nil, LifecycleFeedConfig{Dittofeed: c, Flags: flags}); j == nil {
		t.Fatal("a configured feed did not start")
	}
	if testutil.ToFloat64(metrics.LifecycleFeedEnabled) != 1 {
		t.Error("a started feed does not report itself enabled")
	}
}

// TestSegmentFactTraitsCarryEveryKeyAndNoName pins the view segments' facts (plan "Segment facts", G2 to G9): every
// key always present, none colliding with a lifecycle trait, and no name, domain, address or person id among them.
func TestSegmentFactTraitsCarryEveryKeyAndNoName(t *testing.T) {
	now := *tptr("2026-11-05T22:00:00Z")
	traits := segmentFactTraits(nil, nil, false, now)
	want := []string{"ai_assistants", "api_keys", "billing_interval", "bing_connections", "bing_ready_at", "bing_stopped", "bing_stopped_since",
		"bunny_connections", "bunny_ready_at", "bunny_stopped", "card_expiring", "card_notice_1_at", "card_notice_2_at",
		"offer_open", "offer_notice_1_at", "offer_notice_2_at",
		"days_since_dashboard", "days_since_joined", "days_until_cert_expiry",
		"days_until_plan_end", "days_until_renewal", "events_rejected_open", "funnels", "goals", "grant", "gsc_connections",
		"gsc_ready_at", "gsc_stopped", "gsc_stopped_since", "imports_done", "imports_failed_7d", "install_quiet_open",
		"install_quiet_since", "members", "members_active_30d", "monitors_down", "pagespeed_sites", "payment_failed_at",
		"plan_changed_at", "public_dashboards", "report_links", "report_schedules", "sites_traffic_no_goals",
		"sites_unverified", "subscription_status", "uptime_monitors", "weekly_summary"}
	want = append(want, "custom_events_30d", "members_unreachable", "pageviews_30d", "usage_pct")
	sort.Strings(want)
	var keys []string
	for k := range traits {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if fmt.Sprint(keys) != fmt.Sprint(want) {
		t.Fatalf("fact keys = %v, want %v (a new key needs a decision: no name, domain, address or person id)", keys, want)
	}
	for k := range lifecycleFeedTraits(database.LifecycleFeedWorkspace{OrganizationID: "org-a"}, now) {
		if _, clash := traits[k]; clash {
			t.Errorf("fact %q would overwrite the lifecycle trait of the same name", k)
		}
	}
	if traits["subscription_status"] != "none" {
		t.Errorf("no billing row reads %v, want none (a word a segment can test, never \"\")", traits["subscription_status"])
	}
	for _, k := range []string{"billing_interval", "days_until_plan_end", "days_until_renewal", "payment_failed_at", "days_since_dashboard",
		"days_until_cert_expiry", "install_quiet_since", "plan_changed_at", "days_since_joined", "gsc_ready_at", "bing_ready_at",
		"bunny_ready_at", "card_notice_1_at", "card_notice_2_at", "offer_notice_1_at", "offer_notice_2_at", "usage_pct", "pageviews_30d", "custom_events_30d", "members_unreachable"} {
		if v, ok := traits[k]; !ok || v != nil {
			t.Errorf("%s = %v, want an explicit null", k, v)
		}
	}
}

// TestSegmentFactTraitsCountDays: days_until_* are UTC calendar days (0 on the day, negative after it), and the
// renewal counts only for a yearly plan.
func TestSegmentFactTraitsCountDays(t *testing.T) {
	now := *tptr("2026-11-05T22:00:00Z")
	at := func(s string) *time.Time { return tptr(s) }
	for _, tc := range []struct {
		name string
		f    database.SegmentFacts
		key  string
		want any
	}{
		{"plan ends in 25 days", database.SegmentFacts{PlanEndsAt: at("2026-11-30T00:00:00Z")}, "days_until_plan_end", 25},
		{"plan ends today, late in the day", database.SegmentFacts{PlanEndsAt: at("2026-11-05T23:59:00Z")}, "days_until_plan_end", 0},
		{"a grant past its end", database.SegmentFacts{PlanEndsAt: at("2026-11-01T00:00:00Z")}, "days_until_plan_end", -4},
		{"yearly renewal in 14 days", database.SegmentFacts{BillingInterval: "year", RenewsOn: at("2026-11-19T00:00:00Z")}, "days_until_renewal", 14},
		{"a monthly plan has no yearly renewal", database.SegmentFacts{BillingInterval: "month", RenewsOn: at("2026-11-19T00:00:00Z")}, "days_until_renewal", nil},
		{"certificate in 3 days", database.SegmentFacts{CertExpiresAt: at("2026-11-08T08:00:00Z")}, "days_until_cert_expiry", 3},
		{"dashboard opened 31 days ago", database.SegmentFacts{LastDashboardAt: at("2026-10-05T21:00:00Z")}, "days_since_dashboard", 31},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.f
			if got := segmentFactTraits(&f, nil, false, now)[tc.key]; got != tc.want {
				t.Errorf("%s = %v, want %v", tc.key, got, tc.want)
			}
		})
	}
	if got := segmentFactTraits(nil, at("2026-10-06T22:00:00Z"), true, now); got["days_since_joined"] != 30 || got["weekly_summary"] != true {
		t.Errorf("days_since_joined %v, weekly_summary %v", got["days_since_joined"], got["weekly_summary"])
	}
}

// TestLifecycleFeedSendsNothingWithoutSegmentFacts: a pass whose facts cannot be read sends nothing, rather than
// traits that would drop every workspace out of the billing, team and health segments until the next pass.
func TestLifecycleFeedSendsNothingWithoutSegmentFacts(t *testing.T) {
	now := *tptr("2026-11-05T10:00:00Z")
	store := newFeedStore(database.LifecycleFeedWorkspace{OrganizationID: "org-a", Sites: 1})
	store.factsErr = errors.New("connection reset by peer")
	sender := &feedSender{}
	if err := feedJob(store, sender, &now).runOnce(context.Background()); err == nil {
		t.Fatal("a pass without its segment facts must fail")
	}
	if got := sender.sentTo(); len(got) != 0 {
		t.Errorf("sent to %v without the segment facts", got)
	}
}

// TestSegmentFactTraitsUsageAndTraffic: the measured numbers travel as they are, a measured zero included; an
// unmeasured (or stale) one travels as null, never as 0.
func TestSegmentFactTraitsUsageAndTraffic(t *testing.T) {
	now := *tptr("2026-11-07T10:00:00Z")
	pct, pv, ce, unreachable := 84, int64(0), int64(12), 0
	got := segmentFactTraits(&database.SegmentFacts{UsagePct: &pct, Pageviews30d: &pv, CustomEvents30d: &ce, MembersUnreachable: &unreachable}, nil, false, now)
	if got["usage_pct"] != 84 || got["pageviews_30d"] != int64(0) || got["custom_events_30d"] != int64(12) || got["members_unreachable"] != 0 {
		t.Errorf("measured: %v %v %v %v", got["usage_pct"], got["pageviews_30d"], got["custom_events_30d"], got["members_unreachable"])
	}
	got = segmentFactTraits(&database.SegmentFacts{}, nil, false, now)
	if got["usage_pct"] != nil || got["pageviews_30d"] != nil || got["custom_events_30d"] != nil || got["members_unreachable"] != nil {
		t.Errorf("unmeasured: %v %v %v %v, want four nulls", got["usage_pct"], got["pageviews_30d"], got["custom_events_30d"], got["members_unreachable"])
	}
}

// TestLifecycleFeedPendingSiteDays: whole days since the newest site without data was added (the day-14 reminder's
// segment tests it, since Dittofeed cannot express "added 14 or more days ago" from the instant), null without one.
//
// MUST FAIL ON: a count from another instant, a rounded-up partial day, a value with no pending site.
func TestLifecycleFeedPendingSiteDays(t *testing.T) {
	now := *tptr("2026-11-25T10:00:00Z")
	for _, tc := range []struct {
		name    string
		created string
		want    any
	}{
		{"exactly 14 days", "2026-11-11T10:00:00Z", 14},
		{"a minute short of 14 days", "2026-11-11T10:01:00Z", 13},
		{"added today", "2026-11-25T09:00:00Z", 0},
	} {
		w := database.LifecycleFeedWorkspace{OrganizationID: "org-a",
			Pending: &database.StalledInstall{SiteID: "s", OrganizationID: "org-a", CreatedAt: *tptr(tc.created)}}
		if got := lifecycleFeedTraits(w, now)["pending_site_days"]; got != tc.want {
			t.Errorf("%s: pending_site_days = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := lifecycleFeedTraits(database.LifecycleFeedWorkspace{OrganizationID: "org-a"}, now)["pending_site_days"]; got != nil {
		t.Errorf("no pending site: pending_site_days = %v, want null", got)
	}
}
