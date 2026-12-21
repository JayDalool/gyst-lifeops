package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
)

// GYST-201 CLI. Made-up values only; a temp database, never a live one.

const cliSecret = "fictional-refresh-ASDFGHJKL-cli-0001"

func cliDB(t *testing.T) (dbPath string, store *services.CredentialStore, repo *repository.Repository, closeDB func()) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "lifeops.db")
	d, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(d, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	repo = repository.New(d)
	store = &services.CredentialStore{Repo: repo, Dir: filepath.Join(dir, "credentials"),
		Now: func() time.Time { return time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC) }}
	return dbPath, store, repo, func() { d.Close() }
}

func connectOne(t *testing.T, store *services.CredentialStore, integration string) {
	t.Helper()
	acct, _ := services.NewAccountRef()
	if err := store.Store(context.Background(), services.StoreInput{Integration: integration, Kind: services.CredentialKindOAuthRefresh,
		Account: acct, ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(cliSecret))}); err != nil {
		t.Fatal(err)
	}
}

func keyFiles(t *testing.T, dir string) []string {
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".key") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestCredentialsListShowsStatesAndNoSecret(t *testing.T) {
	dbPath, store, _, closeDB := cliDB(t)
	connectOne(t, store, "google_calendar")
	closeDB()
	var out bytes.Buffer
	if err := RunCredentials(&out, []string{"list", "-db", dbPath}, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "google_calendar") || !strings.Contains(out.String(), "on") {
		t.Fatalf("list output: %q", out.String())
	}
	for _, f := range leakscan.New(leakscan.Planted()).Scan("cli", out.Bytes()) {
		t.Errorf("%s", f.String())
	}
	// list writes nothing: the key folder is as it was.
	if len(keyFiles(t, filepath.Join(filepath.Dir(dbPath), "credentials"))) != 1 {
		t.Fatal("list changed the key folder")
	}
}

func TestCredentialsRotateMovesTheKeyAndKeepsTheSecret(t *testing.T) {
	dbPath, store, repo, closeDB := cliDB(t)
	connectOne(t, store, "google_calendar")
	dir := filepath.Join(filepath.Dir(dbPath), "credentials")
	before := keyFiles(t, dir)
	closeDB()
	var out bytes.Buffer
	if err := RunCredentials(&out, []string{"rotate", "-db", dbPath, "google_calendar"}, ""); err != nil {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(out.String(), "rotated 1") {
		t.Fatalf("output %q", out.String())
	}
	after := keyFiles(t, dir)
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("key files %v -> %v", before, after)
	}
	d, _ := db.Open(dbPath)
	defer d.Close()
	repo = repository.New(d)
	store.Repo = repo
	rows, _ := repo.ListCredentials(context.Background())
	o, err := store.Open(context.Background(), "google_calendar", services.CredentialKindOAuthRefresh, rows[0].AccountRef)
	if err != nil || string(o.Secret.Reveal()) != cliSecret || o.Row.Generation != 2 {
		t.Fatalf("after rotate: %v gen %d", err, o.Row.Generation)
	}
	for _, f := range leakscan.New(leakscan.Planted()).Scan("cli", out.Bytes()) {
		t.Errorf("%s", f.String())
	}
}

func TestCredentialsRotateRefusesBesideAServerAndOnARevokedIntegration(t *testing.T) {
	dbPath, store, repo, closeDB := cliDB(t)
	connectOne(t, store, "google_calendar")
	dir := filepath.Join(filepath.Dir(dbPath), "credentials")
	before := keyFiles(t, dir)
	// The server's shared lock.
	release, err := sealbox.LockFile(filepath.Join(filepath.Dir(dbPath), "lifeops.serving.lock"), false)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunCredentials(&out, []string{"rotate", "-db", dbPath, "google_calendar"}, ""); err == nil || !strings.Contains(err.Error(), "server is running") {
		t.Fatalf("beside a server: %v", err)
	}
	release()
	if got := keyFiles(t, dir); len(got) != 1 || got[0] != before[0] {
		t.Fatal("a refused rotation changed the key folder")
	}
	// A revoked integration is never re-sealed.
	if _, err := repo.SetGateState(context.Background(), "google_calendar", "revoked", "2026-12-19T00:01:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	closeDB()
	if err := RunCredentials(&out, []string{"rotate", "-db", dbPath, "google_calendar"}, ""); err == nil {
		t.Fatal("rotated a revoked integration")
	}
	// An unknown name and a bad subcommand.
	if err := RunCredentials(&out, []string{"rotate", "-db", dbPath, "no_such"}, ""); err == nil {
		t.Fatal("unknown integration accepted")
	}
	if err := RunCredentials(&out, []string{"explode"}, ""); err == nil {
		t.Fatal("unknown subcommand accepted")
	}
}

// GYST-290: a client secret row (its own table) is covered by the same CLI
// list and rotate, and neither prints the secret.
func TestCredentialsListAndRotateCoverAClientSecret(t *testing.T) {
	dbPath, store, _, closeDB := cliDB(t)
	clientSecret := leakscan.Planted()[10].Value
	if err := store.Store(context.Background(), services.StoreInput{Integration: "google_calendar_client",
		Kind: services.CredentialKindOAuthClient, ScopeProfile: services.OAuthClientScope, Secret: sealbox.NewSecret([]byte(clientSecret))}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(filepath.Dir(dbPath), "credentials")
	before := keyFiles(t, dir)
	closeDB()
	var out bytes.Buffer
	if err := RunCredentials(&out, []string{"list", "-db", dbPath}, ""); err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(l, "google_calendar_client") {
			line = l
		}
	}
	if line == "" || !strings.Contains(line, " 1 ") {
		t.Fatalf("list lacks the client secret: %q", out.String())
	}
	out.Reset()
	if err := RunCredentials(&out, []string{"rotate", "-db", dbPath, "google_calendar_client"}, ""); err != nil || !strings.Contains(out.String(), "rotated 1") {
		t.Fatalf("rotate: %v %q", err, out.String())
	}
	after := keyFiles(t, dir)
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("key files %v -> %v", before, after)
	}
	d, _ := db.Open(dbPath)
	defer d.Close()
	store.Repo = repository.New(d)
	o, err := store.Open(context.Background(), "google_calendar_client", services.CredentialKindOAuthClient, "")
	if err != nil || string(o.Secret.Reveal()) != clientSecret || o.Row.Generation != 2 {
		t.Fatalf("after rotate: %v gen %d", err, o.Row.Generation)
	}
	for _, f := range leakscan.New(leakscan.Planted()).Scan("cli", out.Bytes()) {
		t.Errorf("%s", f.String())
	}
}
