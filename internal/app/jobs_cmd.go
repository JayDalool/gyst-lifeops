package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// jobsRequested reports whether the process was invoked as `lifeops jobs`.
func jobsRequested(args []string) bool {
	return len(args) > 1 && args[1] == "jobs"
}

// RunJobs implements `lifeops jobs adopt` (GYST-200 J1, tech review C1 and C3).
//
// Adopt is the one step Jay runs by hand, with the server stopped, when this
// data folder is the live one but data/jobs.mark does not say so: the first
// deploy of the job runner, a host move, a folder restore (docs/runbooks/restore.md).
// It writes a new mark id and file and holds every open effect job as for a
// restore, so nothing sends twice. It never runs migrations and refuses while
// a server holds data/jobs.run.lock.
func RunJobs(w io.Writer, args []string, getenv func(string) string, now time.Time) error {
	if len(args) == 0 || args[0] != "adopt" {
		return errors.New("usage: lifeops jobs adopt [-db path]  (server stopped)")
	}
	fs := flag.NewFlagSet("jobs adopt", flag.ContinueOnError)
	fs.SetOutput(w)
	dbPath := fs.String("db", config.DBPathFromEnv(getenv), "SQLite database path")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	d, err := db.Open(*dbPath)
	if err != nil {
		return err
	}
	defer d.Close()
	var tables int
	if err := d.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'job_state'`).Scan(&tables); err != nil || tables != 1 {
		return errors.New("the jobs migration has not run on this database: start the server once, stop it, then adopt")
	}
	dir := filepath.Dir(*dbPath)
	if err := services.Adopt(context.Background(), repository.New(d), dir, now); err != nil {
		return err
	}
	fmt.Fprintln(w, "jobs: adopted. Start the server; open effect jobs are listed as held or unknown on /settings/jobs.")
	return nil
}

func runJobsAndExit() {
	getenv, _ := config.OS()
	if err := RunJobs(os.Stdout, os.Args[2:], getenv, clock.System().Now()); err != nil {
		fmt.Fprintln(os.Stderr, "jobs:", err)
		os.Exit(1)
	}
}
