package api

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

func TestSiteDataFloor(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

	// A site keeping 6 months: the floor is the site-local day its retention cutoff falls in.
	six := &database.Site{CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), DataRetentionMonths: 6}
	cut := database.EventsRetentionCutoff(6, now).In(loc)
	want := time.Date(cut.Year(), cut.Month(), cut.Day(), 0, 0, 0, 0, loc)
	if got := siteDataFloor(six, loc, now); !got.Equal(want) {
		t.Errorf("6-month site: got %v, want %v", got, want)
	}

	// The creation date never sets the floor: days before the first event are the reader's own check.
	young := &database.Site{CreatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), DataRetentionMonths: 24}
	cut24 := database.EventsRetentionCutoff(24, now).In(loc)
	if got := siteDataFloor(young, loc, now); got.Year() != cut24.Year() || got.YearDay() != cut24.YearDay() {
		t.Errorf("24-month site created recently: got %v, want the retention cutoff's day %v", got, cut24)
	}

	// Keeping everything, or nothing known: no floor.
	if !siteDataFloor(&database.Site{DataRetentionMonths: 0}, loc, now).IsZero() {
		t.Error("a site keeping everything has no floor")
	}
	if !siteDataFloor(nil, loc, now).IsZero() || !siteDataFloor(six, nil, now).IsZero() {
		t.Error("nil site or location must give no floor")
	}
}
