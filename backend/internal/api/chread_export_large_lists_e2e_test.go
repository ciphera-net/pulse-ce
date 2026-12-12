package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// R63 (16-11-2026): Settings → Export at "1,000" and "All rows". The export asks every table for one row more than the
// reader's choice, so both were past the ClickHouse list cap (1,000) and fell to the Postgres leaf, which the ingest
// cut refuses: only "100" worked. With Postgres events retired, as in production, and the shared build store a pod
// runs with, every choice answers from ClickHouse: the ClickHouse-only page is in the pages table each time.
//
// Mutation check: chListLimitEligibleFor back to the 1,000 cap for the export fails "1000" and "all".
func TestExportLargeListsOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, siteID); err != nil {
		t.Fatal(err)
	}
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pulse-export-large-lists"
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "export-large-"+siteID, marker)

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second, SharedBuilds: chdash.NewSharedBuildStore()})
	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHExportSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/export", ExportSiteHandler(db))
	day := time.Now().UTC().Format("2006-01-02")
	for _, limit := range []string{"100", "1000", "all"} {
		w := exportGet(t, r, siteID, url.Values{"tables": {"pages,referrers,browsers"}, "from": {day}, "to": {day}, "format": {"json"}, "limit": {limit}})
		if w.Code != http.StatusOK {
			t.Fatalf("limit=%s: export answered %d %s; want 200", limit, w.Code, w.Body.String())
		}
		doc := decodeExportJSON(t, w)
		found := false
		for _, row := range rowStrings(doc.Tables["pages"].Rows) {
			if strings.HasPrefix(row, marker+"|") {
				found = true
			}
		}
		if !found {
			t.Errorf("limit=%s: pages rows %q lack the ClickHouse-only %s", limit, rowStrings(doc.Tables["pages"].Rows), marker)
		}
		if doc.Tables["pages"].Truncated {
			t.Errorf("limit=%s: the pages table says it was cut at %d rows", limit, len(doc.Tables["pages"].Rows))
		}
	}
}
