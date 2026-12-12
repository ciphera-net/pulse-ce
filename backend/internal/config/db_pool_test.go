package config

import "testing"

// INFRA-52: the pool limits default to 20/10, take a valid override, and refuse to boot on
// anything else rather than falling back to a limit nobody chose.
func TestParseDBPool(t *testing.T) {
	for _, tc := range []struct {
		name, open, idle   string
		wantOpen, wantIdle int
		wantErr            bool
	}{
		{name: "defaults", wantOpen: 20, wantIdle: 10},
		{name: "override", open: "30", idle: "12", wantOpen: 30, wantIdle: 12},
		{name: "blank around", open: " 25 ", idle: " 5 ", wantOpen: 25, wantIdle: 5},
		{name: "idle equals open", open: "8", idle: "8", wantOpen: 8, wantIdle: 8},
		{name: "idle default above a small open", open: "5", wantErr: true},
		{name: "idle above open", open: "10", idle: "11", wantErr: true},
		{name: "zero open", open: "0", wantErr: true},
		{name: "negative idle", idle: "-1", wantErr: true},
		{name: "not a number", open: "twenty", wantErr: true},
		{name: "fraction", open: "20.5", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open, idle, err := parseDBPool(tc.open, tc.idle)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseDBPool(%q, %q) = %d, %d, nil; want an error", tc.open, tc.idle, open, idle)
				}
				return
			}
			if err != nil || open != tc.wantOpen || idle != tc.wantIdle {
				t.Fatalf("parseDBPool(%q, %q) = %d, %d, %v; want %d, %d", tc.open, tc.idle, open, idle, err, tc.wantOpen, tc.wantIdle)
			}
		})
	}
}
