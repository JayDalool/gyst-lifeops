package app

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lifeops-tracker/internal/services"
)

// GYST-200 J2: no lane runs before the listener is bound, none in a
// subcommand, none when the port is taken, and a second server cannot start
// lanes beside the first.

func TestNewStartsNoJobLane(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "jobs.db"), "")
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Engine() != nil {
		t.Fatal("New started the job engine; only Start may, after the listener")
	}
	// the admin page reads this: closed, with its own reason, until Start has run
	if g := a.jobs.Gate(); g.Open || g.Reason != "not_started" {
		t.Fatalf("before Start the page gate is %+v", g)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg.DBPath), "jobs.mark")); err == nil {
		t.Fatal("New touched jobs.mark")
	}
}

func TestStartOpensSendsOnANewDatabaseAndCloseIsBounded(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "jobs.db"), "")
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.Engine() == nil || !a.Engine().Gate().Open || !a.jobs.Gate().Open {
		t.Fatalf("a new database must open sends: %+v", a.Engine())
	}
	t0 := time.Now()
	a.Close()
	if time.Since(t0) > 6*time.Second {
		t.Fatal("Close was not bounded by 5 s")
	}
}

// A filled database with no jobs.mark opens closed until adopt (C3); DB-only work still starts.
func TestStartClosesSendsWithoutMarkOnFilledDatabase(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "jobs.db"), "")
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	os.Remove(filepath.Join(filepath.Dir(cfg.DBPath), "jobs.mark"))
	b, err := New(cfg) // second start: the database exists, the file does not
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	g := b.Engine().Gate()
	if g.Open || g.Reason != services.ClosedNoFile {
		t.Fatalf("gate %+v, want closed no_file", g)
	}
}

// A port that is already taken starts no lane: listenStartServe fails before Start.
func TestPortInUseStartsNoLane(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "jobs.db"), "")
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	err = listenStartServe(a, &http.Server{Addr: taken.Addr().String()})
	if err == nil {
		t.Fatal("serving on a taken port worked")
	}
	if a.Engine() != nil {
		t.Fatal("a lane started although the port was not ours")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg.DBPath), "jobs.mark")); err == nil {
		t.Fatal("jobs.mark was made before the port was ours")
	}
}

// A second server on the same data folder cannot start lanes.
func TestSecondServerStartsNoLane(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "jobs.db"), "")
	a, _ := New(cfg)
	defer a.Close()
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.Engine() != nil {
		t.Fatal("a second server started its lanes")
	}
}
