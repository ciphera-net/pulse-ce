package ipclass

import (
	_ "embed"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/cerberus/classify"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

//go:embed prefixes.tsv
var embedded string

var initOnce sync.Once

// Init installs a table at boot: the mounted artefact if there is one, the embedded fallback
// otherwise.
//
// The fallback is not decoration. If the init-container volume is missing — a manifest edit, a
// failed artefact build, a new environment nobody configured — the alternative is a table with
// zero prefixes, which classifies the whole internet as `unknown` and does it silently. Degrading
// to a stale table is a much smaller lie than degrading to no table, and the staleness metric is
// what makes even that visible.
//
// It never returns an error, on purpose: a bad artefact must not stop the server from serving
// analytics. It counts the failure and keeps the last good table, which is the same posture as
// every other optional signal in this system.
func Init(artefactPath string) {
	initOnce.Do(func() {
		if err := loadEmbedded(); err != nil {
			// * Unreachable short of the embedded file being corrupt in the binary, which would
			// * have failed the test that parses it. Counted rather than panicked: refusing to
			// * boot over an optional corroborating signal is the wrong trade.
			metrics.CerberusIPClassLoadFailures.WithLabelValues("embedded").Inc()
		}
		if artefactPath == "" {
			publishTableMetrics()
			return
		}
		if _, err := os.Stat(artefactPath); err != nil {
			metrics.CerberusIPClassLoadFailures.WithLabelValues("missing").Inc()
			publishTableMetrics()
			return
		}
		res, err := LoadFrom(artefactPath)
		if err != nil {
			metrics.CerberusIPClassLoadFailures.WithLabelValues("parse").Inc()
			publishTableMetrics()
			return
		}
		if res.Rejected != "" {
			metrics.CerberusIPClassLoadFailures.WithLabelValues("rejected_shrink").Inc()
		}
		publishTableMetrics()
	})
}

// Reload re-reads the artefact, for the file watcher. Same rules as Init, minus the once.
func Reload(artefactPath string) (LoadResult, error) {
	res, err := LoadFrom(artefactPath)
	if err != nil {
		metrics.CerberusIPClassLoadFailures.WithLabelValues("parse").Inc()
		return res, err
	}
	if res.Rejected != "" {
		metrics.CerberusIPClassLoadFailures.WithLabelValues("rejected_shrink").Inc()
	}
	publishTableMetrics()
	return res, nil
}

func loadEmbedded() error {
	t, err := Parse(strings.NewReader(embedded))
	if err != nil {
		return fmt.Errorf("embedded artefact: %w", err)
	}
	Swap(t)
	return nil
}

// publishTableMetrics exports the two numbers that make staleness and truncation visible.
//
// Both are gauges rather than counters because the question is "what is in force right now", and
// both are set unconditionally after any load attempt so the series exists from boot. A staleness
// alert on a series that only appears once something has already gone wrong reports nothing.
func publishTableMetrics() {
	t := Current()
	metrics.CerberusIPClassEntries.Set(float64(t.Len()))
	if b := t.BuiltAt(); !b.IsZero() {
		metrics.CerberusIPClassBuiltAt.Set(float64(b.Unix()))
	}
}

// Age is how old the table in force is, for the weekly report.
func Age(now time.Time) time.Duration {
	b := Current().BuiltAt()
	if b.IsZero() {
		return 0
	}
	return now.Sub(b)
}

// Detector adapts the table to the engine's existing DatacenterChecker interface, so the
// incumbent boolean signal keeps working while the four-value column accumulates history.
//
// It answers TRUE only for `datacenter`. `unknown` is not a datacenter and is not residential
// either — the whole reason for four values is that the incumbent's "unlisted means residential"
// was a claim nobody made on purpose.
type Detector struct{}

// IsDatacenter reports whether the address is in a hosting prefix.
func (Detector) IsDatacenter(ip string) bool {
	return Current().Lookup(ip) == classify.ASNDatacenter
}
