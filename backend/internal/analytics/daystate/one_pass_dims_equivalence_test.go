package daystate_test

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// oneDimFixture seeds three Europe/Brussels days built for the dimension merges' hard cases: 30
// referrers tied at one visit each next to a few larger ones (the limit cut falls inside a tie),
// 24 language tags across four groups with a long tail (a pruned language merge drops a group's
// tail locales), unknown and blank countries/cities/regions (hide_unknown), and visitors who come
// back on another day (visitors are not additive across days).
func oneDimFixture(t *testing.T) (*chdash.Client, string, *time.Location, []time.Time) {
	t.Helper()
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	start := time.Date(2026, 3, 9, 0, 0, 0, 0, loc)
	days := []time.Time{start, start.AddDate(0, 0, 1), start.AddDate(0, 0, 2)}

	langs := []string{"en-US", "en-GB", "en-AU", "en-CA", "en-IE", "en-NZ", "en-ZA", "en-IN", "en-SG",
		"fr-FR", "fr-BE", "fr-CA", "fr-CH", "fr-LU", "de-DE", "de-AT", "de-CH", "de-LU", "nl-NL", "nl-BE",
		"es-ES", "es-MX", "es-AR", "es-CO"}
	countries := []string{"BE", "NL", "FR", "Unknown", "", "DE"}
	cities := []string{"Brussels", "", "Unknown", "Ghent", "Paris"}
	var events []rawEvent
	n := 0
	for di, d := range days {
		for s := 0; s < 40; s++ {
			n++
			vid := fmt.Sprintf("v-%d", s) // the same 40 visitors every day
			sid := fmt.Sprintf("s-%d-%d", di, s)
			ref := fmt.Sprintf("tied-%02d.example", s%30)
			if s >= 30 {
				ref = fmt.Sprintf("big-%d.example", s%3)
			}
			ts := d.Add(time.Duration(1+s%20) * time.Hour)
			ev := rawEvent{sessionID: sid, visitorID: vid, path: fmt.Sprintf("/p/%d", s%7), referrer: ref,
				country: countries[s%len(countries)], city: cities[s%len(cities)], region: cities[(s+1)%len(cities)],
				browser: []string{"Chrome", "Firefox", "Safari"}[s%3], os: "Linux",
				language: langs[s%len(langs)], timezone: "Europe/Brussels", ts: ts, duration: ptr(float64(10 + s))}
			events = append(events, ev)
			if s%4 == 0 {
				second := ev
				second.path = "/second"
				second.ts = ts.Add(2 * time.Minute)
				events = append(events, second)
			}
		}
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9300)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range days {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}
	return dsChClient(t, addr), siteID, loc, days
}

// TestOnePassDimsMatchThePerDimensionMerge (PULSE-335, pulse-backend#1060): the one-pass
// dimension merge (MergeAllDimsSQL, used up to daystateOnePassMaxRows) must give EXACTLY the
// dashboard the per-dimension merge (MergeDimSQL) gives: every card, in order, at the
// dashboard's limit (10, the cut inside a tie), the shared build's (250) and 0 (uncut on both), with
// hide_unknown on and off, over one day and over three. Then the language groups of both must
// equal the raw build's, which fills members from every language: a pruned language merge
// dropped a group's tail locales.
//
// Mutation: in MergeAllDimsSQL order ties by value DESC, drop the parent_hide_dims half of the
// hide clause, or cut "language" at dim_limit; or merge "language" at daystateDimLimit("$6", …)
// on the per-dimension path again. Each fails here.
func TestOnePassDimsMatchThePerDimensionMerge(t *testing.T) {
	chClient, siteID, loc, days := oneDimFixture(t)
	end := days[2].AddDate(0, 0, 1)
	ranges := map[string]database.TodaySinglePassInput{
		"three days":     buildSinglePassInput(siteID, days[0], end, loc, false),
		"one closed day": buildSinglePassInput(siteID, days[1], days[2], loc, false),
	}
	for name, base := range ranges {
		for _, limit := range []int{0, 10, chdash.SharedBuildListLimit} {
			for _, hide := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/limit=%d/hide=%v", name, limit, hide), func(t *testing.T) {
					in := base
					in.Limit, in.CountryLimit, in.HideUnknownLocations = limit, chdash.SharedBuildListLimit, hide
					ctx := context.Background()

					restore := chdash.SetDaystateOnePassMaxRows(math.MaxUint64)
					one, err := chClient.GetDashboardDaystate(ctx, in, "off")
					restore()
					if err != nil {
						t.Fatalf("one pass: %v", err)
					}
					restore = chdash.SetDaystateOnePassMaxRows(0)
					per, err := chClient.GetDashboardDaystate(ctx, in, "off")
					restore()
					if err != nil {
						t.Fatalf("per dimension: %v", err)
					}

					if limit == 10 && len(per.Dash.TopReferrers) != 10 {
						t.Fatalf("fixture sanity: %d referrers at limit 10, want a full card cut inside the tie", len(per.Dash.TopReferrers))
					}
					for _, c := range []struct {
						name      string
						got, want any
					}{
						{"TopReferrers", one.Dash.TopReferrers, per.Dash.TopReferrers},
						{"Channels", one.Dash.Channels, per.Dash.Channels},
						{"Countries", one.Dash.Countries, per.Dash.Countries},
						{"Cities", one.Dash.Cities, per.Dash.Cities},
						{"Regions", one.Dash.Regions, per.Dash.Regions},
						{"Languages", one.Dash.Languages, per.Dash.Languages},
						{"LanguageGroups", one.Dash.LanguageGroups, per.Dash.LanguageGroups},
						{"Timezones", one.Dash.Timezones, per.Dash.Timezones},
						{"Browsers", one.Dash.Browsers, per.Dash.Browsers},
						{"OS", one.Dash.OS, per.Dash.OS},
						{"Devices", one.Dash.Devices, per.Dash.Devices},
						{"ScreenResolutions", one.Dash.ScreenResolutions, per.Dash.ScreenResolutions},
					} {
						if !reflect.DeepEqual(c.got, c.want) {
							t.Errorf("%s: one pass\n %s\nper dimension\n %s", c.name, dumpRows(c.got), dumpRows(c.want))
						}
					}
					if !reflect.DeepEqual(one.Dash, per.Dash) {
						t.Error("the two dashboards differ outside the dimension cards")
					}

					raw, err := chClient.GetDashboardCH(ctx, in, time.Now(), 2*time.Second)
					if err != nil {
						t.Fatalf("raw GetDashboardCH: %v", err)
					}
					if !reflect.DeepEqual(one.Dash.LanguageGroups, raw.LanguageGroups) {
						t.Errorf("LanguageGroups differ from the raw build:\n state %s\n raw   %s", dumpRows(one.Dash.LanguageGroups), dumpRows(raw.LanguageGroups))
					}
					if hide {
						for _, c := range one.Dash.Countries {
							if c.Country == "Unknown" || c.Country == "" {
								t.Fatalf("hide_unknown: country %q served", c.Country)
							}
						}
					}
				})
			}
		}
	}
}
