package eventbuffer

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestFlush_RoundTripsEveryIngestColumn drives one event through the REAL buffer and asserts
// every ingest-owned column came back non-NULL.
//
// NO COLUMN NAME APPEARS IN THIS TEST. It walks the registry, so adding a column to eventcols.go
// automatically extends the test — which is the property that matters. The test it replaces named
// three columns explicitly, so it could only ever catch a regression in those three, and it
// passed happily for the four months raw_referrer was missing and the entire time revenue has
// been.
//
// It asserts NON-NULL rather than value equality on purpose: the point is that the column is
// written at all. A value comparison would need per-type coercion for jsonb, numeric and
// timestamptz, and would fail for reasons unrelated to the defect being guarded.
func TestFlush_RoundTripsEveryIngestColumn(t *testing.T) {
	c := dbtesting.OpenDB(t)

	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	orgID := dbtesting.SeedOrg(t, c)
	siteID := dbtesting.SeedSite(t, c, orgID).ID
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })

	eb := New(c, nil)
	eb.Start()

	ev := &database.Event{
		ID:        uuid.New().String(),
		SiteID:    siteID,
		SessionID: uuid.New().String(),
	}
	database.FillEvent(ev, 3)

	if !eb.Enqueue(ev) {
		t.Fatal("enqueue rejected")
	}
	eb.Stop()

	// * Select the ingest columns by name from the registry itself.
	var names []string
	for _, col := range database.EventColumns {
		if col.Owner == database.OwnerIngest && col.Bind != nil {
			names = append(names, col.Name)
		}
	}
	if len(names) == 0 {
		t.Fatal("registry produced no ingest columns — this test would be vacuous")
	}

	query := fmt.Sprintf("SELECT %s FROM events WHERE id = $1", strings.Join(names, ", "))
	dest := make([]any, len(names))
	raw := make([]sql.RawBytes, len(names))
	for i := range dest {
		dest[i] = &raw[i]
	}

	rows, err := c.DB().Query(query, ev.ID)
	if err != nil {
		t.Fatalf("select back: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("event %s was not persisted at all", ev.ID)
	}
	if err := rows.Scan(dest...); err != nil {
		t.Fatalf("scan: %v", err)
	}

	var null []string
	for i, name := range names {
		if raw[i] == nil {
			null = append(null, name)
		}
	}
	if len(null) > 0 {
		t.Fatalf("%d ingest column(s) came back NULL after a full round trip through the buffer: %v\n"+
			"Every one of these was given a non-zero value before enqueue, so a NULL here means the INSERT does not write it.",
			len(null), null)
	}

}
