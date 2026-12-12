package dbtesting

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// MemFunnelDaily is an in-memory funnel_daily store for tests that drive the funnels rollup writer
// or the saved-funnel readers without a ClickHouse server. funnel_daily is a ClickHouse table only
// (pulse.funnel_daily) since the Postgres table was retired, so these tests read what the writer
// WROTE here instead of a Postgres table. It implements database.FunnelDailyCHWriter with the real
// writer's day semantics — WriteFunnelDailyDay makes the day's live rows of the funnels it names
// equal what it is given and reports database.FunnelDailyCHDiff's changed steps and tombstones, so
// "an unchanged rewrite writes nothing" and "a shrunk funnel's extra steps are pruned" are
// observable here too — and serves the readers' stored-day read (database.FunnelRollupCHArm).
//
// The real writer and read (internal/analytics/chwriter, chdash) are proven against ClickHouse
// 25.8.33.6 as the production identities by the chdash-equivalence suite
// (chread_funnel_daily_test.go); this store stands in for them only where ClickHouse itself is not
// the subject.
type MemFunnelDaily struct {
	mu sync.Mutex
	// days maps site -> site-local date (YYYY-MM-DD) -> funnel -> step_no -> step. A funnel with no
	// live step on a day is absent, as one whose every step was tombstoned reads on ClickHouse.
	days map[string]map[string]map[string]map[int]database.FunnelDailyCHStep
	// Writes records every WriteFunnelDailyDay, in order.
	Writes []MemFunnelDailyWrite
}

// MemFunnelDailyWrite is one WriteFunnelDailyDay: the (site, site-local date) it wrote, its read
// start, and what it changed.
type MemFunnelDailyWrite struct {
	SiteID, Date string
	ReadStart    time.Time
	database.FunnelDailyCHWrite
}

var _ database.FunnelDailyCHWriter = (*MemFunnelDaily)(nil)

// UseMemFunnelDaily installs a fresh MemFunnelDaily as the funnel_daily writer and as the readers'
// stored-day arm, and a read router that sends CH_READ_FUNNEL_ROLLUP (and nothing else) to it —
// production's only valid setting with a writer installed (cmd/server refuses the surface anything
// but on). Everything is uninstalled when the test ends. A test that needs its own router for other
// surfaces installs it after this call and must route CHFunnelRollupSurface on itself.
func UseMemFunnelDaily(t *testing.T) *MemFunnelDaily {
	t.Helper()
	m := &MemFunnelDaily{days: map[string]map[string]map[string]map[int]database.FunnelDailyCHStep{}}
	database.SetFunnelDailyCHWriter(m)
	database.SetFunnelRollupCHArm(m.Rows)
	database.SetCHReadModeResolver(memFunnelRollupResolver{})
	t.Cleanup(func() {
		database.SetFunnelDailyCHWriter(nil)
		database.SetFunnelRollupCHArm(nil)
		database.SetCHReadModeResolver(nil)
	})
	return m
}

// memFunnelRollupResolver routes CHFunnelRollupSurface on (and available) and every other surface
// off — their Postgres leaves, exactly as with no router installed.
type memFunnelRollupResolver struct{}

func (memFunnelRollupResolver) ModeFor(surface string) config.CHReadMode {
	if surface == database.CHFunnelRollupSurface {
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (memFunnelRollupResolver) Available() bool       { return true }
func (memFunnelRollupResolver) ShadowSample() float64 { return 0 }

// funnelDailyMemDate is the calendar date of day in day's own location — the date the rollup writer
// means by the site-local midnight it hands the store.
func funnelDailyMemDate(day time.Time) string {
	y, mo, d := day.Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
}

// WriteFunnelDailyDay implements database.FunnelDailyCHWriter.
func (m *MemFunnelDaily) WriteFunnelDailyDay(_ context.Context, siteID string, day, readStart time.Time, funnels []database.FunnelDailyCHFunnelDay) (database.FunnelDailyCHWrite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	date := funnelDailyMemDate(day)
	var current []database.FunnelDailyCHStep
	for _, steps := range m.days[siteID][date] {
		for _, s := range steps {
			current = append(current, s)
		}
	}
	upserts, tombstones := database.FunnelDailyCHDiff(current, funnels)
	if m.days[siteID] == nil {
		m.days[siteID] = map[string]map[string]map[int]database.FunnelDailyCHStep{}
	}
	if m.days[siteID][date] == nil {
		m.days[siteID][date] = map[string]map[int]database.FunnelDailyCHStep{}
	}
	d := m.days[siteID][date]
	for _, s := range upserts {
		if d[s.FunnelID] == nil {
			d[s.FunnelID] = map[int]database.FunnelDailyCHStep{}
		}
		d[s.FunnelID][s.StepNo] = copyFunnelDailyStep(s)
	}
	for _, k := range tombstones {
		delete(d[k.FunnelID], k.StepNo)
		if len(d[k.FunnelID]) == 0 {
			delete(d, k.FunnelID)
		}
	}
	if len(d) == 0 {
		delete(m.days[siteID], date)
	}
	res := database.FunnelDailyCHWrite{Upserted: len(upserts), Tombstoned: len(tombstones)}
	m.Writes = append(m.Writes, MemFunnelDailyWrite{SiteID: siteID, Date: date, ReadStart: readStart, FunnelDailyCHWrite: res})
	return res, nil
}

// DeleteFunnelDailySite implements database.FunnelDailyCHWriter.
func (m *MemFunnelDaily) DeleteFunnelDailySite(_ context.Context, siteID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, funnels := range m.days[siteID] {
		for _, steps := range funnels {
			n += int64(len(steps))
		}
	}
	delete(m.days, siteID)
	return n, nil
}

// DeleteFunnelDailyFunnel implements database.FunnelDailyCHWriter.
func (m *MemFunnelDaily) DeleteFunnelDailyFunnel(_ context.Context, siteID, funnelID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for date, funnels := range m.days[siteID] {
		delete(funnels, funnelID)
		if len(funnels) == 0 {
			delete(m.days[siteID], date)
		}
	}
	return nil
}

// FunnelDailyFunnels implements database.FunnelDailyCHWriter.
func (m *MemFunnelDaily) FunnelDailyFunnels(context.Context) ([]database.FunnelDailyCHRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[database.FunnelDailyCHRef]bool{}
	for site, days := range m.days {
		for _, funnels := range days {
			for f := range funnels {
				seen[database.FunnelDailyCHRef{SiteID: site, FunnelID: f}] = true
			}
		}
	}
	out := make([]database.FunnelDailyCHRef, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SiteID != out[j].SiteID {
			return out[i].SiteID < out[j].SiteID
		}
		return out[i].FunnelID < out[j].FunnelID
	})
	return out, nil
}

// Rows is the readers' stored-day read (database.FunnelRollupCHArm): one funnel's rows on the given
// site-local dates, with their samples or counts only.
func (m *MemFunnelDaily) Rows(_ context.Context, siteID, funnelID string, dates []string, samples bool) ([]database.FunnelDailyStoredRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []database.FunnelDailyStoredRow
	for _, date := range dates {
		for stepNo, s := range m.days[siteID][date][funnelID] {
			r := database.FunnelDailyStoredRow{Date: date, StepNo: stepNo, Reached: s.Reached}
			if samples {
				r.FromPrev = append([]float64{}, s.FromPrev...)
				r.FromEntry = append([]float64{}, s.FromEntry...)
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// Funnel returns a copy of one funnel's live steps on (siteID, date) by step_no; date is YYYY-MM-DD.
func (m *MemFunnelDaily) Funnel(siteID, funnelID, date string) map[int]database.FunnelDailyCHStep {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[int]database.FunnelDailyCHStep{}
	for n, s := range m.days[siteID][date][funnelID] {
		out[n] = copyFunnelDailyStep(s)
	}
	return out
}

// LastWrite returns the most recent WriteFunnelDailyDay of (siteID, date), and whether there was one.
func (m *MemFunnelDaily) LastWrite(siteID, date string) (MemFunnelDailyWrite, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.Writes) - 1; i >= 0; i-- {
		if w := m.Writes[i]; w.SiteID == siteID && w.Date == date {
			return w, true
		}
	}
	return MemFunnelDailyWrite{}, false
}

// Seed sets steps of (siteID, date) as if an earlier pass had written them, replacing each named
// (funnel, step).
func (m *MemFunnelDaily) Seed(siteID, date string, steps ...database.FunnelDailyCHStep) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.days[siteID] == nil {
		m.days[siteID] = map[string]map[string]map[int]database.FunnelDailyCHStep{}
	}
	if m.days[siteID][date] == nil {
		m.days[siteID][date] = map[string]map[int]database.FunnelDailyCHStep{}
	}
	for _, s := range steps {
		if m.days[siteID][date][s.FunnelID] == nil {
			m.days[siteID][date][s.FunnelID] = map[int]database.FunnelDailyCHStep{}
		}
		m.days[siteID][date][s.FunnelID][s.StepNo] = copyFunnelDailyStep(s)
	}
}

func copyFunnelDailyStep(s database.FunnelDailyCHStep) database.FunnelDailyCHStep {
	s.FromPrev = append([]float64{}, s.FromPrev...)
	s.FromEntry = append([]float64{}, s.FromEntry...)
	return s
}
