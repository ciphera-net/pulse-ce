package config

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/edition"
)

func TestParseCHReadMode(t *testing.T) {
	// * Unset is off in Cloud and on in the Community Edition, whose every surface reads ClickHouse (community.go).
	unset := CHReadOff
	if edition.IsCommunity() {
		unset = CHReadOn
	}
	cases := []struct {
		raw     string
		want    CHReadMode
		wantErr bool
	}{
		{raw: "", want: unset},
		{raw: "off", want: CHReadOff},
		{raw: "shadow", want: CHReadShadow},
		{raw: "on", want: CHReadOn},
		{raw: "Off", wantErr: true},
		{raw: "ON", wantErr: true},
		{raw: "true", wantErr: true},
		{raw: "1", wantErr: true},
		{raw: " off", wantErr: true},
	}
	for _, c := range cases {
		got, err := ParseCHReadMode(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseCHReadMode(%q): want error, got mode %q", c.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseCHReadMode(%q): unexpected error: %v", c.raw, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseCHReadMode(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

// TestParseCHReads pins CH_READS' parse as every process applies it (Load, and
// cmd/recompute-daily-stats reading the same environment): empty is the default "on", exactly
// "on"/"off" otherwise, anything else an error.
func TestParseCHReads(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		enabled bool
		ok      bool
	}{
		{"", true, true},
		{"on", true, true},
		{"off", false, true},
		{"true", false, false},
		{"OFF", false, false},
		{" on", false, false},
	} {
		enabled, err := ParseCHReads(tc.raw)
		if (err == nil) != tc.ok || enabled != tc.enabled {
			t.Errorf("ParseCHReads(%q) = %v, %v; want enabled=%v ok=%v", tc.raw, enabled, err, tc.enabled, tc.ok)
		}
	}
}
