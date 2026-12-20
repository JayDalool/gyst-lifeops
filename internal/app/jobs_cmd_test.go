package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/services"
)

// GYST-200 J1: `lifeops jobs adopt`.
func TestJobsAdopt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifeops.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(d, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	getenv := func(string) string { return "" }
	var out bytes.Buffer
	if err := RunJobs(&out, []string{"adopt", "-db", path}, getenv, time.Unix(1796020000, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "jobs.mark")); err != nil {
		t.Fatal("no mark file written")
	}
	// refused while a server holds the run lock; nothing changes
	lk, err := services.TryRunLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "jobs.mark"))
	if err := RunJobs(&out, []string{"adopt", "-db", path}, getenv, time.Unix(1796020100, 0)); err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("adopt while a server runs: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "jobs.mark"))
	if string(before) != string(after) {
		t.Fatal("a refused adopt rewrote the mark")
	}
	lk.Close()
	if err := RunJobs(&out, []string{"nope"}, getenv, time.Now()); err == nil {
		t.Fatal("bad subcommand accepted")
	}
}

func TestJobsAdoptNeedsTheMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	d, _ := db.Open(path)
	d.Close()
	if err := RunJobs(&bytes.Buffer{}, []string{"adopt", "-db", path}, func(string) string { return "" }, time.Now()); err == nil {
		t.Fatal("adopt ran on a database without the jobs tables")
	}
}
