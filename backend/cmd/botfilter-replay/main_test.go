package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

// visits.sql is run by hand with clickhouse-client, so it cannot compose the dashboard's channel CASE the way the
// settle loop does: it carries a copy, and this keeps the copy word for word what the settle loop reads, or the
// replay would judge arrivals differently from production.
func TestVisitsSQLChannelIsTheDashboards(t *testing.T) {
	b, err := os.ReadFile("visits.sql")
	if err != nil {
		t.Fatal(err)
	}
	want := "argMinIf( " + squash(database.ChannelCaseExprCH("ev.referrer", "ev.utm_medium")) +
		", ev.timestamp, ev.event_name = 'pageview') AS channel"
	if !strings.Contains(squash(string(b)), want) {
		t.Fatal("visits.sql's channel is not database.ChannelCaseExprCH(\"ev.referrer\", \"ev.utm_medium\"): copy it again")
	}
}

func TestReadCarriesTheWaitsFacts(t *testing.T) {
	head := "site\tsid\theld\tfirst_ts\tpvs\tother_ev\teng_s\tmax_scroll\tcc\tbr\tos\tdev\tscr_res\tlang\ttz\tdc\tinput_seen\tinput_reported"
	row := "s1\ta\t0\t2026-12-02 10:00:00.000000\t1\t0\t4\t0\tUS\tChrome\tWindows\tdesktop\t1920x947\ten-US\tAmerica/New_York\tfalse\t0\t1"

	rows, err := read(strings.NewReader(head + "\thas_city\tseveral_languages\tchannel\n" + row + "\t0\t0\tDirect\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].visit.Channel != "Direct" || !rows[0].visit.InputReported || rows[0].visit.InputSeen ||
		rows[0].visit.SeveralLanguages || rows[0].hasCity {
		t.Fatalf("got %+v", rows)
	}
	// * An export made before the columns existed: the arrival is unknown, never "direct", and the visit counts
	// * as having a city and several languages, so the one-page wait never fires on it.
	rows, err = read(strings.NewReader(head + "\n" + row + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].visit.Channel != "" || !rows[0].visit.SeveralLanguages || !rows[0].hasCity {
		t.Fatalf("got %+v", rows)
	}
}

// "No city" counts only on a site that keeps cities; a site the sites file names no setting for is taken to keep
// them.
func TestMarkNoCity(t *testing.T) {
	rows := []row{{site: "full"}, {site: "country"}, {site: "unlisted"}, {site: "full", hasCity: true}}
	markNoCity(rows, map[string]string{"full": "full", "country": "country"})
	got := []bool{rows[0].visit.NoCity, rows[1].visit.NoCity, rows[2].visit.NoCity, rows[3].visit.NoCity}
	if !got[0] || got[1] || !got[2] || got[3] {
		t.Fatalf("got %v, want [true false true false]", got)
	}
}

// -verdicts writes one line per visit with the rule it gets, so two builds diff visit by visit; a counted visit's
// rule is empty.
func TestWriteVerdicts(t *testing.T) {
	start := time.Date(2026, 12, 3, 18, 36, 31, 0, time.UTC)
	rows := []row{
		{site: "s1", sid: "a", heldVerdict: "v1", visit: botfilter.Visit{Start: start}},
		{site: "s2", sid: "b", visit: botfilter.Visit{Start: start.Add(time.Minute)}},
	}
	path := filepath.Join(t.TempDir(), "verdicts.tsv")
	if err := writeVerdicts(path, rows, []botfilter.Rule{botfilter.NoSignOfLife, botfilter.None}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "site\tsid\tfirst_ts\theld_verdict\trule\n" +
		"s1\ta\t2026-12-03 18:36:31\tv1\tno_sign_of_life\n" +
		"s2\tb\t2026-12-03 18:37:31\t\t\n"
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
