package database_test

import (
	"context"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestCanonicalTimezoneAgainstARealPostgres: the value a site stores, through the real pg_timezone_names read. The
// default and a common zone are kept as they are, the alias Chrome sends in India is kept where this Postgres has the
// link and becomes its canonical zone where it does not (both bucket the same), and a made-up name is refused without
// an error.
func TestCanonicalTimezoneAgainstARealPostgres(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	for _, tz := range []string{"UTC", "Europe/Brussels"} {
		got, ok, err := db.CanonicalTimezone(ctx, tz)
		if err != nil || !ok || got != tz {
			t.Fatalf("CanonicalTimezone(%q) = %q, %v, %v; want it kept as it is", tz, got, ok, err)
		}
	}
	got, ok, err := db.CanonicalTimezone(ctx, "Asia/Calcutta")
	if err != nil || !ok || (got != "Asia/Calcutta" && got != "Asia/Kolkata") {
		t.Fatalf("CanonicalTimezone(Asia/Calcutta) = %q, %v, %v; want Asia/Calcutta or Asia/Kolkata", got, ok, err)
	}
	got, ok, err = db.CanonicalTimezone(ctx, "Not/AZone")
	if err != nil || ok || got != "" {
		t.Fatalf("CanonicalTimezone(Not/AZone) = %q, %v, %v; want it refused without an error", got, ok, err)
	}
}
