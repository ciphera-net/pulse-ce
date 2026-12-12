//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The workspace traffic pass (the segment facts "size" and "custom events in use", migration 261).

type fakeTrafficStore struct {
	measured     map[string]time.Time // org → its last traffic measurement
	measuredErr  error
	reachLast    *time.Time // the newest reach answer
	reachLastErr error
	sites        []*database.Site
	recorded     map[string]string // org → "pageviews custom measuredAt"
	reach        map[string]int    // the last RecordWorkspaceReach
	reachAt      time.Time
	reaches      int
}

func (s *fakeTrafficStore) RecordWorkspaceReach(_ context.Context, unreachable map[string]int, at time.Time) error {
	s.reach, s.reachAt = unreachable, at
	s.reachLast = &at
	s.reaches++
	return nil
}

type fakeReach struct {
	orgs    []iris.UnreachableOrg
	err     error
	product string
	days    int
}

func (r *fakeReach) UnreachableOrgs(_ context.Context, product string, days int) ([]iris.UnreachableOrg, error) {
	r.product, r.days = product, days
	return r.orgs, r.err
}

func (s *fakeTrafficStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
	return s.sites, nil
}
func (s *fakeTrafficStore) WorkspaceTrafficMeasured(context.Context) (map[string]time.Time, error) {
	return s.measured, s.measuredErr
}
func (s *fakeTrafficStore) RecordWorkspaceTraffic(_ context.Context, org string, pv, ce int64, at time.Time) error {
	if s.recorded == nil {
		s.recorded = map[string]string{}
	}
	if s.measured == nil {
		s.measured = map[string]time.Time{}
	}
	s.recorded[org] = fmt.Sprintf("%d %d %s", pv, ce, at.Format(time.RFC3339))
	s.measured[org] = at
	return nil
}
func (s *fakeTrafficStore) WorkspaceReachMeasuredAt(context.Context) (*time.Time, error) {
	return s.reachLast, s.reachLastErr
}

type fakeTrafficReader struct {
	traffic map[string]SiteTraffic // site id → its 30 days
	fail    map[string]bool
	days    []int
	read    []string
	stop    func()
}

func (r *fakeTrafficReader) SiteTraffic(_ context.Context, site *database.Site, days int, _ time.Time) (SiteTraffic, error) {
	r.read = append(r.read, site.ID)
	r.days = append(r.days, days)
	if r.stop != nil {
		r.stop()
	}
	if r.fail[site.ID] {
		return SiteTraffic{}, errors.New("clickhouse unavailable")
	}
	return r.traffic[site.ID], nil
}

func trafficSite(id, org string) *database.Site {
	o := org
	return &database.Site{ID: id, OrganizationID: &o}
}

func trafficReads() map[string]float64 {
	return map[string]float64{
		"ok":    testutil.ToFloat64(metrics.WorkspaceTrafficSiteReads.WithLabelValues("ok")),
		"error": testutil.ToFloat64(metrics.WorkspaceTrafficSiteReads.WithLabelValues("error")),
	}
}

func TestWorkspaceTrafficSumsEachWorkspaceAndSkipsAPartialOne(t *testing.T) {
	now := mustTime("2026-11-07T10:00:00Z")
	store := &fakeTrafficStore{sites: []*database.Site{
		trafficSite("a1", "org-a"), trafficSite("a2", "org-a"),
		trafficSite("b1", "org-b"), trafficSite("b2", "org-b"),
		trafficSite("c1", "org-c"),
		{ID: "orphan"}, // no workspace: never read
	}}
	reader := &fakeTrafficReader{
		traffic: map[string]SiteTraffic{"a1": {Pageviews: 900, CustomEvents: 4}, "a2": {Pageviews: 150}, "b1": {Pageviews: 5}, "c1": {}},
		fail:    map[string]bool{"b2": true},
	}
	j := &WorkspaceTrafficJob{store: store, reader: reader, now: func() time.Time { return now }}
	before := trafficReads()
	err := j.runOnce(context.Background())
	after := trafficReads()

	if err == nil {
		t.Error("a workspace left unmeasured was answered as a complete pass")
	}
	want := map[string]string{
		"org-a": "1050 4 2026-11-07T10:00:00Z", // both sites summed
		"org-c": "0 0 2026-11-07T10:00:00Z",    // a measured zero is a fact
	}
	if fmt.Sprint(store.recorded) != fmt.Sprint(want) {
		t.Errorf("recorded %v, want %v (org-b had a failed site: no partial sum)", store.recorded, want)
	}
	sort.Strings(reader.read)
	if fmt.Sprint(reader.read) != "[a1 a2 b1 b2 c1]" {
		t.Errorf("read %v, want every site with a workspace, org-b's up to its failure", reader.read)
	}
	for _, d := range reader.days {
		if d != 30 {
			t.Errorf("a site was read over %d days, want 30", d)
		}
	}
	if after["ok"]-before["ok"] != 4 || after["error"]-before["error"] != 1 {
		t.Errorf("reads ok +%v error +%v, want +4 and +1", after["ok"]-before["ok"], after["error"]-before["error"])
	}
}

// TestWorkspaceTrafficDecidesPerWorkspace: each hourly tick measures the workspaces whose own measurement is a day
// old or missing, and only those; nothing due reads nothing.
func TestWorkspaceTrafficDecidesPerWorkspace(t *testing.T) {
	now := mustTime("2026-11-07T10:00:00Z")
	store := &fakeTrafficStore{
		measured: map[string]time.Time{
			"org-fresh": mustTime("2026-11-06T11:00:00Z"), // 23 hours ago
			"org-day":   mustTime("2026-11-06T10:00:00Z"), // a day ago
		},
		sites: []*database.Site{
			trafficSite("f1", "org-fresh"), trafficSite("d1", "org-day"), trafficSite("n1", "org-new"), trafficSite("n2", "org-new"),
		},
	}
	reader := &fakeTrafficReader{}
	j := &WorkspaceTrafficJob{store: store, reader: reader, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	sort.Strings(reader.read)
	if fmt.Sprint(reader.read) != "[d1 n1 n2]" {
		t.Errorf("read %v, want the workspace measured a day ago and the one never measured, not the one 23 hours old", reader.read)
	}
	if _, ok := store.recorded["org-fresh"]; ok || len(store.recorded) != 2 {
		t.Errorf("recorded %v, want org-day and org-new only", store.recorded)
	}

	reader.read = nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reader.read) != 0 {
		t.Errorf("the next tick read %v, want nothing (every workspace measured within the day)", reader.read)
	}
}

// TestWorkspaceTrafficRetriesAFailedWorkspaceNextTick: a workspace a pass could not measure is due again an hour
// later, while the ones it measured wait their day. A pass a day apart would let a workspace measured every other day
// outlive the two-day freshness and blink to no fact.
func TestWorkspaceTrafficRetriesAFailedWorkspaceNextTick(t *testing.T) {
	now := mustTime("2026-11-07T10:00:00Z")
	store := &fakeTrafficStore{sites: []*database.Site{trafficSite("a1", "org-a"), trafficSite("b1", "org-b")}}
	reader := &fakeTrafficReader{fail: map[string]bool{"b1": true}}
	j := &WorkspaceTrafficJob{store: store, reader: reader, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err == nil {
		t.Error("a workspace left unmeasured was answered as a complete pass")
	}

	now = now.Add(time.Hour)
	reader.read, reader.fail = nil, nil
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(reader.read) != "[b1]" {
		t.Errorf("an hour later read %v, want the failed workspace's site only", reader.read)
	}
	if store.recorded["org-b"] != "0 0 2026-11-07T11:00:00Z" {
		t.Errorf("org-b recorded %q, want its measurement at the retry", store.recorded["org-b"])
	}
}

func TestWorkspaceTrafficStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &fakeTrafficStore{sites: []*database.Site{trafficSite("a1", "org-a"), trafficSite("b1", "org-b")}}
	reader := &fakeTrafficReader{stop: cancel}
	j := &WorkspaceTrafficJob{store: store, reader: reader, now: func() time.Time { return mustTime("2026-11-07T10:00:00Z") }}
	if err := j.runOnce(ctx); err == nil {
		t.Error("a cancelled pass reported success")
	}
	if len(reader.read) != 1 {
		t.Errorf("read %v after the pass was cancelled, want the first site only", reader.read)
	}
}

// TestWorkspaceTrafficRecordsIrisReach: the same pass stores Iris's reach answer for Pulse's product over the same 30
// days; a failed read stores nothing and fails the pass (the traffic it measured stays recorded); no Iris, no read.
func TestWorkspaceTrafficRecordsIrisReach(t *testing.T) {
	now := mustTime("2026-11-07T10:00:00Z")
	sites := []*database.Site{trafficSite("a1", "org-a")}

	store := &fakeTrafficStore{sites: sites}
	reach := &fakeReach{orgs: []iris.UnreachableOrg{{OrgID: "org-a", Members: 2}, {OrgID: "org-z", Members: 1}}}
	j := &WorkspaceTrafficJob{store: store, reader: &fakeTrafficReader{}, reach: reach, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reach.product != "pulse" || reach.days != 30 {
		t.Errorf("asked Iris for %q over %d days, want pulse over 30", reach.product, reach.days)
	}
	if store.reaches != 1 || store.reach["org-a"] != 2 || store.reach["org-z"] != 1 || len(store.reach) != 2 || !store.reachAt.Equal(now) {
		t.Errorf("recorded %v at %v (%d writes), want Iris's answer as it came, once, at the pass's instant", store.reach, store.reachAt, store.reaches)
	}

	store = &fakeTrafficStore{sites: sites}
	j = &WorkspaceTrafficJob{store: store, reader: &fakeTrafficReader{}, reach: &fakeReach{err: errors.New("iris unavailable")}, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err == nil {
		t.Error("a failed reach read was answered as a complete pass")
	}
	if store.reaches != 0 || len(store.recorded) != 1 {
		t.Errorf("after a failed reach read: %d reach writes and %d traffic rows, want none and the traffic kept", store.reaches, len(store.recorded))
	}

	store = &fakeTrafficStore{sites: sites}
	j = &WorkspaceTrafficJob{store: store, reader: &fakeTrafficReader{}, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err != nil || store.reaches != 0 {
		t.Errorf("no Iris: %v, %d reach writes, want nothing asked and nothing written", err, store.reaches)
	}
}

// TestWorkspaceTrafficReadsNothingWithoutItsLastTimes: when the store cannot say when a workspace or Iris's answer was
// last measured, the pass measures nothing it cannot place and says so; one failing never stops the other.
func TestWorkspaceTrafficReadsNothingWithoutItsLastTimes(t *testing.T) {
	now := mustTime("2026-11-07T10:00:00Z")
	sites := []*database.Site{trafficSite("a1", "org-a")}

	store := &fakeTrafficStore{sites: sites, measuredErr: errors.New("db down")}
	reader := &fakeTrafficReader{}
	j := &WorkspaceTrafficJob{store: store, reader: reader, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err == nil || len(reader.read) != 0 {
		t.Errorf("the traffic times unreadable: %v, read %v, want an error and no site read", err, reader.read)
	}

	store = &fakeTrafficStore{sites: sites, reachLastErr: errors.New("db down")}
	reach := &fakeReach{orgs: []iris.UnreachableOrg{{OrgID: "org-a", Members: 1}}}
	reader = &fakeTrafficReader{}
	j = &WorkspaceTrafficJob{store: store, reader: reader, reach: reach, now: func() time.Time { return now }}
	before := testutil.ToFloat64(metrics.WorkspaceReachReads.WithLabelValues("error"))
	err := j.runOnce(context.Background())
	if err == nil || reach.product != "" || store.reaches != 0 {
		t.Errorf("the reach time unreadable: %v, Iris asked %q, %d writes, want an error and Iris not asked", err, reach.product, store.reaches)
	}
	if got := testutil.ToFloat64(metrics.WorkspaceReachReads.WithLabelValues("error")) - before; got != 1 {
		t.Errorf("reach reads{outcome=error} rose by %v, want 1", got)
	}
	if len(store.recorded) != 1 {
		t.Errorf("recorded %v, want org-a's traffic measured all the same", store.recorded)
	}
}

// TestWorkspaceReachHasItsOwnDayDueness: Iris is asked when its newest answer is a day old or missing, whatever the
// workspaces' traffic needs; a failed read is asked again at the next tick.
func TestWorkspaceReachHasItsOwnDayDueness(t *testing.T) {
	now := mustTime("2026-11-07T10:00:00Z")
	for _, tc := range []struct {
		name string
		last *time.Time
		due  bool
	}{
		{"never asked", nil, true},
		{"answered 23 hours ago", tptr("2026-11-06T11:00:00Z"), false},
		{"answered a day ago", tptr("2026-11-06T10:00:00Z"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No site is due: the reach step decides on its own.
			store := &fakeTrafficStore{
				reachLast: tc.last,
				measured:  map[string]time.Time{"org-a": mustTime("2026-11-07T09:00:00Z")},
				sites:     []*database.Site{trafficSite("a1", "org-a")},
			}
			reach := &fakeReach{orgs: []iris.UnreachableOrg{{OrgID: "org-a", Members: 1}}}
			j := &WorkspaceTrafficJob{store: store, reader: &fakeTrafficReader{}, reach: reach, now: func() time.Time { return now }}
			if err := j.runOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if asked := reach.product != ""; asked != tc.due || (store.reaches == 1) != tc.due {
				t.Errorf("Iris asked %v, %d reach writes, want asked and written: %v", asked, store.reaches, tc.due)
			}
			if len(store.recorded) != 0 {
				t.Errorf("recorded traffic %v, want none (org-a was measured an hour ago)", store.recorded)
			}
		})
	}

	store := &fakeTrafficStore{}
	reach := &fakeReach{err: errors.New("iris unavailable")}
	j := &WorkspaceTrafficJob{store: store, reader: &fakeTrafficReader{}, reach: reach, now: func() time.Time { return now }}
	if err := j.runOnce(context.Background()); err == nil {
		t.Fatal("a failed reach read was answered as a complete pass")
	}
	now = now.Add(time.Hour)
	reach.err, reach.orgs, reach.product = nil, []iris.UnreachableOrg{{OrgID: "org-a", Members: 1}}, ""
	if err := j.runOnce(context.Background()); err != nil || store.reaches != 1 {
		t.Errorf("an hour after a failed read: %v, %d reach writes, want Iris asked again and its answer stored", err, store.reaches)
	}
}
