package database

import (
	"fmt"
	"testing"
)

// TestFunnelScanLookaheadDurationMatchesTheSQL: the duration the page-rule rewrite's rollup dirty marks
// widen by (aggregator.MarkRollupsDirtyForChangedRows) is the interval the funnel statements read
// with, on both engines. A lookahead widened in SQL alone would leave the days before a rewritten
// row's reach clean.
func TestFunnelScanLookaheadDurationMatchesTheSQL(t *testing.T) {
	hours := int(FunnelScanLookahead.Hours())
	if FunnelScanLookahead%3600e9 != 0 || funnelScanLookahead != fmt.Sprintf("'%d hours'", hours) || funnelScanLookaheadCH != fmt.Sprintf("%d HOUR", hours) {
		t.Fatalf("FunnelScanLookahead %s, Postgres %s, ClickHouse %s: they must name the same interval",
			FunnelScanLookahead, funnelScanLookahead, funnelScanLookaheadCH)
	}
}
