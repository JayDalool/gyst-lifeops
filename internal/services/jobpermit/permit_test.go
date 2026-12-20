package jobpermit

import (
	"errors"
	"testing"
)

// GYST-200 N9, N10: single use, the zero value and nil refuse, a read error is no.
func TestPermitUseOnce(t *testing.T) {
	calls := 0
	p := Mint(func() error { calls++; return nil })
	if err := p.Use(); err != nil {
		t.Fatal(err)
	}
	if err := p.Use(); err == nil {
		t.Fatal("second Use worked")
	}
	if calls != 1 {
		t.Fatalf("recheck ran %d times", calls)
	}
}

func TestPermitZeroAndNilRefuse(t *testing.T) {
	var z Permit
	if err := z.Use(); !errors.Is(err, ErrNoPermit) {
		t.Fatalf("zero value: %v", err)
	}
	var n *Permit
	if err := n.Use(); !errors.Is(err, ErrNoPermit) {
		t.Fatalf("nil: %v", err)
	}
}

func TestPermitRecheckErrorIsNo(t *testing.T) {
	p := Mint(func() error { return ErrTooLate })
	if err := p.Use(); !errors.Is(err, ErrTooLate) {
		t.Fatalf("%v", err)
	}
}
