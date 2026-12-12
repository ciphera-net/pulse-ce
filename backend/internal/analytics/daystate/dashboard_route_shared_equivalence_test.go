package daystate_test

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDashboardRouteFromTheSharedBuildMatchesItsOwnMerge (PULSE-338): the dashboard route now reads
// its day-state answer from the card readers' shared build (one merge at chdash.SharedBuildListLimit
// carrying both series grains, truncated to the route's own limit by the SharedBuild accessors)
// instead of its own merge at its own limit and interval (GetDashboardDaystate). Every card the
// route serves must be identical either way: the headline, the series of the request's grain,
// every limit-bound list at the route's limit of 10, countries at its country limit, channels,
// goals and scroll depth, and the pinned snapshot. Over the whole seven-day range and one closed
// day ("yesterday"), at both grains. The fixture's 13-path tail makes the truncation real.
//
// Mutation: in chdash.SharedBuild, truncate a list one row short (or to the build's own size), or
// merge the shared build's series at "hour" for both grains; each fails here.
func TestDashboardRouteFromTheSharedBuildMatchesItsOwnMerge(t *testing.T) {
	chClient, week, days := sevenDayStateFixture(t)
	oneDay := week
	oneDay.StartDate, oneDay.EndDate = days[6], days[6].AddDate(0, 0, 1)
	const routeLimit = 10

	for name, rng := range map[string]database.TodaySinglePassInput{"seven days": week, "one closed day": oneDay} {
		for _, interval := range []string{"day", "hour"} {
			t.Run(name+"/"+interval, func(t *testing.T) {
				ctx := context.Background()
				direct := rng
				direct.Interval, direct.Limit, direct.CountryLimit = interval, routeLimit, chdash.SharedBuildListLimit
				own, err := chClient.GetDashboardDaystate(ctx, direct, "off")
				if err != nil {
					t.Fatalf("GetDashboardDaystate: %v", err)
				}

				shared := rng
				shared.Interval, shared.Limit, shared.CountryLimit = interval, chdash.SharedBuildListLimit, chdash.SharedBuildListLimit
				res, err := chClient.GetSharedBuildDaystateResult(ctx, shared, "off")
				if err != nil {
					t.Fatalf("GetSharedBuildDaystateResult: %v", err)
				}
				sb := &chdash.SharedBuild{Dash: res.Dash, SnapshotAt: res.SnapshotAt, BuiltLimit: chdash.SharedBuildListLimit, FromDaystate: true}
				want := own.Dash

				if !res.SnapshotAt.Equal(own.SnapshotAt) {
					t.Fatalf("SnapshotAt = %s, want the route's own pin %s", res.SnapshotAt, own.SnapshotAt)
				}
				if want.Stats == nil || want.Stats.Pageviews == 0 || !reflect.DeepEqual(sb.Dash.Stats, want.Stats) {
					t.Fatalf("Stats = %+v, want %+v (non-empty)", sb.Dash.Stats, want.Stats)
				}
				series := sb.SeriesForInterval(interval)
				if len(series) == 0 || !reflect.DeepEqual(series, want.DailyStats) {
					t.Fatalf("series(%s): got %d rows, want %d; first differing rows differ", interval, len(series), len(want.DailyStats))
				}

				for _, c := range []struct {
					name      string
					got, want any
				}{
					{"TopPages", sb.TopPages(routeLimit), want.TopPages},
					{"EntryPages", sb.EntryPages(routeLimit), want.EntryPages},
					{"ExitPages", sb.ExitPages(routeLimit), want.ExitPages},
					{"TopReferrers", sb.TopReferrers(routeLimit), want.TopReferrers},
					{"Languages", sb.Languages(routeLimit), want.Languages},
					{"LanguageGroups", sb.LanguageGroups(routeLimit), want.LanguageGroups},
					{"Timezones", sb.Timezones(routeLimit), want.Timezones},
					{"Cities", sb.Cities(routeLimit), want.Cities},
					{"Regions", sb.Regions(routeLimit), want.Regions},
					{"Browsers", sb.Browsers(routeLimit), want.Browsers},
					{"OS", sb.OS(routeLimit), want.OS},
					{"Devices", sb.Devices(routeLimit), want.Devices},
					{"ScreenResolutions", sb.ScreenResolutions(routeLimit), want.ScreenResolutions},
					{"Campaigns", sb.Campaigns(routeLimit), want.Campaigns},
					{"Countries", sb.Countries(chdash.SharedBuildListLimit), want.Countries},
					{"Channels", sb.Dash.Channels, want.Channels},
					{"GoalCounts", sb.Dash.GoalCounts, want.GoalCounts},
					{"ScrollDepth", sb.Dash.ScrollDepth, want.ScrollDepth},
				} {
					if !reflect.DeepEqual(c.got, c.want) {
						t.Errorf("%s differs between the shared build and the route's own merge:\n got  %s\n want %s", c.name, dumpRows(c.got), dumpRows(c.want))
					}
				}
				if len(want.TopPages) != routeLimit {
					t.Fatalf("fixture sanity: the route's TopPages has %d rows, want %d (a tail to truncate)", len(want.TopPages), routeLimit)
				}
			})
		}
	}
}

// dumpRows renders a slice of row pointers by value for a failure message.
func dumpRows(v any) string {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return reflectString(rv)
	}
	out := "["
	for i := 0; i < rv.Len(); i++ {
		if i > 0 {
			out += " "
		}
		out += reflectString(rv.Index(i))
	}
	return out + "]"
}

func reflectString(v reflect.Value) string {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return "nil"
		}
		v = v.Elem()
	}
	return fmt.Sprintf("%+v", v.Interface())
}
