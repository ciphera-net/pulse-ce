package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The first-conversion sweep (copy round 9, N5) against fakes: windows, days, the once-only record and the email.

type fakeGoalStore struct {
	goals     []database.GoalAwaitingFirstConversion
	sites     map[string]*database.Site
	advanced  []string // "goal from to"
	recorded  []string // "goal event from to day"
	replaced  bool     // RecordGoalFirstConversion finds the goal changed
	produced  []fakeGoalEvent
	listCalls int
}

type fakeGoalEvent struct {
	org, link string
	typ       notifications.NotificationType
	payload   map[string]any
	opts      messaging.ProduceOpts
}

func (s *fakeGoalStore) ListGoalsAwaitingFirstConversion(context.Context, int) ([]database.GoalAwaitingFirstConversion, error) {
	s.listCalls++
	return s.goals, nil
}
func (s *fakeGoalStore) GetSiteByID(_ context.Context, id string) (*database.Site, error) {
	if site, ok := s.sites[id]; ok {
		return site, nil
	}
	return nil, errors.New("site not found")
}
func (s *fakeGoalStore) AdvanceGoalFirstConversionCheck(_ context.Context, goalID string, from, to time.Time) (bool, error) {
	s.advanced = append(s.advanced, fmt.Sprintf("%s %s %s", goalID, from.Format(time.RFC3339), to.Format(time.RFC3339)))
	return true, nil
}
func (s *fakeGoalStore) RecordGoalFirstConversion(_ context.Context, goalID, eventName string, from, to time.Time, day string) (bool, error) {
	if s.replaced {
		return false, nil
	}
	s.recorded = append(s.recorded, fmt.Sprintf("%s %s %s %s %s", goalID, eventName, from.Format(time.RFC3339), to.Format(time.RFC3339), day))
	return true, nil
}
func (s *fakeGoalStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage,
	linkURL *string, _ *string, opts messaging.ProduceOpts) (string, int, error) {
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, err
	}
	var p map[string]any
	_ = json.Unmarshal(payload, &p)
	e := fakeGoalEvent{org: org, typ: typ, payload: p, opts: opts}
	if linkURL != nil {
		e.link = *linkURL
	}
	s.produced = append(s.produced, e)
	return "event", 1, nil
}

// fakeConversions converts at the given instants: a window counts the ones inside it.
type fakeConversions struct {
	at    []time.Time
	err   error
	reads []string // "from to"
}

func (r *fakeConversions) GoalConversions(_ context.Context, _ *database.Site, _ string, start, end time.Time) (int64, error) {
	r.reads = append(r.reads, start.UTC().Format(time.RFC3339)+" "+end.UTC().Format(time.RFC3339))
	if r.err != nil {
		return 0, r.err
	}
	var n int64
	for _, t := range r.at {
		if !t.Before(start) && t.Before(end) {
			n++
		}
	}
	return n, nil
}

func goalCheckCounts() map[string]float64 {
	out := map[string]float64{}
	for _, o := range metrics.GoalFirstConversionCheckOutcomes {
		out[o] = testutil.ToFloat64(metrics.GoalFirstConversionChecks.WithLabelValues(o))
	}
	return out
}

const (
	goalSite = "11111111-1111-4111-8111-111111111111"
	goalOrg  = "22222222-2222-4222-8222-222222222222"
	goalID   = "33333333-3333-4333-8333-333333333333"
)

func goalStore(checkedUntil string, tz string) *fakeGoalStore {
	o := goalOrg
	return &fakeGoalStore{
		goals: []database.GoalAwaitingFirstConversion{{GoalID: goalID, SiteID: goalSite, OrganizationID: goalOrg,
			Name: "Newsletter signup", EventName: "signup", CheckedUntil: mustTime(checkedUntil)}},
		sites: map[string]*database.Site{goalSite: {ID: goalSite, OrganizationID: &o, Domain: "example.com", Timezone: tz}},
	}
}

func TestGoalFirstConversionNoConversionMovesTheCursor(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	store := goalStore("2026-11-07T09:50:00Z", "Europe/Brussels")
	reader := &fakeConversions{at: []time.Time{mustTime("2026-11-07T10:01:00Z")}} // inside the 2-minute margin: next pass
	j := &GoalFirstConversionJob{store: store, reader: reader, now: func() time.Time { return now }}
	before := goalCheckCounts()
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(store.advanced) != "["+goalID+" 2026-11-07T09:50:00Z 2026-11-07T10:00:00Z]" {
		t.Errorf("advanced %v, want the cursor to now minus the margin", store.advanced)
	}
	if len(store.recorded) != 0 || len(store.produced) != 0 {
		t.Errorf("recorded %v, produced %v, want nothing", store.recorded, store.produced)
	}
	if after := goalCheckCounts(); after["none"]-before["none"] != 1 {
		t.Errorf("checks{none} rose by %v, want 1", after["none"]-before["none"])
	}
}

func TestGoalFirstConversionRecordsTheDayAndEmailsTheWorkspace(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	store := goalStore("2026-11-07T09:50:00Z", "Europe/Brussels")
	reader := &fakeConversions{at: []time.Time{mustTime("2026-11-07T09:55:00Z")}}
	j := &GoalFirstConversionJob{store: store, reader: reader, now: func() time.Time { return now }}
	before := goalCheckCounts()
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(store.recorded) != "["+goalID+" signup 2026-11-07T09:50:00Z 2026-11-07T10:00:00Z 2026-11-07]" {
		t.Errorf("recorded %v, want the day with the window", store.recorded)
	}
	if len(reader.reads) != 1 {
		t.Errorf("reads %v, want one: a window inside one day needs no slice", reader.reads)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %+v, want one email", store.produced)
	}
	e := store.produced[0]
	want := map[string]any{"site_id": goalSite, "domain": "example.com", "goal_id": goalID, "goal_name": "Newsletter signup", "converted_on": "2026-11-07"}
	if e.typ != notifications.SiteGoalFirstConversion || e.org != goalOrg || fmt.Sprint(e.payload) != fmt.Sprint(want) {
		t.Errorf("event %+v, want site_goal_first_conversion %v", e, want)
	}
	if e.opts.DedupKey != "site_goal_first_conversion:"+goalID || len(e.opts.Recipients) != 0 || e.opts.SiteID == nil ||
		*e.opts.SiteID != goalSite || e.link != "/sites/"+goalSite+"/settings?tab=goals" {
		t.Errorf("opts %+v, link %q: want one key per goal, the workspace fan-out, the site, the goals tab", e.opts, e.link)
	}
	if after := goalCheckCounts(); after["converted"]-before["converted"] != 1 {
		t.Errorf("checks{converted} rose by %v, want 1", after["converted"]-before["converted"])
	}
}

// TestGoalFirstConversionFindsTheDayAcrossMidnight: a window over several site-local days is read day by day, from the
// first, until one counts: the email states the day the dashboard shows it on.
func TestGoalFirstConversionFindsTheDayAcrossMidnight(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	// From 5 November 22:00 UTC (23:00 in Brussels) to 7 November 10:00 UTC; the conversion is 6 November 23:30 UTC,
	// already 7 November 00:30 in Brussels.
	store := goalStore("2026-11-05T22:00:00Z", "Europe/Brussels")
	reader := &fakeConversions{at: []time.Time{mustTime("2026-11-06T23:30:00Z"), mustTime("2026-11-07T09:00:00Z")}}
	j := &GoalFirstConversionJob{store: store, reader: reader, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(fmt.Sprint(store.recorded), " 2026-11-07]") {
		t.Errorf("recorded %v, want 7 November: the site's day, not UTC's 6th", store.recorded)
	}
	wantReads := "[2026-11-05T22:00:00Z 2026-11-07T10:00:00Z 2026-11-05T22:00:00Z 2026-11-05T23:00:00Z " +
		"2026-11-05T23:00:00Z 2026-11-06T23:00:00Z 2026-11-06T23:00:00Z 2026-11-07T10:00:00Z]"
	if fmt.Sprint(reader.reads) != wantReads {
		t.Errorf("reads %v\nwant %v (the window, then each site-local day in order)", reader.reads, wantReads)
	}
}

func TestGoalFirstConversionCapsAWindowAtAWeek(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	store := goalStore("2026-10-01T10:00:00Z", "UTC")
	j := &GoalFirstConversionJob{store: store, reader: &fakeConversions{}, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(store.advanced) != "["+goalID+" 2026-10-01T10:00:00Z 2026-10-08T10:00:00Z]" {
		t.Errorf("advanced %v, want a week: a backlog drains over several passes", store.advanced)
	}
}

func TestGoalFirstConversionLeavesTheCursorOnAFailure(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	for name, tc := range map[string]struct {
		store  *fakeGoalStore
		reader *fakeConversions
	}{
		"the read failed":     {goalStore("2026-11-07T09:50:00Z", "UTC"), &fakeConversions{err: errors.New("clickhouse unavailable")}},
		"the site is missing": {func() *fakeGoalStore { s := goalStore("2026-11-07T09:50:00Z", "UTC"); s.sites = nil; return s }(), &fakeConversions{}},
	} {
		j := &GoalFirstConversionJob{store: tc.store, reader: tc.reader, now: func() time.Time { return now }}
		before := goalCheckCounts()
		if err := j.runOnce(context.Background()); err == nil {
			t.Errorf("%s: answered as a complete pass", name)
		}
		if len(tc.store.advanced) != 0 || len(tc.store.recorded) != 0 || len(tc.store.produced) != 0 {
			t.Errorf("%s: advanced %v, recorded %v, produced %v, want nothing (read again next pass)", name,
				tc.store.advanced, tc.store.recorded, tc.store.produced)
		}
		if after := goalCheckCounts(); after["error"]-before["error"] != 1 {
			t.Errorf("%s: checks{error} rose by %v, want 1", name, after["error"]-before["error"])
		}
	}
}

func TestGoalFirstConversionSendsNothingWhenTheRecordIsLost(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	store := goalStore("2026-11-07T09:50:00Z", "UTC")
	store.replaced = true
	j := &GoalFirstConversionJob{store: store, reader: &fakeConversions{at: []time.Time{mustTime("2026-11-07T09:55:00Z")}},
		now: func() time.Time { return now }}
	before := goalCheckCounts()
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 {
		t.Errorf("produced %+v for a goal that changed under the read", store.produced)
	}
	if after := goalCheckCounts(); after["replaced"]-before["replaced"] != 1 {
		t.Errorf("checks{replaced} rose by %v, want 1", after["replaced"]-before["replaced"])
	}
}

func TestGoalFirstConversionWaitsForAGoalCreatedAMomentAgo(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	store := goalStore("2026-11-07T10:01:00Z", "UTC") // created inside the margin
	reader := &fakeConversions{}
	j := &GoalFirstConversionJob{store: store, reader: reader, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reader.reads) != 0 || len(store.advanced) != 0 {
		t.Errorf("read %v and advanced %v, want nothing before its first window is due", reader.reads, store.advanced)
	}
}

func TestGoalFirstConversionTickHonoursTheKillSwitches(t *testing.T) {
	now := mustTime("2026-11-07T10:02:00Z")
	for _, flag := range []string{features.GoalFirstConversionDisabled, features.CustomerEmailDisabled} {
		flags := featurestest.New()
		flags.Set(flag, true)
		store := goalStore("2026-11-07T09:50:00Z", "UTC")
		j := &GoalFirstConversionJob{store: store, reader: &fakeConversions{}, flags: flags, now: func() time.Time { return now }}
		j.tick(context.Background())
		if store.listCalls != 0 {
			t.Errorf("%s engaged: the sweep listed goals %d times, want none", flag, store.listCalls)
		}
	}
	flags := featurestest.New()
	store := goalStore("2026-11-07T09:50:00Z", "UTC")
	j := &GoalFirstConversionJob{store: store, reader: &fakeConversions{}, flags: flags, now: func() time.Time { return now }}
	j.tick(context.Background())
	if store.listCalls != 1 {
		t.Errorf("no switch engaged: listed %d times, want 1", store.listCalls)
	}
}
