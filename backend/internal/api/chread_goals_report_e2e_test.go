package api

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestReportGoalsRankingIsServedByClickHouse: the growth report's goals ranking
// (reportGoalRankRows, 1,000 rows) reads ClickHouse under CH_READ_REPORTS since every build carries
// chGoalsBuiltLimit goal rows (PUL-17). The configured goal's only conversion is a ClickHouse-ONLY
// custom event, so the goal reaches the report's goals slide only when ClickHouse served the
// ranking — a Postgres read would leave it out. Mutation check: calling db.GetGoalCounts directly
// in buildReportPayload (the pre-PUL-17 shape) drops the row and fails this test.
func TestReportGoalsRankingIsServedByClickHouse(t *testing.T) {
	db, site, _ := trackGSetup(t, map[string]config.CHReadMode{CHReportsSurface: config.CHReadOn})
	ctx := context.Background()

	const eventName = "pul17-report-goal"
	if _, err := db.CreateGoal(ctx, site.ID, "PUL17 report goal", eventName); err != nil {
		t.Fatalf("CreateGoal: %v", err)
	}
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	e2eInsertCHOnlyNamedEvent(t, ctx, e2eCHRawConn(t, chAddr, writerUser, writerPass), site.ID, "pul17-report-goal-"+site.ID, eventName)

	loc := database.SiteLocation(site)
	now := time.Now().In(loc)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	spec := &reportSpec{Name: "goals", From: day, To: day, Sections: []string{"goals"}}

	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHReportsSurface, "clickhouse", "ok"))
	p, err := buildReportPayload(ctx, db, site, spec, time.Now())
	if err != nil {
		t.Fatalf("buildReportPayload: %v", err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHReportsSurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=reports,engine=clickhouse,result=ok} did not rise")
	}
	found := false
	for _, g := range p.Goals {
		if g.Name == "PUL17 report goal" && g.Conversions == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("report goals %+v lack the ClickHouse-only conversion — the ranking was not served by ClickHouse", p.Goals)
	}
}

// e2eInsertCHOnlyNamedEvent is e2eInsertCHOnlyEvent for a custom event: one row of eventName on
// path "/", present in ClickHouse only.
func e2eInsertCHOnlyNamedEvent(t *testing.T, ctx context.Context, ch *sql.DB, siteID, sessionID, eventName string) {
	t.Helper()
	insertSQL := `INSERT INTO pulse.events (` + e2eChEventCols + `, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := ch.ExecContext(ctx, insertSQL,
		uuid.New().String(), siteID, sessionID, sessionID, eventName,
		"/", nil,
		nil, nil, nil, "desktop", nil,
		nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		time.Now().UTC(), nil, nil, nil, nil,
		false, nil, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("e2eInsertCHOnlyNamedEvent: %v", err)
	}
}
