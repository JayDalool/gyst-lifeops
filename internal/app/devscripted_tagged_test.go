//go:build devscripted

package app

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/handlers"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/spendmeter"
)

type countingDefault struct{ n atomic.Int64 }

func (c *countingDefault) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("test: the default transport must not be used")
}

// GYST-339 plan review condition 2: with the switch on, the shared meter (the
// Coach and the meal-photo path ride on it) refuses every send in process, and
// nothing reaches the default transport.
func TestScriptedBuildSharedMeterRefusesEveryAISend(t *testing.T) {
	counting := &countingDefault{}
	old := http.DefaultTransport
	http.DefaultTransport = counting
	defer func() { http.DefaultTransport = old }()

	database, err := db.Open(filepath.Join(t.TempDir(), "gyst.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := db.Migrate(database, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	ledger := spendmeter.NewLedger(database, clock.System())
	shared := &spendmeter.Meter{Ledger: ledger}
	if err := wireDevScripted(Config{DevScripted: "1"}, &handlers.Handler{}, shared, ledger, nil, nil); err != nil {
		t.Fatal(err)
	}

	coach := healthcoach.NewAnthropic("fictional-test-credential", "", shared)
	if _, err := coach.Respond(context.Background(), healthcoach.Request{System: "s", History: []healthcoach.Message{{Role: "user", Text: "hello"}}}); err == nil {
		t.Fatal("a Coach chat was sent")
	}
	if _, err := coach.AnalyzeFoodPhoto(context.Background(), []byte("\xff\xd8\xff\xe0 not a real photo")); err == nil {
		t.Fatal("a meal photo was sent")
	}
	if counting.n.Load() != 0 {
		t.Fatalf("http.DefaultTransport was used %d times", counting.n.Load())
	}
}

// With the switch unset a scripted build changes nothing: the shared meter is
// left as it was.
func TestScriptedBuildWithSwitchUnsetLeavesTheMeterAlone(t *testing.T) {
	shared := &spendmeter.Meter{}
	if err := wireDevScripted(Config{}, &handlers.Handler{}, shared, nil, nil, nil); err != nil || shared.Next != nil {
		t.Fatalf("err %v, Next %v", err, shared.Next)
	}
}

func TestScriptedBuildRefusesAValueOtherThanOne(t *testing.T) {
	cfg := Config{DBPath: filepath.Join(t.TempDir(), "gyst.db"), DevScripted: "true"}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), config.DevScriptedEnv) {
		t.Fatalf("err = %v", err)
	}
}
