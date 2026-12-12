package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestInstallPageDailyClickHouseWiresTheReadAndTheWriter pins the command's ClickHouse wiring now
// that page_daily lives in ClickHouse only: with no CLICKHOUSE_ADDR nothing is installed, so the
// comparison refuses (database.ErrPageDailyStoredUnconfigured) and main refuses -apply; with the
// read-only identity the comparison's read is installed, with the write identity the writer is, and
// closing uninstalls both. Nothing is dialled (both clients connect lazily), so it needs no server.
//
// MUTATION CHECKS: skip SetPageDailyStoredCHArm → the second case still reads "unconfigured";
// skip SetPageDailyCHWriter → no writer is installed; drop the uninstall from Close → the last
// case finds both still installed.
func TestInstallPageDailyClickHouseWiresTheReadAndTheWriter(t *testing.T) {
	var db *database.Client // PageDailyStoredPageviews reads only the installed arm
	stored := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, err := db.PageDailyStoredPageviews(ctx, "00000000-0000-0000-0000-000000000000", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		return err
	}
	t.Cleanup(func() {
		database.SetPageDailyStoredCHArm(nil)
		database.SetPageDailyCHWriter(nil)
	})

	none, err := installPageDailyClickHouse(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	none.Close()
	if err := stored(); !errors.Is(err, database.ErrPageDailyStoredUnconfigured) {
		t.Fatalf("no CLICKHOUSE_ADDR: stored read = %v, want ErrPageDailyStoredUnconfigured", err)
	}
	if database.PageDailyCHWriterInstalled() {
		t.Fatal("no CLICKHOUSE_ADDR: a writer was installed")
	}

	env := map[string]string{
		"CLICKHOUSE_ADDR":            "127.0.0.1:1", // nothing listens: the read fails to connect, it is not "unconfigured"
		"CLICKHOUSE_USERNAME":        "pulse_dashboard",
		"CLICKHOUSE_WRITER_USERNAME": "pulse_backend_writer",
	}
	all, err := installPageDailyClickHouse(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if err := stored(); err == nil || errors.Is(err, database.ErrPageDailyStoredUnconfigured) {
		t.Fatalf("read-only identity set: stored read = %v, want a connection error from the installed ClickHouse read", err)
	}
	if !database.PageDailyCHWriterInstalled() {
		t.Fatal("write identity set: no page_daily writer installed (-apply would be refused)")
	}
	all.Close()
	if err := stored(); !errors.Is(err, database.ErrPageDailyStoredUnconfigured) {
		t.Fatalf("after close: stored read = %v, want ErrPageDailyStoredUnconfigured", err)
	}
	if database.PageDailyCHWriterInstalled() {
		t.Fatal("after close: the writer is still installed")
	}
}

// TestInstallPageDailyClickHouseRoutesTheLiveDayReadWhereTheServerDoes pins the live day read
// (database.ComputePageDailyDay, which -apply's per-day rewrite runs through
// aggregator.aggregatePageDaily): with CH_READ_PAGE_DAILY=on and the read-only identity set, the
// tool installs the server's ClickHouse arm and a router with the page_daily surface on, so the
// read goes to ClickHouse; in every case where the server's router would serve Postgres (flag off
// or shadow, CH_READS=off, no read identity) it reads Postgres. Nothing listens on the address, so
// "routed to ClickHouse" shows as database.ErrClickHouseUnavailable (the router refuses an on read
// while the client has never answered) and "read Postgres" as database.ErrNoTestDatabase (the test
// client's Postgres leaf). A value the server refuses at boot is refused here too.
//
// MUTATION CHECKS: skip SetPageDailyCHArm → "on" finds no arm installed; skip
// SetCHReadModeResolver → "on" reads Postgres; ignore CH_READS → "kill switch" reads ClickHouse;
// install for shadow as well → "shadow" reads ClickHouse; drop either uninstall from Close → the
// after-close read still goes to ClickHouse or the arm is still installed.
func TestInstallPageDailyClickHouseRoutesTheLiveDayReadWhereTheServerDoes(t *testing.T) {
	t.Cleanup(func() {
		database.SetCHReadModeResolver(nil)
		database.SetPageDailyCHArm(nil)
		database.SetPageDailyStoredCHArm(nil)
		database.SetPageDailyCHWriter(nil)
	})
	db := database.NewTestClient()
	dayRead := func() error {
		ctx, cancel := context.WithTimeout(analytics.WithSurface(context.Background(), database.CHPageDailySurface), 5*time.Second)
		defer cancel()
		day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		_, err := db.ComputePageDailyDay(ctx, "00000000-0000-0000-0000-000000000000", day, day.AddDate(0, 0, 1), day, nil)
		return err
	}
	base := map[string]string{
		"CLICKHOUSE_ADDR":     "127.0.0.1:1", // nothing listens: the client never becomes available
		"CLICKHOUSE_USERNAME": "pulse_dashboard",
	}
	with := func(extra map[string]string) func(string) string {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for k, v := range extra {
			env[k] = v
		}
		return func(k string) string { return env[k] }
	}

	for _, tc := range []struct {
		name       string
		env        func(string) string
		clickhouse bool
	}{
		{"on", with(map[string]string{"CH_READ_PAGE_DAILY": "on"}), true},
		{"on, CH_READS explicitly on", with(map[string]string{"CH_READ_PAGE_DAILY": "on", "CH_READS": "on"}), true},
		{"flag unset", with(nil), false},
		{"off", with(map[string]string{"CH_READ_PAGE_DAILY": "off"}), false},
		{"shadow serves Postgres, as on the server", with(map[string]string{"CH_READ_PAGE_DAILY": "shadow"}), false},
		{"kill switch", with(map[string]string{"CH_READ_PAGE_DAILY": "on", "CH_READS": "off"}), false},
		{"no read identity", with(map[string]string{"CH_READ_PAGE_DAILY": "on", "CLICKHOUSE_USERNAME": ""}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wired, err := installPageDailyClickHouse(tc.env)
			if err != nil {
				t.Fatal(err)
			}
			err = dayRead()
			if tc.clickhouse {
				if !database.PageDailyCHArmInstalled() {
					t.Error("the live day read routes to ClickHouse but no arm is installed")
				}
				if wired.liveRead == nil {
					t.Error("liveRead is nil, so the run would not wait for ClickHouse before its first day")
				}
				if !errors.Is(err, database.ErrClickHouseUnavailable) {
					t.Errorf("day read = %v, want it routed to ClickHouse (ErrClickHouseUnavailable: nothing listens)", err)
				}
			} else {
				if database.PageDailyCHArmInstalled() || wired.liveRead != nil {
					t.Error("a ClickHouse day read was installed where the server's router reads Postgres")
				}
				if !errors.Is(err, database.ErrNoTestDatabase) {
					t.Errorf("day read = %v, want the Postgres leaf (ErrNoTestDatabase)", err)
				}
			}
			wired.Close()
			if database.PageDailyCHArmInstalled() {
				t.Error("after Close: the live arm is still installed")
			}
			if err := dayRead(); !errors.Is(err, database.ErrNoTestDatabase) {
				t.Errorf("after Close: day read = %v, want the Postgres leaf (no router left behind)", err)
			}
		})
	}

	for _, bad := range []map[string]string{{"CH_READ_PAGE_DAILY": "true"}, {"CH_READS": "1"}} {
		if wired, err := installPageDailyClickHouse(with(bad)); err == nil {
			wired.Close()
			t.Errorf("%v: installed, want the refusal the server's boot gives", bad)
		}
	}
}

// fakeAvailability is a client whose availability flips after n checks.
type fakeAvailability struct {
	checks, after atomic.Int32
}

func (f *fakeAvailability) Available() bool { return f.checks.Add(1) > f.after.Load() }

// TestAwaitLiveReadWaitsForTheFirstProbeAndRefusesAnUnreachableClickHouse pins the gate before the
// first day: nothing to wait for on Postgres; a client that answers within the bound lets the run
// start; one that never answers fails the run up front, naming the flag and the address.
//
// MUTATION CHECKS: return nil without polling → the "never" case passes the gate; poll once → the
// "slow" case is refused.
func TestAwaitLiveReadWaitsForTheFirstProbeAndRefusesAnUnreachableClickHouse(t *testing.T) {
	if err := (&pageDailyClickHouse{}).awaitLiveRead(time.Millisecond); err != nil {
		t.Errorf("no live read: %v, want nil", err)
	}
	slow := &fakeAvailability{}
	slow.after.Store(3)
	if err := (&pageDailyClickHouse{liveRead: slow, addr: "ch:9000"}).awaitLiveRead(2 * time.Second); err != nil {
		t.Errorf("answers on the 4th check: %v, want nil", err)
	}
	never := &fakeAvailability{}
	never.after.Store(1 << 30)
	err := (&pageDailyClickHouse{liveRead: never, addr: "ch:9000"}).awaitLiveRead(150 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "CH_READ_PAGE_DAILY") || !strings.Contains(err.Error(), "ch:9000") {
		t.Errorf("never answers: %v, want a refusal naming CH_READ_PAGE_DAILY and the address", err)
	}
}
