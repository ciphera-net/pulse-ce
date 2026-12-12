package reprocess_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/eventstore/eventstoretest"
	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/reprocess"
)

// chReadsOn routes the page_daily and Journeys reads to their ClickHouse arms, as production does under the cut.
type chReadsOn struct{}

func (chReadsOn) ModeFor(surface string) config.CHReadMode {
	if surface == database.CHPageDailySurface || surface == database.CHJourneysSurface {
		return config.CHReadOn
	}
	return config.CHReadOff
}
func (chReadsOn) Available() bool       { return true }
func (chReadsOn) ShadowSample() float64 { return 0 }

// installCHDayReads installs page_daily's and Journeys' ClickHouse day reads over pulse.events: the production
// statements (database.PageDailyDayCHSQL, database.JourneyDayCHSQL) on a connection of the test's own, without the
// CDC watermark wait the production arms add (the rows here are written straight into pulse.events).
func installCHDayReads(t *testing.T) {
	t.Helper()
	ch := clickhouse.OpenDB(&clickhouse.Options{
		Addr: []string{os.Getenv("TEST_CLICKHOUSE_ADDR")},
		Auth: clickhouse.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
	})
	t.Cleanup(func() { _ = ch.Close() })
	named := func(siteID string, dayStart, dayEnd time.Time) []any {
		return []any{clickhouse.Named("site_id", siteID), clickhouse.Named("day_start", dayStart.UTC()), clickhouse.Named("day_end", dayEnd.UTC())}
	}
	database.SetPageDailyCHArm(func(ctx context.Context, siteID string, dayStart, dayEnd, _ time.Time) ([]database.PageDailyRow, error) {
		rows, err := ch.QueryContext(ctx, database.PageDailyDayCHSQL(), named(siteID, dayStart, dayEnd)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []database.PageDailyRow
		for rows.Next() {
			var r database.PageDailyRow
			if err := rows.Scan(&r.Path, &r.Pageviews, &r.Visitors); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	})
	database.SetJourneyCHArm(func(ctx context.Context, siteID string, dayStart, dayEnd time.Time, fn func(database.JourneyEventRow) error) error {
		rows, err := ch.QueryContext(ctx, database.JourneyDayCHSQL(chevents.Current()), named(siteID, dayStart, dayEnd)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r database.JourneyEventRow
			var deviceType string
			if err := rows.Scan(&r.SessionID, &r.Path, &r.Referrer, &r.Country, &deviceType, &r.Timestamp, &r.Duration); err != nil {
				return err
			}
			if deviceType != "" {
				r.DeviceType = &deviceType
			}
			if err := fn(r); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	database.SetCHReadModeResolver(chReadsOn{})
	t.Cleanup(func() {
		database.SetPageDailyCHArm(nil)
		database.SetJourneyCHArm(nil)
		database.SetCHReadModeResolver(nil)
	})
}

// seedSessionRow inserts one pageview of session into pulse.events, as the ingest lane would.
func seedSessionRow(t *testing.T, siteID, session, path string, ts time.Time) {
	t.Helper()
	b, err := eventstoretest.Admin(t).PrepareBatch(context.Background(),
		`INSERT INTO pulse.events (id, site_id, session_id, event_name, path, excluded, device_type, timestamp, _version, _deleted)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Append(uuid.New(), uuid.MustParse(siteID), session, "pageview", path, false, "desktop", ts, uint64(1_500_000_000_000), uint8(0)); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(); err != nil {
		t.Fatal(err)
	}
}

// lockWatch records, at each write of a derived store, whether the site's events lock was held by somebody else then:
// a second holder that cannot get it within a moment means it was.
type lockWatch struct {
	db     *database.Client
	siteID string
	mu     sync.Mutex
	held   []bool
}

func (l *lockWatch) look(ctx context.Context) {
	err := l.db.WithSiteEventsLock(context.WithoutCancel(ctx), l.siteID, 100*time.Millisecond, func(context.Context) error { return nil })
	l.mu.Lock()
	l.held = append(l.held, errors.Is(err, database.ErrSiteEventsBusy))
	l.mu.Unlock()
}

func (l *lockWatch) seen() []bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]bool(nil), l.held...)
}

// watchedPageDaily is the in-memory page_daily writer, looking at the site's events lock at each day it writes.
type watchedPageDaily struct {
	*dbtesting.MemPageDaily
	lock *lockWatch
}

func (w watchedPageDaily) WriteDay(ctx context.Context, siteID string, day time.Time, version uint64, rows []database.PageDailyRow) (database.PageDailyCHWrite, error) {
	w.lock.look(ctx)
	return w.MemPageDaily.WriteDay(ctx, siteID, day, version, rows)
}

// watchedJourneys is the in-memory Journeys writer, looking at the site's events lock at each day it writes.
type watchedJourneys struct {
	*memJourneys
	lock   *lockWatch
	mu     sync.Mutex
	writes []string
}

func (w *watchedJourneys) WriteDay(ctx context.Context, siteID string, day time.Time, flows []database.SessionFlowRecord, transitions map[database.TransitionKey]int) error {
	w.lock.look(ctx)
	w.mu.Lock()
	w.writes = append(w.writes, day.Format("2006-01-02"))
	w.mu.Unlock()
	return w.memJourneys.WriteDay(ctx, siteID, day, flows, transitions)
}

// TestTriggerOnClickHouseRebuildsThePastDaysItChanged (R90, 10-12-2026): once ClickHouse is the system of record, a
// page-rule edit rewrote pulse.events and left page_daily (the Pages trend, the decay watcher) and Journeys of every
// past day on the old paths, since neither writer revisits a closed day. It now rebuilds both for the site-local days
// the rewritten rows reach, and only those: page_daily under the site's events lock (a reset deletes the site's
// page_daily under it), Journeys under their own lock and outside the events lock (a reset takes the two the other way
// round). A second run, which changes nothing, rebuilds nothing.
//
// A Brussels site: the rewritten session on day X (5 days ago), an unchanged one on day Y (3 days ago), the Journeys
// of both completed with the old paths.
//
// MUTATION CHECK: drop rebuildChangedDays and page_daily and Journeys of X keep the old path; rebuild page_daily outside
// the lock and the lock check goes red; take the Journeys writes under the events lock and its check goes red; rebuild
// every day of the window and Y is written.
func TestTriggerOnClickHouseRebuildsThePastDaysItChanged(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	eventstoretest.Install(t)
	installCHDayReads(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	eventstoretest.CleanupSite(t, site.ID)
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})

	watch := &lockWatch{db: c, siteID: site.ID}
	pd := dbtesting.UseMemPageDaily(t)
	database.SetPageDailyCHWriter(watchedPageDaily{MemPageDaily: pd, lock: watch})
	pageLocks := func() []bool { return watch.seen() }
	jw := &watchedJourneys{memJourneys: installMemJourneys(t), lock: &lockWatch{db: c, siteID: site.ID}}
	installWatchedJourneys(t, jw)

	localNow := time.Now().In(loc)
	today := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	dayX, dayY := today.AddDate(0, 0, -5), today.AddDate(0, 0, -3)
	s1, s2 := uuid.NewString(), uuid.NewString()
	seedSessionRow(t, site.ID, s1, "/landing", dayX.Add(10*time.Hour))
	seedSessionRow(t, site.ID, s1, "/blog/post-1", dayX.Add(10*time.Hour+time.Minute))
	seedSessionRow(t, site.ID, s2, "/pricing", dayY.Add(12*time.Hour))
	seedJourneyDay(t, c, jw.memJourneys, site.ID, dayX, s1, []string{"/landing", "/blog/post-1"})
	seedJourneyDay(t, c, jw.memJourneys, site.ID, dayY, s2, []string{"/pricing"})
	jw.writes = nil

	now := time.Now().UTC()
	rules := []pagerules.Rule{{Type: "group", Pattern: "/blog/*", Label: "/blog/:slug"}}
	if ran, err := reprocess.Trigger(ctx, c, site.ID, rules, nil, false, 6, &now); err != nil || !ran {
		t.Fatalf("Trigger = %v, %v; want true, nil", ran, err)
	}

	x, y := dayX.Format("2006-01-02"), dayY.Format("2006-01-02")
	written := map[string]int{}
	for _, w := range pd.Writes {
		written[w.Date]++
	}
	if written[x] != 1 || written[y] != 0 || len(written) != 1 {
		t.Errorf("page_daily days written: %v; want %s once and nothing else", written, x)
	}
	got := pd.Day(site.ID, x)
	if _, old := got["/blog/post-1"]; old || got["/blog/:slug"].Pageviews != 1 || got["/landing"].Pageviews != 1 {
		t.Errorf("page_daily of %s: %v; want /landing and /blog/:slug, no /blog/post-1", x, got)
	}
	for i, held := range pageLocks() {
		if !held {
			t.Errorf("page_daily write %d ran without the site's events lock", i)
		}
	}
	if fmt.Sprint(jw.writes) != "["+x+"]" {
		t.Errorf("Journeys days written: %v; want [%s]", jw.writes, x)
	}
	if tr := transitionsFor(t, jw.memJourneys, site.ID, dayX); tr["/landing -> /blog/:slug"] != 1 || tr["/landing -> /blog/post-1"] != 0 {
		t.Errorf("Journeys of %s: %v; want the regrouped transition alone", x, tr)
	}
	for i, held := range jw.lock.seen() {
		if held {
			t.Errorf("Journeys write %d ran under the site's events lock (a reset takes the two the other way round)", i)
		}
	}

	pd.Writes, jw.writes = nil, nil
	if ran, err := reprocess.Trigger(ctx, c, site.ID, rules, nil, false, 6, &now); err != nil || !ran {
		t.Fatalf("second Trigger = %v, %v; want true, nil", ran, err)
	}
	if len(pd.Writes) != 0 || len(jw.writes) != 0 {
		t.Errorf("a rewrite that changed nothing rebuilt page_daily %v and Journeys %v", pd.Writes, jw.writes)
	}
}

// installWatchedJourneys installs w as the process's Journeys writer for the test.
func installWatchedJourneys(t *testing.T, w *watchedJourneys) {
	t.Helper()
	chjourneys.SetWriter(w)
	t.Cleanup(func() { chjourneys.SetWriter(nil) })
}
