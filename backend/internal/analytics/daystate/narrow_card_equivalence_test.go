package daystate_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestNarrowCardReadsMatchTheSharedBuild (PULSE-338, pulse-backend#1067): the headline-only and
// series-only reads (chdash.GetStatsDaystate, GetSeriesDaystate) must return EXACTLY what the full
// shared-build merge (GetSharedBuildDaystate) carries for the same range: every Stats field,
// pointers compared by value, and every row of both series grains. Over the whole seven-day range
// and over one closed day (the "yesterday" shape the change exists for).
//
// Mutation: in GetStatsDaystate pin a different range, or drop a field from statsFromHeadline's
// mapping only on the narrow path; in GetSeriesDaystate swap the grains — each fails here.
func TestNarrowCardReadsMatchTheSharedBuild(t *testing.T) {
	chClient, week, days := sevenDayStateFixture(t)
	oneDay := week
	oneDay.StartDate, oneDay.EndDate = days[6], days[6].AddDate(0, 0, 1)

	for name, in := range map[string]database.TodaySinglePassInput{"seven days": week, "one closed day": oneDay} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			full, err := chClient.GetSharedBuildDaystate(ctx, in, "off")
			if err != nil {
				t.Fatalf("GetSharedBuildDaystate: %v", err)
			}

			stats, err := chClient.GetStatsDaystate(ctx, in, "off")
			if err != nil {
				t.Fatalf("GetStatsDaystate: %v", err)
			}
			if stats == nil || full.Stats == nil || !reflect.DeepEqual(*stats, *full.Stats) {
				t.Fatalf("narrow Stats = %+v, want the full merge's %+v", stats, full.Stats)
			}
			if stats.Pageviews == 0 {
				t.Fatal("fixture sanity: no pageviews in range")
			}

			for interval, want := range map[string][]*database.DailyStat{"hour": full.SeriesHour, "day": full.SeriesDay} {
				got, err := chClient.GetSeriesDaystate(ctx, in, interval, "off")
				if err != nil {
					t.Fatalf("GetSeriesDaystate(%s): %v", interval, err)
				}
				if len(got) != len(want) || len(want) == 0 {
					t.Fatalf("%s: %d rows, want %d (non-empty)", interval, len(got), len(want))
				}
				for i := range want {
					if !reflect.DeepEqual(*got[i], *want[i]) {
						t.Fatalf("%s[%d] = %+v, want %+v", interval, i, *got[i], *want[i])
					}
				}
			}

			if _, err := chClient.GetSeriesDaystate(ctx, in, "minute", "off"); err == nil {
				t.Fatal("GetSeriesDaystate(minute) returned no error; an unsupported grain must never read as an empty series")
			}
		})
	}
}
