//go:build !community

package jobs

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// weeklyUpcomingJob is the weekly job over the fake store, at now, with the floor of newWeeklyJob (09-11-2026 00:00 UTC).
func weeklyUpcomingJob(store *fakeWeeklyStore, now time.Time) *WeeklySummaryJob {
	j, _ := newWeeklyJob(store, &fakeWeeklyReader{}, now)
	return j
}

type weeklySlotRow struct {
	Org, Week, Slot, Due, Zone string
	Blocked                    []string
}

func slotRows(rows []WeeklyUpcoming) []weeklySlotRow {
	out := make([]weeklySlotRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, weeklySlotRow{r.OrganizationID, r.Week.Format("2006-01-02"), r.Slot.UTC().Format(time.RFC3339), r.Due.UTC().Format(time.RFC3339), r.Zone, r.Blocked})
	}
	return out
}

func brusselsWorkspace() *fakeWeeklyStore {
	return newFakeWeeklyStore(weeklySite("s1", orgA, "a.example", "Europe/Brussels", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
}

// TestWeeklyUpcomingSlots: the slots still to go, by the job's own WeeklySlot and weeklyDue, and the rules runOnce
// applies to a week it will not touch.
func TestWeeklyUpcomingSlots(t *testing.T) {
	const monday = "2026-11-09"
	t.Run("before Monday's slot: that slot is the one to come", func(t *testing.T) {
		now := time.Date(2026, 11, 9, 6, 0, 0, 0, time.UTC) // 07:00 in Brussels
		got, err := weeklyUpcomingJob(brusselsWorkspace(), now).UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		// Two candidates are considered, the slot that has just passed (last Monday's, whose window closed days ago) and
		// the next: only Monday's is still to go.
		want := []weeklySlotRow{{orgA, "2026-11-02", "2026-11-09T07:00:00Z", "2026-11-09T07:00:00Z", "Europe/Brussels", nil}}
		if rows := slotRows(got); !reflect.DeepEqual(rows, want) {
			t.Errorf("slots\n got %+v\nwant %+v", rows, want)
		}
	})

	t.Run("just after the slot, unrecorded: it goes on the next tick, and next Monday's follows", func(t *testing.T) {
		now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC) // 08:30 in Brussels
		got, err := weeklyUpcomingJob(brusselsWorkspace(), now).UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		want := []weeklySlotRow{
			{orgA, "2026-11-02", "2026-11-09T07:00:00Z", "2026-11-09T07:00:00Z", "Europe/Brussels", nil},
			{orgA, "2026-11-09", "2026-11-16T07:00:00Z", "2026-11-16T07:00:00Z", "Europe/Brussels", nil},
		}
		if rows := slotRows(got); !reflect.DeepEqual(rows, want) {
			t.Errorf("slots\n got %+v\nwant %+v", rows, want)
		}
		if !got[0].Week.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) || got[0].Week.Location() != time.UTC {
			t.Errorf("the week is a civil date at UTC midnight: %s", got[0].Week)
		}
	})

	t.Run("a week the job recorded is not upcoming, whatever its status", func(t *testing.T) {
		now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)
		for _, status := range []string{database.WeeklySummarySent, database.WeeklySummaryQuiet, database.WeeklySummaryMissed, database.WeeklySummaryFailed} {
			store := brusselsWorkspace()
			store.rows[weeklyKey(orgA, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))] = database.WeeklySummaryRow{
				OrganizationID: orgA, WeekStart: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), Status: status, ClaimedAt: now.Add(-20 * time.Minute)}
			got, err := weeklyUpcomingJob(store, now).UpcomingSlots(context.Background(), now)
			if err != nil {
				t.Fatal(err)
			}
			if rows := slotRows(got); len(rows) != 1 || rows[0].Week != monday {
				t.Errorf("recorded %s: %+v, want only the week after", status, rows)
			}
		}
	})

	t.Run("a claimed week is being read by the other replica, until its claim goes stale", func(t *testing.T) {
		now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)
		week := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
		for _, c := range []struct {
			claimedAgo time.Duration
			listed     bool
		}{{5 * time.Minute, false}, {29 * time.Minute, false}, {31 * time.Minute, true}} {
			store := brusselsWorkspace()
			store.rows[weeklyKey(orgA, week)] = database.WeeklySummaryRow{OrganizationID: orgA, WeekStart: week, Status: database.WeeklySummaryClaimed, ClaimedAt: now.Add(-c.claimedAgo)}
			got, err := weeklyUpcomingJob(store, now).UpcomingSlots(context.Background(), now)
			if err != nil {
				t.Fatal(err)
			}
			if listed := len(got) == 2; listed != c.listed {
				t.Errorf("claimed %s ago: %d slots, listed=%v want %v", c.claimedAgo, len(got), listed, c.listed)
			}
		}
	})

	t.Run("a slot whose window closed is never sent late, so it is not upcoming", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC) // Tuesday: Monday's slot was 27 hours ago
		got, err := weeklyUpcomingJob(brusselsWorkspace(), now).UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		if rows := slotRows(got); len(rows) != 1 || rows[0].Slot != "2026-11-16T07:00:00Z" {
			t.Errorf("only next Monday's: %+v", rows)
		}
		// And 23 hours after, it still is.
		now = time.Date(2026, 11, 10, 6, 0, 0, 0, time.UTC)
		if got, _ = weeklyUpcomingJob(brusselsWorkspace(), now).UpcomingSlots(context.Background(), now); len(got) != 2 {
			t.Errorf("23 hours after the slot, inside the window: %+v", slotRows(got))
		}
	})

	t.Run("a site west of the oldest one holds the slot until its own week ends", func(t *testing.T) {
		store := newFakeWeeklyStore(
			weeklySite("s1", orgA, "a.example", "Europe/Brussels", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			weeklySite("s2", orgA, "b.example", "America/Los_Angeles", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
		)
		now := time.Date(2026, 11, 9, 5, 0, 0, 0, time.UTC)
		got, err := weeklyUpcomingJob(store, now).UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		want := []weeklySlotRow{{orgA, "2026-11-02", "2026-11-09T07:00:00Z", "2026-11-09T08:00:00Z", "Europe/Brussels", nil}} // Los Angeles' Monday 00:00 is 08:00 UTC
		if rows := slotRows(got); !reflect.DeepEqual(rows, want) {
			t.Errorf("slots\n got %+v\nwant %+v", rows, want)
		}
	})

	t.Run("the slot keeps its hour across the end of summer time", func(t *testing.T) {
		now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC) // Brussels was on CEST until 25 October
		store := brusselsWorkspace()
		j, _ := newWeeklyJob(store, &fakeWeeklyReader{}, now)
		j.cfg.NotBefore = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		got, err := j.UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		// Monday 19 October's slot (06:00 UTC, CEST) closed its window; Monday 26 October is 08:00 CET, 07:00 UTC.
		want := []weeklySlotRow{{orgA, "2026-10-19", "2026-10-26T07:00:00Z", "2026-10-26T07:00:00Z", "Europe/Brussels", nil}}
		if rows := slotRows(got); !reflect.DeepEqual(rows, want) {
			t.Errorf("slots\n got %+v\nwant %+v", rows, want)
		}
	})

	t.Run("the floor: a slot before it is never sent, no floor at all means the loop never started", func(t *testing.T) {
		now := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC) // an hour after the 2 November slot, a week before the floor
		got, err := weeklyUpcomingJob(brusselsWorkspace(), now).UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || !reflect.DeepEqual(got[0].Blocked, []string{"floor:WEEKLY_SUMMARY_NOT_BEFORE"}) || got[1].Blocked != nil {
			t.Errorf("the slot before the floor is blocked by it, the one after is not: %+v", slotRows(got))
		}

		j := NewWeeklySummaryJob(brusselsWorkspace(), &fakeWeeklyReader{}, nil, WeeklySummaryConfig{}, func() time.Time { return now })
		got, err = j.UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got {
			if !reflect.DeepEqual(r.Blocked, []string{"not_configured:WEEKLY_SUMMARY_NOT_BEFORE"}) {
				t.Errorf("no floor: %+v", slotRows(got))
			}
		}
	})

	t.Run("each workspace by its own oldest site, in the store's order", func(t *testing.T) {
		store := newFakeWeeklyStore(
			weeklySite("a1", orgA, "a.example", "Europe/Brussels", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
			weeklySite("b1", orgB, "b.example", "Asia/Tokyo", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		)
		now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)
		got, err := weeklyUpcomingJob(store, now).UpcomingSlots(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		// Tokyo's Monday 08:00 is Sunday 23:00 UTC: its 9 November slot passed 8.5 hours ago, the next is 15 November 23:00.
		// 🔑 The floor (09-11-2026 00:00 UTC) is read against the slot's instant, and Tokyo's first slot is an hour before it.
		belowFloor := []string{"floor:WEEKLY_SUMMARY_NOT_BEFORE"}
		want := []weeklySlotRow{
			{orgA, "2026-11-02", "2026-11-09T07:00:00Z", "2026-11-09T07:00:00Z", "Europe/Brussels", nil},
			{orgA, "2026-11-09", "2026-11-16T07:00:00Z", "2026-11-16T07:00:00Z", "Europe/Brussels", nil},
			{orgB, "2026-11-02", "2026-11-08T23:00:00Z", "2026-11-08T23:00:00Z", "Asia/Tokyo", belowFloor},
			{orgB, "2026-11-09", "2026-11-15T23:00:00Z", "2026-11-15T23:00:00Z", "Asia/Tokyo", nil},
		}
		if rows := slotRows(got); !reflect.DeepEqual(rows, want) {
			t.Errorf("slots\n got %+v\nwant %+v", rows, want)
		}
	})
}

// TestWeeklyUpcomingSlotsReadsTheStoreTheJobReads: the same two reads as runOnce, and a failure of either fails the
// answer.
func TestWeeklyUpcomingSlotsReadsTheStoreTheJobReads(t *testing.T) {
	now := time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)
	for _, c := range []struct{ name, failing string }{{"sites", "sites"}, {"recorded weeks", "weeks"}} {
		store := &failingWeeklyStore{fakeWeeklyStore: brusselsWorkspace(), failing: c.failing}
		j := NewWeeklySummaryJob(store, &fakeWeeklyReader{}, nil, WeeklySummaryConfig{NotBefore: weeklyFloor}, func() time.Time { return now })
		if got, err := j.UpcomingSlots(context.Background(), now); !errors.Is(err, errUpcomingRead) || got != nil {
			t.Errorf("%s failing: %+v %v", c.name, got, err)
		}
	}
}

type failingWeeklyStore struct {
	*fakeWeeklyStore
	failing string
}

func (f *failingWeeklyStore) ListWeeklySummarySites(ctx context.Context) ([]*database.Site, error) {
	if f.failing == "sites" {
		return nil, errUpcomingRead
	}
	return f.fakeWeeklyStore.ListWeeklySummarySites(ctx)
}

func (f *failingWeeklyStore) ListWeeklySummaries(ctx context.Context, from time.Time) ([]database.WeeklySummaryRow, error) {
	if f.failing == "weeks" {
		return nil, errUpcomingRead
	}
	return f.fakeWeeklyStore.ListWeeklySummaries(ctx, from)
}
