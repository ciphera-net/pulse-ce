package api

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The key pages export keeps exactly the Pages table's path, pageviews and visitors, in its order,
// and answers an empty table with an empty (never nil) list, as GetTopPagesWithVisitors does.
func TestTopPagesWithVisitorsFromPagesTable(t *testing.T) {
	if got := topPagesWithVisitorsFromPagesTable(nil); got == nil || len(got) != 0 {
		t.Fatalf("empty table: got %#v, want an empty, non-nil list", got)
	}
	in := []*database.PageTableRow{
		{Path: "/a", Pageviews: 9, Visitors: 4, Entries: 3, Exits: 2},
		{Path: "/b", Pageviews: 7, Visitors: 5, Entries: 1, Exits: 6},
	}
	got := topPagesWithVisitorsFromPagesTable(in)
	want := []database.TopPageWithVisitors{{Path: "/a", Pageviews: 9, Visitors: 4}, {Path: "/b", Pageviews: 7, Visitors: 5}}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d", len(got), len(want))
	}
	for i := range want {
		if *got[i] != want[i] {
			t.Errorf("row %d: got %+v, want %+v", i, *got[i], want[i])
		}
	}
}
