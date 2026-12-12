package daystatebuilder

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// A chunk ClickHouse refuses for memory is built in halves, down to single days (fit.go). Pure: the build is a stub.

func fitChunk(days int) daystate.BuildChunkInput {
	first := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in := daystate.BuildChunkInput{SiteID: "00000000-0000-0000-0000-0000000f1700", TZ: "UTC", Loc: time.UTC, Tier: daystate.Settled}
	for i := 0; i < days; i++ {
		in.Days = append(in.Days, first.AddDate(0, 0, i))
	}
	return in
}

// fitsUpTo is a build that ClickHouse refuses for memory above max days, as code 241 arrives through the driver.
func fitsUpTo(max int, attempts *[]int) buildFunc {
	return func(_ context.Context, in daystate.BuildChunkInput) (daystate.BuildChunkResult, error) {
		*attempts = append(*attempts, len(in.Days))
		if len(in.Days) > max {
			return daystate.BuildChunkResult{}, fmt.Errorf("daystate: build: %w",
				&clickhouse.Exception{Code: 241, Name: "DB::Exception", Message: "(total) memory limit exceeded: would use 1.05 GiB"})
		}
		res := daystate.BuildChunkResult{Generation: uint64(len(*attempts))}
		for _, d := range in.Days {
			res.Days = append(res.Days, daystate.DayResult{Day: d})
		}
		return res, nil
	}
}

func collect(parts *[][]time.Time) func(daystate.BuildChunkInput, daystate.BuildChunkResult, time.Time, time.Duration) {
	return func(part daystate.BuildChunkInput, _ daystate.BuildChunkResult, _ time.Time, _ time.Duration) {
		*parts = append(*parts, part.Days)
	}
}

// TestBuildFittingHalvesDownToWhatFits: a 9-day chunk on a server that holds 2 days at a time is built as 2+2+2+1+2
// days, every day exactly once and in order, and the attempts show each refused piece split in two.
//
// MUTATION CHECKS: never split (the call fails at once); split without the memory test (the non-memory case below
// splits); drop the one-day stop (the single-day case below never returns).
func TestBuildFittingHalvesDownToWhatFits(t *testing.T) {
	var attempts []int
	var parts [][]time.Time
	if err := buildFitting(context.Background(), fitChunk(9), fitsUpTo(2, &attempts), collect(&parts)); err != nil {
		t.Fatalf("buildFitting: %v", err)
	}
	var sizes []int
	var all []time.Time
	for _, p := range parts {
		sizes = append(sizes, len(p))
		all = append(all, p...)
	}
	if got, want := fmt.Sprint(sizes), "[2 2 2 1 2]"; got != want {
		t.Errorf("built parts = %s days, want %s", got, want)
	}
	if got, want := fmt.Sprint(attempts), "[9 4 2 2 5 2 3 1 2]"; got != want {
		t.Errorf("attempts = %s, want %s", got, want)
	}
	for i, d := range all {
		if want := fitChunk(9).Days[i]; !d.Equal(want) {
			t.Fatalf("day %d built = %s, want %s (every day once, in order)", i, d.Format("2006-01-02"), want.Format("2006-01-02"))
		}
	}
	if len(all) != 9 {
		t.Fatalf("built %d days, want 9", len(all))
	}
}

// TestBuildFittingWholeChunkWhenItFits: a chunk that fits is built once, whole.
func TestBuildFittingWholeChunkWhenItFits(t *testing.T) {
	var attempts []int
	var parts [][]time.Time
	if err := buildFitting(context.Background(), fitChunk(30), fitsUpTo(400, &attempts), collect(&parts)); err != nil {
		t.Fatalf("buildFitting: %v", err)
	}
	if len(attempts) != 1 || len(parts) != 1 || len(parts[0]) != 30 {
		t.Fatalf("attempts %v, parts %d, want one whole build of 30 days", attempts, len(parts))
	}
}

// TestBuildFittingDoesNotSplitOtherErrors: any other failure ends the sweep as before, unsplit.
func TestBuildFittingDoesNotSplitOtherErrors(t *testing.T) {
	boom := errors.New("daystate: build: dial tcp: connection refused")
	calls := 0
	err := buildFitting(context.Background(), fitChunk(8), func(context.Context, daystate.BuildChunkInput) (daystate.BuildChunkResult, error) {
		calls++
		return daystate.BuildChunkResult{}, boom
	}, collect(new([][]time.Time)))
	if !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("err %v after %d calls, want the build's own error after 1", err, calls)
	}
}

// TestBuildFittingSingleDayThatDoesNotFitFails: one day that does not fit is the build's error, once.
func TestBuildFittingSingleDayThatDoesNotFitFails(t *testing.T) {
	var attempts []int
	err := buildFitting(context.Background(), fitChunk(1), fitsUpTo(0, &attempts), collect(new([][]time.Time)))
	if !isMemoryLimit(err) || len(attempts) != 1 {
		t.Fatalf("err %v after attempts %v, want the memory error after one attempt", err, attempts)
	}
}

// TestBuildFittingStopsAtTheFirstPartThatFails: the first half's failure ends the call; its second half is not built.
func TestBuildFittingStopsAtTheFirstPartThatFails(t *testing.T) {
	var attempts []int
	err := buildFitting(context.Background(), fitChunk(4), fitsUpTo(0, &attempts), collect(new([][]time.Time)))
	if !isMemoryLimit(err) {
		t.Fatalf("err %v, want the memory error", err)
	}
	if got, want := fmt.Sprint(attempts), "[4 2 1]"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
}

// TestIsMemoryLimit: the typed exception (wrapped), and both text shapes a driver path without it carries.
func TestIsMemoryLimit(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("x: %w", &clickhouse.Exception{Code: 241}), true},
		{errors.New("code: 241, message: Memory limit (for query) exceeded: would use 1.40 GiB: MEMORY_LIMIT_EXCEEDED"), true},
		{errors.New("code: 241, message: (total) memory limit exceeded: would use 1.62 GiB"), true},
		{fmt.Errorf("x: %w", &clickhouse.Exception{Code: 159}), false},
		{errors.New("code: 159, message: Timeout exceeded: elapsed 60.1 seconds"), false},
		{nil, false},
	} {
		if got := isMemoryLimit(tc.err); got != tc.want {
			t.Errorf("isMemoryLimit(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
