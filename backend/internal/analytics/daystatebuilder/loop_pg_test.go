package daystatebuilder

import (
	"database/sql"
	"testing"
)

// TestLoopReadsThePoolGetterAtEachUse: with PGFunc set (the builder inside the Community Edition's server, Start) the
// loop asks for the Postgres pool at every use, so a pool the server swaps when its credentials rotate is the one the
// next query runs on. Without it the loop uses PG, as cmd/pulse-daystate sets it.
func TestLoopReadsThePoolGetterAtEachUse(t *testing.T) {
	fixed, first, rotated := &sql.DB{}, &sql.DB{}, &sql.DB{}
	l := &Loop{PG: fixed}
	if l.pg() != fixed {
		t.Fatal("without PGFunc the loop must use PG")
	}
	current := first
	l.PGFunc = func() *sql.DB { return current }
	if l.pg() != first {
		t.Fatal("with PGFunc the loop must use the getter's pool, not PG")
	}
	current = rotated
	if l.pg() != rotated {
		t.Fatal("the loop kept the pool it was first given; it must read the getter at each use")
	}
}
