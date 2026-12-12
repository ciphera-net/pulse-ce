package botfiltersettle

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The visit's arrival is the channel the dashboard files its first page under (database.ChannelCaseExpr, which
// visitsSQL reads through database.ChannelCaseExprCH). The one-page wait leaves alone exactly the arrivals from a
// search engine or a social site, adverts and video sites included, and an unknown arrival; it holds every other
// channel the dashboard can name. A channel renamed or added there fails here, so it never quietly holds or spares
// a whole channel's visits.
func TestOnePageWaitReadsTheDashboardsChannels(t *testing.T) {
	names := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?:THEN|ELSE) '([^']+)'`).FindAllStringSubmatch(database.ChannelCaseExpr, -1) {
		names[m[1]] = true
	}
	spared := map[string]bool{"Organic Search": true, "Paid Search": true, "Organic Social": true, "Paid Social": true,
		"Organic Video": true, "Unknown": true}
	for name := range spared {
		if !names[name] {
			t.Errorf("%q is not a channel the dashboard names any more", name)
		}
	}
	if len(names) < 10 {
		t.Fatalf("read %d channel names from the dashboard's CASE: %v", len(names), names)
	}
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for name := range names {
		v := waiter("s1", "x", at).Visit
		v.Channel = name
		want := botfilter.NoSignOfLife
		if spared[name] {
			want = botfilter.None
		}
		if got := botfilter.CheckVisit(v); got != want {
			t.Errorf("a one-page wait arriving from %q: got %q, want %q", name, got, want)
		}
	}
}

// visitsSQL files the arrival under the dashboard's own CASE, over the joined event rows' columns, and reads the
// wait's second signal: a city on any event, and bit 32 (several languages) on a pageview or a report.
func TestVisitsSQLReadsTheArrival(t *testing.T) {
	expr := database.ChannelCaseExprCH("ev.referrer", "ev.utm_medium")
	if !regexp.MustCompile(`argMinIf\(` + regexp.QuoteMeta(expr) + `, ev\.timestamp, ev\.event_name = 'pageview'\)`).MatchString(visitsSQL) {
		t.Fatal("visitsSQL does not read the first page's channel with the dashboard's CASE")
	}
	for _, want := range []string{
		"toUInt8(countIf(ifNull(ev.city, '') != '') > 0)",
		"bitAnd(groupBitOr(ifNull(ev.human_signals, 0)), 32) != 0",
		"bitAnd(groupBitOr(ifNull(ev." + chevents.EngagementInputColumn + ", 0)), 32) != 0",
	} {
		if !strings.Contains(visitsSQL, want) {
			t.Errorf("visitsSQL does not read %s", want)
		}
	}
}
