package database_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestPageHoursClickHouseSQLCountsTheTablesPageviews pins the hours statement to the table's
// pageview population (event_name = 'pageview' over ch_src, is_pv's definition), the site-local
// hour of day through the zone parameter, and the caller's paths.
func TestPageHoursClickHouseSQLCountsTheTablesPageviews(t *testing.T) {
	q := database.PageHoursClickHouseSQL
	for _, need := range []string{
		"FROM ch_src",
		"event_name = 'pageview'",
		"toHour(toTimeZone(timestamp, {tz:String}))",
		"path IN {paths:Array(String)}",
		"GROUP BY path, hour",
	} {
		if !strings.Contains(q, need) {
			t.Errorf("PageHoursClickHouseSQL lacks %q:\n%s", need, q)
		}
	}
}

// TestPageScrollClickHouseSQLPartitionsByTheRawColumn: each `by` partitions its visit windows by
// the session AND the dimension's raw filter column (never a coalesce fallback), keeps the
// dashboard's own gap rule and NULL-scroll exclusion, leaves NULL and empty values out of the rows,
// and orders and limits them as the contract says. An unknown `by` is an error, not a default.
func TestPageScrollClickHouseSQLPartitionsByTheRawColumn(t *testing.T) {
	for by, col := range map[string]string{"device": "device_type", "referrer": "referrer", "country": "country"} {
		q, err := database.PageScrollClickHouseSQL(by)
		if err != nil {
			t.Fatalf("%s: %v", by, err)
		}
		for _, need := range []string{
			"CAST(" + col + " AS Nullable(String)) AS dim",
			"FROM ch_src WHERE scroll_depth IS NOT NULL",
			"PARTITION BY session_id ORDER BY timestamp, toString(id)",
			"PARTITION BY session_id, dim ORDER BY timestamp, toString(id)",
			"> 1800",
			"WHERE vdim IS NOT NULL AND vdim != ''",
			"ORDER BY total_sessions DESC, value",
			"ORDER BY is_all DESC, total_sessions DESC, value",
			"LIMIT {scroll_limit:UInt32}",
			"max_depth >= 100",
		} {
			if !strings.Contains(q, need) {
				t.Errorf("by=%s: statement lacks %q:\n%s", by, need, q)
			}
		}
		if strings.Contains(q, "coalesce("+col) {
			t.Errorf("by=%s: the partition column must be the raw filter column, not a coalesce fallback", by)
		}
	}
	if _, err := database.PageScrollClickHouseSQL("browser"); err == nil {
		t.Error("PageScrollClickHouseSQL(browser) = nil error, want an unknown-dimension error")
	}
	if database.PageScrollDimensions[0] != "device" {
		t.Errorf("the default by is %q, want device", database.PageScrollDimensions[0])
	}
}

// TestAttachPageHoursAssemblesTwentyFourHours: every row gets 24 entries summing to its points, a
// row without points gets 24 zeros, a point for a path not in the table is ignored, and an hour
// out of range fails without touching any row.
func TestAttachPageHoursAssemblesTwentyFourHours(t *testing.T) {
	rows := []*database.PageTableRow{{Path: "/a", Pageviews: 6}, {Path: "/b", Pageviews: 0}}
	points := []database.PageHourPoint{
		{Path: "/a", Hour: 0, Pageviews: 1},
		{Path: "/a", Hour: 2, Pageviews: 2},
		{Path: "/a", Hour: 23, Pageviews: 3},
		{Path: "/elsewhere", Hour: 5, Pageviews: 9},
	}
	if err := database.AttachPageHours(rows, points); err != nil {
		t.Fatal(err)
	}
	if len(rows[0].Hours) != 24 || rows[0].Hours[0] != 1 || rows[0].Hours[2] != 2 || rows[0].Hours[23] != 3 {
		t.Errorf("/a hours = %v", rows[0].Hours)
	}
	var sum int64
	for _, v := range rows[0].Hours {
		sum += v
	}
	if sum != rows[0].Pageviews {
		t.Errorf("/a hours sum to %d, want %d", sum, rows[0].Pageviews)
	}
	if len(rows[1].Hours) != 24 {
		t.Errorf("/b hours = %v, want 24 zeros", rows[1].Hours)
	}

	fresh := []*database.PageTableRow{{Path: "/a"}}
	if err := database.AttachPageHours(fresh, []database.PageHourPoint{{Path: "/a", Hour: 24, Pageviews: 1}}); err == nil {
		t.Fatal("hour 24 accepted")
	}
	if fresh[0].Hours != nil {
		t.Errorf("a failed attach changed a row: %v", fresh[0].Hours)
	}
}

// TestPageTableRowOmitsHoursUnlessAttached: the JSON carries no hours key unless they were attached.
func TestPageTableRowOmitsHoursUnlessAttached(t *testing.T) {
	b, err := json.Marshal(&database.PageTableRow{Path: "/"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"hours"`) {
		t.Errorf("row without hours marshals %s", b)
	}
	row := &database.PageTableRow{Path: "/"}
	if err := database.AttachPageHours([]*database.PageTableRow{row}, nil); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(row)
	if !strings.Contains(string(b), `"hours":[0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0]`) {
		t.Errorf("row with hours marshals %s", b)
	}
}

// TestIsOneLocalDay: the ranges the API resolves for Today, Yesterday and one chosen day are one
// site-local day, whatever location the instants carry; two days, or one site-local day that is
// two UTC days, are judged in the site's zone.
func TestIsOneLocalDay(t *testing.T) {
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 10, 25, 0, 0, 0, 0, brussels) // 25 hours long (fall-back)
	endOfDay := day.AddDate(0, 0, 1).Add(-time.Microsecond)
	cases := []struct {
		name       string
		start, end time.Time
		want       bool
	}{
		{"a whole day", day, endOfDay, true},
		{"today up to now", day, day.Add(13 * time.Hour), true},
		{"the same day given in UTC", day.UTC(), endOfDay.UTC(), true},
		{"two days", day, endOfDay.AddDate(0, 0, 1), false},
		{"the next midnight is the next day", day, day.AddDate(0, 0, 1), false},
	}
	for _, tc := range cases {
		if got := database.IsOneLocalDay(tc.start, tc.end, brussels); got != tc.want {
			t.Errorf("%s: IsOneLocalDay = %v, want %v", tc.name, got, tc.want)
		}
	}
	// 21:30 to 22:30 UTC is one UTC day and two Brussels days (23:30, then 00:30 the next day).
	lateUTC := time.Date(2026, 7, 1, 21, 30, 0, 0, time.UTC) // 23:30 Brussels
	if database.IsOneLocalDay(lateUTC, lateUTC.Add(time.Hour), brussels) {
		t.Error("23:30 to 00:30 Brussels judged one day")
	}
	if !database.IsOneLocalDay(lateUTC, lateUTC.Add(time.Hour), time.UTC) {
		t.Error("21:30 to 22:30 UTC judged two days in UTC")
	}
}
