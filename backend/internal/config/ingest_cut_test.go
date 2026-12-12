package config

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/analytics/chevents"
)

// TestApplyIngestCutRefusesTheContradictionsAndSettlesTheRest (Phase 4 step 7): under
// INGEST_TARGET=clickhouse the shadow, an explicit INGEST_ENGAGEMENT=off and an explicit
// CH_ENGAGEMENT_READ=columns each refuse to start; left unset, the engagement lane is on and every
// reader joins. Before the cut nothing changes.
func TestApplyIngestCutRefusesTheContradictionsAndSettlesTheRest(t *testing.T) {
	cut := func() *Config {
		return &Config{IngestTarget: IngestTargetClickHouse, CHEngagementRead: chevents.Columns}
	}

	c := cut()
	if err := ApplyIngestCut(c, "", ""); err != nil {
		t.Fatalf("unset flags under the cut: %v", err)
	}
	if !c.IngestEngagement || c.CHEngagementRead != chevents.Join {
		t.Fatalf("under the cut: engagement %v, read %v; want on, join", c.IngestEngagement, c.CHEngagementRead)
	}
	c = cut()
	if err := ApplyIngestCut(c, "on", "join"); err != nil || !c.IngestEngagement || c.CHEngagementRead != chevents.Join {
		t.Fatalf("explicit on/join: %v %v %v", err, c.IngestEngagement, c.CHEngagementRead)
	}
	for _, tc := range []struct {
		name           string
		shadow         bool
		engagement, rd string
		want           string
	}{
		{"shadow", true, "", "", "INGEST_SHADOW"},
		{"engagement off", false, "off", "", "INGEST_ENGAGEMENT=off"},
		{"columns", false, "", "columns", "CH_ENGAGEMENT_READ=columns"},
	} {
		c := cut()
		c.IngestShadow = tc.shadow
		err := ApplyIngestCut(c, tc.engagement, tc.rd)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want a refusal naming %s", tc.name, err, tc.want)
		}
	}
	before := &Config{IngestTarget: IngestTargetPostgres, IngestShadow: true, CHEngagementRead: chevents.Columns}
	if err := ApplyIngestCut(before, "off", "columns"); err != nil || before.IngestEngagement || before.CHEngagementRead != chevents.Columns {
		t.Fatalf("before the cut ApplyIngestCut changed something: %v %+v", err, before)
	}
}
