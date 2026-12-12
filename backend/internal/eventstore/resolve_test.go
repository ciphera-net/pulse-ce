package eventstore

import (
	"errors"
	"testing"
)

// TestResolveRefusesWhenRequiredWithoutAStore: the three answers an event-changing operation can get.
// Before the boot-order fix every caller read Current() and took nil as "Postgres", so a retention
// pass or a rewrite that ran before SetTarget acted on the frozen Postgres `events`.
func TestResolveRefusesWhenRequiredWithoutAStore(t *testing.T) {
	SetTarget(nil)
	Require(false)
	t.Cleanup(func() { Require(false); SetTarget(nil) })

	if s, err := Resolve(); s != nil || err != nil {
		t.Fatalf("not required, no store: %v, %v; want nil, nil (Postgres is the system of record)", s, err)
	}
	Require(true)
	if s, err := Resolve(); s != nil || !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("required, no store: %v, %v; want nil, ErrNotInstalled", s, err)
	}
	st := &Store{}
	SetTarget(st)
	if s, err := Resolve(); s != st || err != nil {
		t.Fatalf("required, store installed: %v, %v; want the store", s, err)
	}
}
