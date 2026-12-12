package daystatebuilder

import (
	"context"
	"testing"
	"time"
)

// TestScheduleBuildsAllIsTheBuildersOwnWalk: BuildsAll offers exactly the days the builder's own walk reaches. Census
// classifies every candidate day of every tier as BuildPlan would; with no state anywhere, every candidate is a stale
// day it lists. So for every day in a window around the horizon (the future, today, the tiers, past the backfill
// horizon, before the retention cutoff), BuildsAll must say yes exactly for the days Census lists, under each
// schedule and retention below.
//
// MUTATION CHECK: BuildsAll counting the open day without OpenDayEnabled, or ignoring the site's retention, fails the
// matching case; a hand-rolled horizon (today minus BackfillDays) off by one fails the edge of the backfill tier.
func TestScheduleBuildsAllIsTheBuildersOwnWalk(t *testing.T) {
	tz := "Europe/Brussels"
	loc := mustLoc(t, tz)
	now := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)
	nowLocal := now.In(loc)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)

	for _, tc := range []struct {
		name      string
		sched     Schedule
		retention int
	}{
		{"open day on, Cloud's code default horizon", Schedule{OpenDayEnabled: true, RecentClosedDays: 5, BackfillDays: 90}, 0},
		{"open day off", Schedule{OpenDayEnabled: false, RecentClosedDays: 5, BackfillDays: 90}, 0},
		{"production's horizon, one month of retention", Schedule{OpenDayEnabled: true, RecentClosedDays: 5, BackfillDays: 400}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := SiteSchedulingInput{SiteID: "s", TZ: tz, RecentlyViewed: true, RetentionMonths: tc.retention}
			stale, err := Census(context.Background(), Deps{
				Sites: []SiteSchedulingInput{site}, Now: func() time.Time { return now },
				OpenDayEnabled: tc.sched.OpenDayEnabled,
				Params:         SchedulingParams{RecentClosedDays: tc.sched.RecentClosedDays, BackfillDays: tc.sched.BackfillDays},
				StatusFn: func(_ context.Context, _ string, days []time.Time, _ *time.Location, _ time.Time) ([]DayStatus, error) {
					out := make([]DayStatus, 0, len(days))
					for _, d := range days {
						out = append(out, DayStatus{Day: d}) // no state: Meta.Exists false
					}
					return out, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			walked := map[string]bool{}
			for _, d := range stale {
				walked[dayStr(d.Day)] = true
			}
			if len(walked) == 0 {
				t.Fatal("the builder's walk offered no day at all")
			}
			for n := -3; n <= tc.sched.BackfillDays+3; n++ {
				d := today.AddDate(0, 0, -n)
				if got, want := tc.sched.BuildsAll(tz, tc.retention, now, []time.Time{d}), walked[dayStr(d)]; got != want {
					t.Errorf("%s (%d days ago): BuildsAll = %v, the builder's walk %v", dayStr(d), n, got, want)
				}
			}
			// Several days at once: all offered, or not.
			if !tc.sched.BuildsAll(tz, tc.retention, now, []time.Time{today.AddDate(0, 0, -1), today.AddDate(0, 0, -2)}) {
				t.Error("yesterday and the day before: want offered")
			}
			if tc.sched.BuildsAll(tz, tc.retention, now, []time.Time{today.AddDate(0, 0, -1), today.AddDate(0, 0, -(tc.sched.BackfillDays + 1))}) {
				t.Error("one day past the horizon among offered ones: want not offered")
			}
		})
	}
}

// TestScheduleBuildsAllRefusesWhatTheBuilderSkips: a site whose stored timezone the builder cannot load is skipped by
// it (siteCandidateDays), so nothing is offered; an empty list is not "everything offered".
func TestScheduleBuildsAllRefusesWhatTheBuilderSkips(t *testing.T) {
	s := Schedule{OpenDayEnabled: true, RecentClosedDays: 5, BackfillDays: 90}
	now := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)
	yesterday := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if s.BuildsAll("Not/A_Zone", 0, now, []time.Time{yesterday}) {
		t.Error("a timezone the builder cannot load: want nothing offered")
	}
	if s.BuildsAll("UTC", 0, now, nil) {
		t.Error("no day: want false")
	}
	if !s.BuildsAll("UTC", 0, now, []time.Time{yesterday}) {
		t.Error("yesterday in UTC: want offered")
	}
}

// TestScheduleFromEnvIsTheBuildersReader: the server's view of the schedule is read by the reader the builder's own
// configuration uses (withSettings calls ScheduleFromEnv), so for any environment the two agree, and a malformed value
// is refused rather than defaulted.
func TestScheduleFromEnvIsTheBuildersReader(t *testing.T) {
	for _, env := range []map[string]string{
		{"DAYSTATE_OPEN_DAY": "", "DAYSTATE_RECENT_CLOSED_DAYS": "", "DAYSTATE_BACKFILL_DAYS": ""},
		{"DAYSTATE_OPEN_DAY": "on", "DAYSTATE_RECENT_CLOSED_DAYS": "3", "DAYSTATE_BACKFILL_DAYS": "400"},
		{"DAYSTATE_OPEN_DAY": "off", "DAYSTATE_RECENT_CLOSED_DAYS": "", "DAYSTATE_BACKFILL_DAYS": "30"},
	} {
		for k, v := range env {
			t.Setenv(k, v)
		}
		t.Setenv("INGEST_TARGET", "clickhouse")
		sched, err := ScheduleFromEnv()
		if err != nil {
			t.Fatalf("%v: ScheduleFromEnv: %v", env, err)
		}
		cfg, err := ForServer("postgres://pulse@db/pulse", "clickhouse:9000", "pulse", "secret", "pulse")
		if err != nil {
			t.Fatalf("%v: ForServer: %v", env, err)
		}
		if cfg.Schedule() != sched {
			t.Errorf("%v: the builder's schedule %+v, the server's view %+v", env, cfg.Schedule(), sched)
		}
	}
	t.Setenv("DAYSTATE_OPEN_DAY", "on")
	t.Setenv("DAYSTATE_RECENT_CLOSED_DAYS", "5")
	t.Setenv("DAYSTATE_BACKFILL_DAYS", "400")
	if sched, _ := ScheduleFromEnv(); sched != (Schedule{OpenDayEnabled: true, RecentClosedDays: 5, BackfillDays: 400}) {
		t.Errorf("explicit settings: got %+v", sched)
	}
	for k, bad := range map[string]string{"DAYSTATE_OPEN_DAY": "yes", "DAYSTATE_BACKFILL_DAYS": "-1", "DAYSTATE_RECENT_CLOSED_DAYS": "five"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, bad)
			if _, err := ScheduleFromEnv(); err == nil {
				t.Errorf("%s=%q: want a refusal", k, bad)
			}
		})
	}
}
