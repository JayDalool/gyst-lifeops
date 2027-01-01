package clock

import (
	"testing"
	"time"
)

func TestMonotonicNeverGoesBackAndCounts(t *testing.T) {
	read := Monotonic()
	a := read()
	time.Sleep(5 * time.Millisecond)
	b := read()
	if b < a || b-a < 4*time.Millisecond {
		t.Fatalf("monotonic reading went %v then %v", a, b)
	}
	if other := Monotonic()(); other > time.Second {
		t.Fatalf("a new reading starts near zero, got %v", other)
	}
}
