package assistant

import (
	"strings"
	"testing"
	"time"
)

// Finding 3 (GYST-256 review): the production clock is time.Now, whose readings
// carry a monotonic part. Sub of two such readings uses it and never sees a
// wall-clock jump, and a Go test cannot build a reading whose wall moved and
// whose monotonic part did not, so this checks the cause: the mark the prune
// keeps for the app clock is wall time only, so the interval taken from it is a
// wall interval, compared with the process clock's monotonic one.
func TestPruneMarkIsWallTimeOnly(t *testing.T) {
	s := &Service{Store: nopStore{}, Now: time.Now}
	if _, err := s.Prune(); err != nil {
		t.Fatal(err)
	}
	if !s.pruneMark.set || strings.Contains(s.pruneMark.wall.String(), "m=") {
		t.Fatalf("the app-clock mark keeps a monotonic reading: %v", s.pruneMark.wall)
	}
	if !strings.Contains(s.pruneMark.real.String(), "m=") {
		t.Fatal("the process-clock mark lost its monotonic reference")
	}
}

// nopStore is a Store whose prune finds nothing; the first look never calls it.
type nopStore struct{ Store }
