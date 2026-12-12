package main

import (
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// TestHTTPWriteTimeoutByEdition: Cloud keeps 30 s; the Community Edition waits two minutes for a long read (the
// measurement in httpWriteTimeout's doc comment). Runs in every build.
func TestHTTPWriteTimeoutByEdition(t *testing.T) {
	want := 30 * time.Second
	if edition.IsCommunity() {
		want = 2 * time.Minute
	}
	if got := httpWriteTimeout(); got != want {
		t.Fatalf("httpWriteTimeout() = %s, want %s (community build: %v)", got, want, edition.IsCommunity())
	}
}
