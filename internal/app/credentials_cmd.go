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
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
)

// `lifeops credentials list` and `lifeops credentials rotate <integration>`
// (GYST-201). Neither prints, logs or takes a secret: list shows names, states
// and dates, rotate re-seals each active credential of one integration under a
// new key file and deletes the old one.

func credentialsRequested(args []string) bool { return len(args) > 1 && args[1] == "credentials" }

func runCredentialsAndExit() {
	getenv, _ := config.OS()
	if err := RunCredentials(os.Stdout, os.Args[2:], config.DBPathFromEnv(getenv)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "credentials: %v\n", err)
		os.Exit(1)
	}
}

// RunCredentials runs the subcommand against the database at dbPath. The key
// folder is "credentials" beside it, as the server uses.
func RunCredentials(w io.Writer, args []string, dbPath string) error {
	if len(args) == 0 {
		return errors.New("usage: lifeops credentials list | rotate <integration>")
	}
	switch args[0] {
	case "list":
		return credentialsList(w, args[1:], dbPath)
	case "rotate":
		return credentialsRotate(w, args[1:], dbPath)
	}
	return fmt.Errorf("unknown subcommand %q (list, rotate)", args[0])
}

func credentialsList(w io.Writer, args []string, dbPath string) error {
	fs := flag.NewFlagSet("credentials list", flag.ContinueOnError)
	fs.SetOutput(w)
	dbFlag := fs.String("db", dbPath, "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	database, err := db.OpenReadOnly(*dbFlag)
	if err != nil {
		return errors.New("can't open the database")
	}
	defer database.Close()
	repo := repository.New(database)
	ctx := context.Background()
	gates, err := repo.ListGates(ctx)
	if err != nil {
		return errors.New("can't read the integrations (is the database migrated?)")
	}
	rows, err := repo.ListCredentials(ctx)
	if err != nil {
		return errors.New("can't read the credentials")
	}
	dir := filepath.Join(filepath.Dir(*dbFlag), "credentials")
	fmt.Fprintln(w, "integration   gate      marker  stored  newest key file")
	for _, g := range gates {
		marker := "no"
		if _, err := os.Lstat(filepath.Join(dir, g.Integration+".revoked")); err == nil {
			marker = "yes"
		}
		active, newest := 0, ""
		for _, r := range rows {
			if r.Integration == g.Integration && r.State == "active" {
				active++
				if r.CreatedAt > newest {
					newest = r.CreatedAt
				}
			}
		}
		fmt.Fprintf(w, "%-13s %-9s %-7s %-7d %s\n", g.Integration, g.State, marker, active, newest)
	}
	return nil
}

func credentialsRotate(w io.Writer, args []string, dbPath string) error {
	fs := flag.NewFlagSet("credentials rotate", flag.ContinueOnError)
	fs.SetOutput(w)
	dbFlag := fs.String("db", dbPath, "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: lifeops credentials rotate [-db path] <integration>")
	}
	name := fs.Arg(0)
	// The server holds this lock shared while it runs.
	release, err := sealbox.LockFile(filepath.Join(filepath.Dir(*dbFlag), "lifeops.serving.lock"), true)
	if err != nil {
		if errors.Is(err, sealbox.ErrLocked) {
			return errors.New("the server is running; stop it first (a rotation never runs beside it)")
		}
		return errors.New("can't take the rotation lock")
	}
	defer release()
	database, err := db.Open(*dbFlag)
	if err != nil {
		return errors.New("can't open the database")
	}
	defer database.Close()
	repo := repository.New(database)
	store := &services.CredentialStore{Repo: repo, Dir: filepath.Join(filepath.Dir(*dbFlag), "credentials"),
		Now: func() time.Time { return clock.System().Now() }}
	// Every rotation passes the same gate a request does: a revoked integration
	// (marker or row) is never re-sealed.
	gate, err := services.NewIntegrations(repo, store, name)
	if err != nil {
		return fmt.Errorf("%q is not an integration with a gate", name)
	}
	ctx := context.Background()
	if err := gate.Allowed(ctx, name); err != nil {
		return fmt.Errorf("%s is switched off or revoked; nothing rotated", name)
	}
	rows, err := repo.ListCredentials(ctx)
	if err != nil {
		return errors.New("can't read the credentials")
	}
	n := 0
	for _, r := range rows {
		if r.Integration != name || r.State != "active" {
			continue
		}
		if err := store.Rotate(ctx, r.Integration, r.Kind, r.AccountRef); err != nil {
			return fmt.Errorf("rotating %s stopped after %d: %v", name, n, err)
		}
		n++
	}
	fmt.Fprintf(w, "rotated %d credential(s) of %s\n", n, name)
	return nil
}
