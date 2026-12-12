package daystatebuilder

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// ─── A chunk that does not fit the server's memory is built in halves ─────────────────────────────
//
// PlanChunks sizes a chunk by its row estimate against a budget measured on large servers. A small server has less
// room: measured 12-12-2026 on a 1-CPU, 2 GB Community Edition server, a year of a site with 1,000 pageviews a day
// was planned as one chunk of about 359 days, and ClickHouse refused it for memory (code 241) 62 times in ten
// minutes. The sweep then failed, the next sweep planned the same chunk, and it never succeeded: the site's long
// ranges stayed "being prepared" for good while the retries took about a quarter of the CPU. Now a chunk of more than
// one day that ClickHouse refuses for memory is built as its two halves instead, each by the same rule, down to single
// days, so the builder settles on pieces the server can hold. A single day that does not fit fails as before.

// clickHouseMemoryLimit is ClickHouse's MEMORY_LIMIT_EXCEEDED, for a query's own cap and for the server's total alike.
const clickHouseMemoryLimit = 241

// isMemoryLimit reports whether err is ClickHouse refusing a statement for memory: its exception code, or, where a
// driver path has lost the typed exception, its text (the per-query "MEMORY_LIMIT_EXCEEDED" or the server-wide
// "(total) memory limit exceeded", as internal/database's read classifier matches it).
func isMemoryLimit(err error) bool {
	if err == nil {
		return false
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) && ex.Code == clickHouseMemoryLimit {
		return true
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "MEMORY_LIMIT_EXCEEDED") ||
		(strings.Contains(lower, "memory limit") && strings.Contains(lower, "exceeded"))
}

// buildFunc builds one chunk (the loop passes its own buildChunk, which takes the site's events lock).
type buildFunc func(context.Context, daystate.BuildChunkInput) (daystate.BuildChunkResult, error)

// buildFitting builds chunk with build and calls built for it, or, when ClickHouse refuses a chunk of more than one day
// for memory, builds its first half and then its second half the same way. Every attempt's time goes to BuildSeconds,
// as a whole chunk's did. It stops at the first error it does not split, so a part already built stays built and the
// rest is planned again by the next sweep, as a failed chunk always was.
func buildFitting(ctx context.Context, chunk daystate.BuildChunkInput, build buildFunc,
	built func(part daystate.BuildChunkInput, res daystate.BuildChunkResult, start time.Time, elapsed time.Duration)) error {
	start := time.Now()
	res, err := build(ctx, chunk)
	elapsed := time.Since(start)
	BuildSeconds.WithLabelValues(chunk.Tier.String()).Observe(elapsed.Seconds())
	if err == nil {
		built(chunk, res, start, elapsed)
		return nil
	}
	if len(chunk.Days) < 2 || ctx.Err() != nil || !isMemoryLimit(err) {
		return err
	}
	mid := len(chunk.Days) / 2
	first, second := chunk, chunk
	first.Days = append([]time.Time(nil), chunk.Days[:mid]...)
	second.Days = append([]time.Time(nil), chunk.Days[mid:]...)
	slog.Warn("daystate: a chunk did not fit the server's memory; building it in two halves",
		"site_id", chunk.SiteID, "tier", chunk.Tier.String(), "days", len(chunk.Days),
		"first", first.Days[0].Format("2006-01-02"), "last", second.Days[len(second.Days)-1].Format("2006-01-02"))
	if err := buildFitting(ctx, first, build, built); err != nil {
		return err
	}
	return buildFitting(ctx, second, build, built)
}
