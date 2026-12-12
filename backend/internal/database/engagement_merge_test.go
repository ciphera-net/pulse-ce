package database

import "testing"

// The human-signal bits merge by OR, in any order, and NULL ("no report carried hs") stays NULL until a
// report carries them: the buffer's merge must give what pulse.event_engagement's groupBitOr gives.
// Mutation: max() in place of OR keeps 4 against 1 and loses the input bit; taking b over u loses a
// bit an earlier report set.
func TestEngagementUpdateMergeORsHumanSignals(t *testing.T) {
	hs := func(v int16) *int16 { return &v }
	cases := []struct {
		name string
		a, b *int16
		want *int16
	}{
		{"neither reported", nil, nil, nil},
		{"only the later report", nil, hs(13), hs(13)},
		{"only the earlier report", hs(12), nil, hs(12)},
		{"bits from both", hs(4), hs(1), hs(5)},
		{"the same bits twice", hs(13), hs(13), hs(13)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range [][2]*int16{{tc.a, tc.b}, {tc.b, tc.a}} {
				u := EngagementUpdate{EventID: "e", Duration: 1, HumanSignals: order[0]}
				u.Merge(EngagementUpdate{EventID: "e", Duration: 2, HumanSignals: order[1]})
				switch {
				case tc.want == nil && u.HumanSignals != nil:
					t.Fatalf("merged %v, want NULL", *u.HumanSignals)
				case tc.want != nil && (u.HumanSignals == nil || *u.HumanSignals != *tc.want):
					t.Fatalf("merged %v, want %d", u.HumanSignals, *tc.want)
				}
			}
		})
	}

	// The merge never writes through the other update's pointer.
	b := hs(1)
	u := EngagementUpdate{EventID: "e", Duration: 1}
	u.Merge(EngagementUpdate{EventID: "e", Duration: 1, HumanSignals: b})
	u.Merge(EngagementUpdate{EventID: "e", Duration: 1, HumanSignals: hs(4)})
	if *b != 1 || *u.HumanSignals != 5 {
		t.Fatalf("b %d (want 1), merged %d (want 5)", *b, *u.HumanSignals)
	}
}
