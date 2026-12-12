package dbtesting

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// MemPageDaily is an in-memory page_daily store for tests that drive the legacy aggregator without
// a ClickHouse server. page_daily is a ClickHouse table only (pulse.page_daily) since the Postgres
// table was retired, so these tests read what the aggregator WROTE here instead of a Postgres
// table. It implements database.PageDailyCHWriter with the real writer's day semantics: WriteDay
// makes the day's live rows equal the given rows and reports database.PageDailyCHDiff's changed
// paths and tombstones, so "an unchanged rewrite writes nothing" is observable here too.
//
// The real writer (internal/analytics/chwriter) is proven against ClickHouse 25.8.33.6 as the
// production write identity by the chdash-equivalence suite (chread_page_daily_readers_test.go);
// this store stands in for it only where ClickHouse itself is not the subject.
type MemPageDaily struct {
	mu sync.Mutex
	// days maps site -> site-local date (YYYY-MM-DD) -> path -> row. A day with no live path is
	// absent, as a day whose every path was tombstoned reads on ClickHouse.
	days map[string]map[string]map[string]database.PageDailyRow
	// Writes records every WriteDay, in order.
	Writes []MemPageDailyWrite
}

// MemPageDailyWrite is one WriteDay: the (site, site-local date) it wrote and what it changed.
type MemPageDailyWrite struct {
	SiteID, Date string
	database.PageDailyCHWrite
}

var _ database.PageDailyCHWriter = (*MemPageDaily)(nil)

// UseMemPageDaily installs a fresh MemPageDaily as the page_daily writer and as the drift check's
// stored-side read (database.PageDailyStoredPageviews), and uninstalls both when the test ends.
func UseMemPageDaily(t *testing.T) *MemPageDaily {
	t.Helper()
	m := &MemPageDaily{days: map[string]map[string]map[string]database.PageDailyRow{}}
	database.SetPageDailyCHWriter(m)
	database.SetPageDailyStoredCHArm(m.StoredPageviews)
	t.Cleanup(func() {
		database.SetPageDailyCHWriter(nil)
		database.SetPageDailyStoredCHArm(nil)
	})
	return m
}

// civilDate is the calendar date of day in day's own location — the date the aggregator means by
// the site-local midnight it hands the writer.
func civilDate(day time.Time) string {
	y, mo, d := day.Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

// WriteDay implements database.PageDailyCHWriter.
func (m *MemPageDaily) WriteDay(_ context.Context, siteID string, day time.Time, _ uint64, rows []database.PageDailyRow) (database.PageDailyCHWrite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	date := civilDate(day)
	var current []database.PageDailyRow
	for _, r := range m.days[siteID][date] {
		current = append(current, r)
	}
	upserts, tombstones := database.PageDailyCHDiff(current, rows)
	if m.days[siteID] == nil {
		m.days[siteID] = map[string]map[string]database.PageDailyRow{}
	}
	next := make(map[string]database.PageDailyRow, len(rows))
	for _, r := range rows {
		next[r.Path] = r
	}
	if len(next) == 0 {
		delete(m.days[siteID], date)
	} else {
		m.days[siteID][date] = next
	}
	res := database.PageDailyCHWrite{Upserted: len(upserts), Tombstoned: len(tombstones)}
	m.Writes = append(m.Writes, MemPageDailyWrite{SiteID: siteID, Date: date, PageDailyCHWrite: res})
	return res, nil
}

// DeleteSite implements database.PageDailyCHWriter.
func (m *MemPageDaily) DeleteSite(_ context.Context, siteID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, day := range m.days[siteID] {
		n += int64(len(day))
	}
	delete(m.days, siteID)
	return n, nil
}

// Sites implements database.PageDailyCHWriter.
func (m *MemPageDaily) Sites(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.days))
	for s := range m.days {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// StoredPageviews is the drift check's stored side (database.PageDailyStoredCHArm): the day's
// pageviews summed over its paths, and whether it holds any row.
func (m *MemPageDaily) StoredPageviews(_ context.Context, siteID string, day time.Time) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, ok := m.days[siteID][civilDate(day)]
	if !ok {
		return 0, false, nil
	}
	var sum int64
	for _, r := range rows {
		sum += r.Pageviews
	}
	return sum, true, nil
}

// Day returns a copy of (siteID, date)'s live rows by path; date is YYYY-MM-DD.
func (m *MemPageDaily) Day(siteID, date string) map[string]database.PageDailyRow {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]database.PageDailyRow{}
	for p, r := range m.days[siteID][date] {
		out[p] = r
	}
	return out
}

// LastWrite returns the most recent WriteDay of (siteID, date), and whether there was one.
func (m *MemPageDaily) LastWrite(siteID, date string) (MemPageDailyWrite, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.Writes) - 1; i >= 0; i-- {
		if w := m.Writes[i]; w.SiteID == siteID && w.Date == date {
			return w, true
		}
	}
	return MemPageDailyWrite{}, false
}

// Days returns the dates siteID holds any live row on, oldest first.
func (m *MemPageDaily) Days(siteID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.days[siteID]))
	for d := range m.days[siteID] {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// Seed replaces (siteID, date)'s live rows with rows, as if an earlier pass had written them.
func (m *MemPageDaily) Seed(siteID, date string, rows ...database.PageDailyRow) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.days[siteID] == nil {
		m.days[siteID] = map[string]map[string]database.PageDailyRow{}
	}
	day := make(map[string]database.PageDailyRow, len(rows))
	for _, r := range rows {
		day[r.Path] = r
	}
	m.days[siteID][date] = day
}
