package database

import (
	"encoding/json"
	"testing"
	"time"
)

func ptrTime(t time.Time) *time.Time { return &t }

func TestDeriveInstallStatus(t *testing.T) {
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	day, unmeasured := 24, (*int)(nil)
	longest := QuietAfterMaxHours * time.Hour
	cases := []struct {
		name  string
		first *time.Time
		last  *time.Time
		quiet *int
		want  string
	}{
		{"never — both nil", nil, nil, unmeasured, InstallStatusNeverInstalled},
		{"never — first set but last nil", ptrTime(now.Add(-time.Hour)), nil, unmeasured, InstallStatusNeverInstalled},
		{"active — last seen seconds ago", ptrTime(now.Add(-time.Hour)), ptrTime(now.Add(-3 * time.Second)), unmeasured, InstallStatusActive},
		{"active — unmeasured, just inside the longest wait", ptrTime(now.Add(-30 * 24 * time.Hour)), ptrTime(now.Add(-longest + time.Minute)), unmeasured, InstallStatusActive},
		{"stalled — unmeasured, just past the longest wait", ptrTime(now.Add(-30 * 24 * time.Hour)), ptrTime(now.Add(-longest - time.Minute)), unmeasured, InstallStatusStalled},
		{"active — a day's threshold, just inside it", ptrTime(now.Add(-30 * 24 * time.Hour)), ptrTime(now.Add(-24*time.Hour + time.Minute)), &day, InstallStatusActive},
		{"stalled — a day's threshold, just past it", ptrTime(now.Add(-30 * 24 * time.Hour)), ptrTime(now.Add(-24*time.Hour - time.Minute)), &day, InstallStatusStalled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Site{FirstEventAt: tc.first, LastEventAt: tc.last, QuietAfterHours: tc.quiet}
			if got := s.DeriveInstallStatus(now); got != tc.want {
				t.Fatalf("DeriveInstallStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSiteMarshalJSONIncludesInstallStatus proves install_status is emitted on
// the serialized site (and that the alias trick preserves the other fields).
func TestSiteMarshalJSONIncludesInstallStatus(t *testing.T) {
	s := Site{ID: "abc", Domain: "example.com", FirstEventAt: nil, LastEventAt: nil}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out["install_status"] != InstallStatusNeverInstalled {
		t.Fatalf("install_status = %v, want %q", out["install_status"], InstallStatusNeverInstalled)
	}
	if out["domain"] != "example.com" {
		t.Fatalf("existing field lost through MarshalJSON: domain = %v", out["domain"])
	}
	if _, ok := out["first_event_at"]; !ok {
		t.Fatal("first_event_at missing from serialized site")
	}
	// A site with a recent event marshals as active.
	now := time.Now()
	s2 := Site{ID: "def", FirstEventAt: ptrTime(now.Add(-time.Minute)), LastEventAt: ptrTime(now.Add(-time.Minute))}
	raw2, _ := json.Marshal(&s2) // pointer marshals through the same method
	var out2 map[string]any
	_ = json.Unmarshal(raw2, &out2)
	if out2["install_status"] != InstallStatusActive {
		t.Fatalf("pointer marshal install_status = %v, want %q", out2["install_status"], InstallStatusActive)
	}
}
