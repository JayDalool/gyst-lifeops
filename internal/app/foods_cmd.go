package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/foodimport"
	"lifeops-tracker/internal/repository"
)

// foodsRequested reports whether the process was invoked as `lifeops foods`.
// Only the first argument counts, as for backup.
func foodsRequested(args []string) bool {
	return len(args) > 1 && args[1] == "foods"
}

// RunFoods implements `lifeops foods import` (GYST-194):
//
//	lifeops foods import -source usda_fdc_foundation -file /tmp/FoodData_Central_foundation_food_json_2026-10-29.zip
//	lifeops foods import -source cnf -file /tmp/cnf_fcen_all-files-data_2026.zip -apply
//
// It is a dry run unless -apply is given: the database is then opened read-only
// and nothing is written. -apply never runs migrations; a database without the
// diary migration is refused.
func RunFoods(w io.Writer, args []string, getenv func(string) string, now time.Time) error {
	return runFoods(w, args, getenv, now, foodimport.Lookup)
}

// runFoods takes the source lookup so tests can pin a small fixture of their
// own instead of the real multi-megabyte files.
func runFoods(w io.Writer, args []string, getenv func(string) string, now time.Time, lookup func(string) (foodimport.Source, bool)) error {
	if len(args) == 0 || args[0] != "import" {
		return errors.New("usage: lifeops foods import -source <" + strings.Join(foodimport.Keys(), "|") + "> -file <zip> [-db path] [-apply]")
	}
	fs := flag.NewFlagSet("foods import", flag.ContinueOnError)
	fs.SetOutput(w)
	source := fs.String("source", "", "pinned source: "+strings.Join(foodimport.Keys(), ", "))
	file := fs.String("file", "", "the downloaded zip (its sha256 must match the pin in docs/DATA_SOURCES.md)")
	dbPath := fs.String("db", config.DBPathFromEnv(getenv), "SQLite database path")
	apply := fs.Bool("apply", false, "write the foods; without it nothing is written")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	src, ok := lookup(*source)
	if !ok {
		return fmt.Errorf("unknown -source %q (choose one of: %s)", *source, strings.Join(foodimport.Keys(), ", "))
	}
	if *file == "" {
		return errors.New("-file is required")
	}

	var database interface {
		io.Closer
	}
	var repo *repository.Repository
	if *apply {
		d, err := db.Open(*dbPath)
		if err != nil {
			return err
		}
		database, repo = d, repository.New(d)
	} else {
		d, err := db.OpenReadOnly(*dbPath)
		if err != nil {
			return err
		}
		database, repo = d, repository.New(d)
	}
	defer database.Close()

	res, err := foodimport.Run(context.Background(), repo, foodimport.Options{Source: src, File: *file, Apply: *apply, At: clock.FormatInstant(now)})
	mode := "DRY RUN (nothing written; add -apply to write)"
	if *apply {
		mode = "APPLY"
	}
	fmt.Fprintf(w, "source:          %s\n", src.Key)
	fmt.Fprintf(w, "dataset_version: %s\n", src.DatasetVersion)
	fmt.Fprintf(w, "mode:            %s\n", mode)
	if err != nil {
		if errors.Is(err, foodimport.ErrHashMismatch) {
			fmt.Fprintln(w, "sha256:          MISMATCH")
		}
		return err
	}
	fmt.Fprintf(w, "sha256:          ok\n")
	fmt.Fprintf(w, "read:            %d\n", res.Read)
	fmt.Fprintf(w, "inserted:        %d\n", res.Inserted)
	fmt.Fprintf(w, "superseded:      %d\n", res.Versioned)
	fmt.Fprintf(w, "unchanged:       %d\n", res.Unchanged)
	fmt.Fprintf(w, "archived:        %d\n", res.Archived)
	fmt.Fprintf(w, "skipped:         %d\n", res.SkippedTotal())
	for _, reason := range res.SkipReasons() {
		fmt.Fprintf(w, "  %-28s %d\n", reason, res.Skipped[reason])
	}
	fmt.Fprintf(w, "name_shortened:  %d\n", res.NameShortened)
	return nil
}

func runFoodsAndExit() {
	getenv, _ := config.OS()
	//gyst:instant import run stamp (superseded_at, created_at, archived_at), not a calendar day
	err := RunFoods(os.Stdout, os.Args[2:], getenv, time.Now())
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return
	default:
		fmt.Fprintf(os.Stderr, "foods: %v\n", err)
		os.Exit(1)
	}
}
