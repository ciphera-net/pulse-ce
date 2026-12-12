package config

import (
	"reflect"
	"testing"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// These run in both builds: they test the helpers, not the edition, except where a test says it checks each
// edition's own answer.

func TestCommunityCloudOnlySettingsAreFound(t *testing.T) {
	environ := []string{
		"IRIS_URL=http://iris", "UNLEASH_URL=", "MOLLIE_API_KEY=live_x", "DITTOFEED_URL=http://d",
		"CIPHERA_ID_URL=http://id", "SPOOL_STORAGE_ZONE=z", "PUBLIC_URL=https://a.example", "REDIS_URL=redis://r",
		"MOLLIE", "IRIS_URLX=1",
		// * Read only by Cloud's wiring: even "off" names a switch the Community Edition does not have.
		"DEMO_SITE_GENERATOR=off", "ENABLE_DEBUG_LOG=1",
	}
	got := setSettings(environ, cloudOnlySettings)
	want := []string{"CIPHERA_ID_URL", "DEMO_SITE_GENERATOR", "DITTOFEED_URL", "ENABLE_DEBUG_LOG", "IRIS_URL",
		"MOLLIE_API_KEY", "SPOOL_STORAGE_ZONE"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("setSettings = %v, want %v (an empty value is not set; an exact name must match exactly)", got, want)
	}
}

func TestCommunityTrustedProxies(t *testing.T) {
	got, err := parseTrustedProxies("")
	if err != nil || !reflect.DeepEqual(got, defaultTrustedProxies) {
		t.Errorf("empty = %v, %v; want the defaults", got, err)
	}
	got, err = parseTrustedProxies(" 10.1.2.3 , 172.18.0.0/16,2001:db8::1, 192.168.1.77/24 ")
	want := []string{"10.1.2.3/32", "172.18.0.0/16", "2001:db8::1/128", "192.168.1.0/24"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("list = %v, %v; want %v", got, err, want)
	}
	for _, bad := range []string{"not-an-ip", "10.0.0.0/33", " , "} {
		if _, err := parseTrustedProxies(bad); err == nil {
			t.Errorf("parseTrustedProxies(%q) = nil error, want one", bad)
		}
	}
}

func TestCommunityFixedSettingsAreFound(t *testing.T) {
	environ := []string{
		"INGEST_TARGET=clickhouse", "CH_READ_STATS=on", "CH_READ_SHADOW_SAMPLE=0.1", "CH_READS=on",
		"DASHBOARD_ENGINE_SITES=x", "ROLLUP_WRITER_ENABLED=",
		// * Not Cloud's migration switches: a near miss of a name or prefix, and the tuning that stays the operator's.
		"CH_READ=on", "CH_READSX=1", "INGEST_TARGETS=1", "DASHBOARD_CH_MAX_RANGE=745h", "CLICKHOUSE_ADDR=ch:9000",
	}
	got := setSettings(environ, communityFixedSettings)
	want := []string{"CH_READS", "CH_READ_SHADOW_SAMPLE", "CH_READ_STATS", "DASHBOARD_ENGINE_SITES", "INGEST_TARGET"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("setSettings = %v, want %v (every CH_READ_ name is one; an empty value is not set)", got, want)
	}
}

// TestCommunityUnsetMeansTheCut checks each edition's own answer: unset, INGEST_TARGET, a CH_READ_<SURFACE> and
// the three Load defaults mean Cloud's values in Cloud and production's post-cut values in the Community Edition,
// whose analytics live in ClickHouse from the first event.
func TestCommunityUnsetMeansTheCut(t *testing.T) {
	ce := edition.IsCommunity()
	target, err := ParseIngestTarget("")
	if want := map[bool]string{false: IngestTargetPostgres, true: IngestTargetClickHouse}[ce]; err != nil || target != want {
		t.Errorf("ParseIngestTarget(\"\") = %q, %v; want %q", target, err, want)
	}
	mode, err := ParseCHReadMode("")
	if want := map[bool]CHReadMode{false: CHReadOff, true: CHReadOn}[ce]; err != nil || mode != want {
		t.Errorf("ParseCHReadMode(\"\") = %q, %v; want %q", mode, err, want)
	}
	if got, want := editionDefault("cloud", "community"), map[bool]string{false: "cloud", true: "community"}[ce]; got != want {
		t.Errorf("editionDefault = %q, want %q", got, want)
	}
	if err := refuseCommunityFixedSettings(); err != nil {
		t.Errorf("refuseCommunityFixedSettings() = %v with none of the switches set", err)
	}
}
