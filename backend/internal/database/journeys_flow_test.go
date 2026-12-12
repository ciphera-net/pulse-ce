package database

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// JourneyFlow refuses to assemble an answer to a question its statements were not asked (§12.9 of
// the Journeys doc): each refusal below is a defect that would otherwise draw a different chart
// from the one the rows describe, with nothing on screen to say so. Pure: no database.
func TestJourneyFlowRefusesAnAnswerToAnotherQuestion(t *testing.T) {
	top := func(n int) []JourneyFlowPage {
		out := make([]JourneyFlowPage, n)
		for i := range out {
			out[i] = JourneyFlowPage{Path: fmt.Sprintf("/p%03d", i), Sessions: 1}
		}
		return out
	}
	for _, tc := range []struct {
		name              string
		col, total, pages int
		top               []JourneyFlowPage
		want              string
	}{
		{"a column past the chart (a hop bound off by one)", 4, 1, 1, top(1), "outside a 4-column chart"},
		{"a negative column", -1, 1, 1, top(1), "outside a 4-column chart"},
		{"a top longer than K (a lost cut)", 0, 51, 51, top(51), "cut at 50"},
		{"a top longer than the column", 0, 3, 2, top(3), "cut at 50"},
		{"a top larger than its total (a total taken after the cut)", 0, 2, 3, top(3), "of a 2 total"},
		{"sessions ascending", 0, 9, 2, []JourneyFlowPage{{"/a", 3}, {"/b", 6}}, "not in rank order"},
		{"a tie broken by path descending", 0, 6, 2, []JourneyFlowPage{{"/b", 3}, {"/a", 3}}, "not in rank order"},
		{"a tie broken in en_US order, not bytes", 0, 6, 2, []JourneyFlowPage{{"/a", 3}, {"/B", 3}}, "not in rank order"},
	} {
		f := NewJourneyFlow(4)
		err := f.SetColumn(tc.col, tc.total, tc.pages, tc.top)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: SetColumn = %v, want an error containing %q", tc.name, err, tc.want)
		}
	}

	f := NewJourneyFlow(4)
	for c := 0; c < 4; c++ {
		if err := f.SetColumn(c, 10-c, 3, []JourneyFlowPage{{"/B", 3}, {"/a", 3}}); err != nil {
			t.Fatalf("column %d: %v", c, err)
		}
	}
	if f.TotalSessions != 10 || f.Columns[1].OtherSessions != 3 || f.Columns[1].OtherPages != 1 {
		t.Fatalf("totals: total_sessions %d, column 1 other %d/%d — want 10 (column 0's total) and 3/1", f.TotalSessions, f.Columns[1].OtherSessions, f.Columns[1].OtherPages)
	}
	for _, tc := range []struct {
		name string
		l    JourneyFlowLink
		want string
	}{
		{"the hop the chart never draws (depth−1)", JourneyFlowLink{Hop: 3, From: 0, To: 0, Sessions: 1}, "outside a 4-column chart"},
		{"a negative hop", JourneyFlowLink{Hop: -1, From: 0, To: 0, Sessions: 1}, "outside a 4-column chart"},
		{"a from rank past the top", JourneyFlowLink{Hop: 0, From: 2, To: 0, Sessions: 1}, "outside its columns' tops"},
		{"a to rank below (other)", JourneyFlowLink{Hop: 1, From: 0, To: -2, Sessions: 1}, "outside its columns' tops"},
	} {
		if err := f.AddLink(tc.l); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: AddLink = %v, want an error containing %q", tc.name, err, tc.want)
		}
	}
	for _, l := range []JourneyFlowLink{{Hop: 0, From: -1, To: -1, Sessions: 2}, {Hop: 2, From: 1, To: -1, Sessions: 1}} {
		if err := f.AddLink(l); err != nil {
			t.Errorf("AddLink(%v): %v — (other)→(other) and the last drawn hop are valid", l, err)
		}
	}
}

// EntryOnly (PUL-85, 18-11-2026): the visits that saw one page only, by that page's rank in column 0's
// top. It is [] and 0 on the wire before anything is added (never null), sized by column 0's top,
// accumulates the pages outside that top in EntryOnlyOther, and refuses an index the statement could
// not have produced. Pure: no database.
func TestJourneyFlowEntryOnly(t *testing.T) {
	f := NewJourneyFlow(3)
	body, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"entry_only":[]`) || !strings.Contains(string(body), `"entry_only_other":0`) {
		t.Fatalf("an empty flow is %s, want entry_only [] and entry_only_other 0", body)
	}
	if err := f.SetColumn(0, 5, 3, []JourneyFlowPage{{"/a", 3}, {"/b", 2}}); err != nil {
		t.Fatal(err)
	}
	if len(f.EntryOnly) != 2 {
		t.Fatalf("column 0 has 2 top pages, EntryOnly has %d", len(f.EntryOnly))
	}
	for _, add := range [][2]int{{0, 4}, {JourneyFlowOther, 2}, {JourneyFlowOther, 1}, {1, 0}} {
		if err := f.AddEntryOnly(add[0], add[1]); err != nil {
			t.Fatalf("AddEntryOnly(%d, %d) = %v", add[0], add[1], err)
		}
	}
	if f.EntryOnly[0] != 4 || f.EntryOnly[1] != 0 || f.EntryOnlyOther != 3 {
		t.Fatalf("EntryOnly = %v, other %d; want [4 0], other 3", f.EntryOnly, f.EntryOnlyOther)
	}
	for _, bad := range [][2]int{{2, 1}, {-2, 1}, {0, -1}} {
		if err := f.AddEntryOnly(bad[0], bad[1]); err == nil {
			t.Errorf("AddEntryOnly(%d, %d) was taken, want a refusal", bad[0], bad[1])
		}
	}
}
