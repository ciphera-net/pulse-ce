package database

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

// INFRA-52: pool pressure is connections IN USE against the ceiling. Idle connections are capacity,
// so a small pool holding its idle ones must not read as exhausted.
func TestPoolNearExhaustion(t *testing.T) {
	for _, tc := range []struct {
		inUse, max int
		want       bool
	}{
		{0, 20, false},
		{16, 20, false}, // exactly 80% is not over it
		{17, 20, true},
		{20, 20, true},
		{5, 0, false}, // 0 = unlimited
	} {
		if got := poolNearExhaustion(tc.inUse, tc.max); got != tc.want {
			t.Errorf("poolNearExhaustion(%d, %d) = %v, want %v", tc.inUse, tc.max, got, tc.want)
		}
	}
}

// INFRA-52: boot and credential rotation must build the pool with the same, configured limits.
// Rotation used to hard-code 60/30, so a pod went back to the oversized pool after its first
// rotation. sql.Open connects lazily, so this needs no database.
func TestConfigurePoolAppliesConfiguredLimits(t *testing.T) {
	db, err := sql.Open("postgres", "postgres://nobody@127.0.0.1:1/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	configurePool(db, 20, 10)
	if got := db.Stats().MaxOpenConnections; got != 20 {
		t.Fatalf("MaxOpenConnections = %d, want 20", got)
	}
}

// Every pool this package opens must go through configurePool: no literal limit may come back.
func TestNoHardCodedPoolLimits(t *testing.T) {
	src, err := os.ReadFile("client.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"SetMaxOpenConns(6", "SetMaxOpenConns(2", "SetMaxIdleConns(3", "SetMaxIdleConns(1", `"max_open_conns", 60`} {
		if strings.Contains(string(src), bad) {
			t.Errorf("client.go hard-codes a pool limit: %q", bad)
		}
	}
	if n := strings.Count(string(src), "configurePool(db,"); n != 2 {
		t.Errorf("configurePool is called %d times in client.go, want 2 (NewClient and openPool)", n)
	}
}
