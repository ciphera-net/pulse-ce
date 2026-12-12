package retentionnotice

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// The purge deletes a 6-month site's events 182.5 days after they happened (database.EventsRetentionCutoff), so a site
// whose first counted pageview was 16-09-2026 09:30 UTC first loses data on 17-03-2027 at 21:30 UTC, the first
// deletion measured in production on 28-11-2026. The notice is due from 30 days before until it happens.
//
// MUST FAIL ON: a notice a day early or after the deletion started; a period read in other arithmetic than the purge's;
// a deletion before the floor announced; a site that keeps everything noticed.
func TestDecide(t *testing.T) {
	oldest := mustTime("2026-09-16T09:30:00Z")
	at := mustTime("2027-03-17T21:30:00Z")
	if n, _ := Decide(oldest, 6, at.Add(-40*24*time.Hour)); !n.FirstDeletionAt.Equal(at) {
		t.Fatalf("first deletion at %s, want %s (182.5 days, the purge's arithmetic)", n.FirstDeletionAt, at)
	}
	for _, tc := range []struct {
		name   string
		months int
		now    time.Time
		due    bool
	}{
		{"31 days before", 6, at.Add(-31 * 24 * time.Hour), false},
		{"30 days before, to the second", 6, at.Add(-NoticeBefore), true},
		{"a day before", 6, at.Add(-24 * time.Hour), true},
		{"a second before", 6, at.Add(-time.Second), true},
		{"the moment it happens", 6, at, false},
		{"after it started", 6, at.Add(time.Hour), false},
		{"a site that keeps everything", 0, at.Add(-24 * time.Hour), false},
		// 24 months: 730 days after the first counted pageview.
		{"24 months, a year in", 24, at, false},
		{"24 months, 20 days before", 24, oldest.Add(730*24*time.Hour - 20*24*time.Hour), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, due := Decide(oldest, tc.months, tc.now); due != tc.due {
				t.Errorf("due = %v, want %v", due, tc.due)
			}
		})
	}
	// * A deletion that starts before the floor is never announced, even inside its 30 days.
	before := InForceFrom.Add(-time.Hour)
	if _, due := Decide(before.Add(-182*24*time.Hour-12*time.Hour), 6, before.Add(-24*time.Hour)); due {
		t.Error("a deletion before InForceFrom was announced")
	}
}

// mayBeDue only narrows: a site it keeps must still pass Decide, and it must never drop one Decide would notice.
func TestMayBeDue(t *testing.T) {
	now := mustTime("2027-02-20T12:00:00Z")
	for _, tc := range []struct {
		name  string
		first string
		keep  int
		want  bool
	}{
		{"first event 6 months ago", "2026-09-16T09:30:00Z", 6, true},
		{"first event 4 months ago", "2026-10-20T00:00:00Z", 6, false},
		{"a 24-month site, first event 6 months ago", "2026-09-16T09:30:00Z", 24, false},
		{"keeps everything", "2025-01-01T00:00:00Z", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := database.DataDeletionNoticeSite{FirstEventAt: mustTime(tc.first), RetentionMonths: tc.keep}
			if got := mayBeDue(s, now); got != tc.want {
				t.Errorf("mayBeDue = %v, want %v", got, tc.want)
			}
		})
	}
	// * The boundary: a first event exactly as old as the first counted pageview of a site due now is kept.
	oldest := now.Add(-retentionSpan(6, now)).Add(NoticeBefore - time.Hour)
	if _, due := Decide(oldest, 6, now); !due {
		t.Fatal("fixture: the site should be due")
	}
	if !mayBeDue(database.DataDeletionNoticeSite{FirstEventAt: oldest, RetentionMonths: 6}, now) {
		t.Error("the cheap filter dropped a site that is due")
	}
}

type fakeStore struct {
	sites    []database.DataDeletionNoticeSite
	first    map[string]sql.NullTime
	firstErr map[string]error
	members  map[string][]string
	produced []produced
}

type produced struct {
	org, key, link, label string
	site                  string
	recipients            []string
	payload               map[string]any
}

func (f *fakeStore) ListDataDeletionNoticeSites(context.Context) ([]database.DataDeletionNoticeSite, error) {
	return f.sites, nil
}

func (f *fakeStore) FirstCountedPageview(_ context.Context, siteID string) (sql.NullTime, error) {
	if err := f.firstErr[siteID]; err != nil {
		return sql.NullTime{}, err
	}
	return f.first[siteID], nil
}

func (f *fakeStore) ListSiteMembersWithPermission(_ context.Context, _, siteID, perm string) ([]string, error) {
	if perm != "analytics.export" {
		return nil, errors.New("asked for " + perm + ", want analytics.export")
	}
	return f.members[siteID], nil
}

func (f *fakeStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage,
	link, label *string, opts messaging.ProduceOpts) (string, int, error) {
	if typ != notifications.AccountDataDeletionNotice {
		return "", 0, errors.New("produced " + string(typ))
	}
	p := produced{org: org, key: opts.DedupKey, link: *link, label: *label}
	if opts.SiteID != nil {
		p.site = *opts.SiteID
	}
	for _, r := range opts.Recipients {
		p.recipients = append(p.recipients, r.SubjectRef)
	}
	_ = json.Unmarshal(payload, &p.payload)
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, err
	}
	f.produced = append(f.produced, p)
	return "event", len(opts.Recipients), nil
}

// A pass notices exactly the sites inside their 30 days, once each, to the members who can export, with the days in
// the site's own calendar; reads only while a switch is engaged; skips a site nobody can export; counts a failed read
// and goes on.
//
// MUST FAIL ON: a site outside its window noticed; the whole team addressed instead of those who can export; a day in
// UTC for a site in Brussels; a pass that stops at the first failure; a notice produced on a read-only pass.
func TestRunOnce(t *testing.T) {
	now := mustTime("2027-02-20T12:00:00Z")
	valid := func(s string) sql.NullTime { return sql.NullTime{Time: mustTime(s), Valid: true} }
	store := &fakeStore{
		sites: []database.DataDeletionNoticeSite{
			// Due: first counted pageview 16-09-2026 23:30 UTC (00:30 on the 17th in Brussels); deletion 18-03-2027 11:30 UTC.
			{SiteID: "site-due", OrganizationID: "org-1", Domain: "example.com", Timezone: "Europe/Brussels",
				FirstEventAt: mustTime("2026-09-16T23:00:00Z"), RetentionMonths: 6},
			// Not yet: first counted pageview 2026-10-20 (deletion in April, more than 30 days out).
			{SiteID: "site-later", OrganizationID: "org-1", Domain: "later.example", FirstEventAt: mustTime("2026-10-20T00:00:00Z"), RetentionMonths: 6},
			// A first event old enough, but a data reset left no counted pageview that old.
			{SiteID: "site-reset", OrganizationID: "org-2", Domain: "reset.example", FirstEventAt: mustTime("2026-08-01T00:00:00Z"), RetentionMonths: 6},
			// Nobody can export it.
			{SiteID: "site-orphan", OrganizationID: "org-3", Domain: "orphan.example", FirstEventAt: mustTime("2026-09-17T00:00:00Z"), RetentionMonths: 6},
			// Its read fails: counted, the others still run.
			{SiteID: "site-broken", OrganizationID: "org-4", Domain: "broken.example", FirstEventAt: mustTime("2026-09-17T00:00:00Z"), RetentionMonths: 6},
		},
		first: map[string]sql.NullTime{
			"site-due":    valid("2026-09-16T23:30:00Z"),
			"site-later":  valid("2026-10-20T08:00:00Z"),
			"site-reset":  valid("2026-11-01T00:00:00Z"),
			"site-orphan": valid("2026-09-17T08:00:00Z"),
		},
		firstErr: map[string]error{"site-broken": errors.New("clickhouse down")},
		members:  map[string][]string{"site-due": {"user-a", "user-b"}},
	}
	j := New(store, nil, Config{})
	j.now = func() time.Time { return now }

	// * Read-only first: nothing produced.
	if err := j.RunOnce(context.Background(), false); err == nil {
		t.Error("a pass with a failed read reported success")
	}
	if len(store.produced) != 0 {
		t.Fatalf("a read-only pass produced %+v", store.produced)
	}

	if err := j.RunOnce(context.Background(), true); err == nil {
		t.Error("a pass with a failed read reported success")
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d notices, want 1 (site-due): %+v", len(store.produced), store.produced)
	}
	p := store.produced[0]
	if p.org != "org-1" || p.site != "site-due" || p.key != "account_data_deletion_notice:site-due" ||
		p.link != "/sites/site-due/settings?tab=integrations" || p.label != "export_data" {
		t.Errorf("event = %+v", p)
	}
	if len(p.recipients) != 2 || p.recipients[0] != "user-a" || p.recipients[1] != "user-b" {
		t.Errorf("recipients = %v, want the members who can export", p.recipients)
	}
	want := map[string]any{"site_id": "site-due", "domain": "example.com", "deletes_from": "2027-03-18",
		"oldest_day": "2026-09-17", "retention_months": float64(6)}
	for k, v := range want {
		if p.payload[k] != v {
			t.Errorf("payload[%s] = %v, want %v (the days in Brussels)", k, p.payload[k], v)
		}
	}
	if len(p.payload) != len(want) {
		t.Errorf("payload %v has keys beyond %v", p.payload, want)
	}

	// * A second pass produces again under the same key: the chokepoint and Iris keep it to one.
	store.firstErr = nil
	if err := j.RunOnce(context.Background(), true); err != nil {
		t.Errorf("a clean pass: %v", err)
	}
	if len(store.produced) != 2 || store.produced[1].key != p.key {
		t.Errorf("the repeat: %+v", store.produced)
	}
}

func TestStartNeedsFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Start ran without the kill switches")
		}
	}()
	Start(context.Background(), &fakeStore{}, nil, Config{})
}
