package chdash

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// TestDaystateMergeConcurrencyByEdition: Cloud merges two card groups at a time, the Community Edition one (the
// measurement in daystateMergeConcurrency's doc comment). Pure, no ClickHouse; it runs in every build, so `go test`
// checks Cloud's value and `go test -tags community` the Community Edition's.
func TestDaystateMergeConcurrencyByEdition(t *testing.T) {
	want := 2
	if edition.IsCommunity() {
		want = 1
	}
	if daystateMergeConcurrency != want {
		t.Fatalf("daystateMergeConcurrency = %d, want %d (community build: %v)", daystateMergeConcurrency, want, edition.IsCommunity())
	}
}
