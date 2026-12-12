package main

import (
	"time"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// httpWriteTimeout is the HTTP server's write limit: how long a request may take before its answer can no longer be
// written. Cloud's is 30 s. The Community Edition's is two minutes: on a small server a long range's first read takes
// about half a minute (measured 11-12-2026 on 2 CPUs, a year of 10,000 pageviews a day: 12-month views 25 to 34 s),
// and an answer that missed the limit reached the browser only when a proxy happened to send the request again after
// the result was cached.
func httpWriteTimeout() time.Duration {
	if edition.IsCommunity() {
		return 2 * time.Minute
	}
	return 30 * time.Second
}
