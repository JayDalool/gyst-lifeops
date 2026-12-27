package services

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// GYST-201 K1. Every secret below is made up.

const (
	fakeRefresh  = "fictional-refresh-ABCDEFGH-0001"
	fakeRefresh2 = "fictional-refresh-ZYXWVUTS-0002"
)

type credEnv struct {
	store *CredentialStore
	repo  *repository.Repository
	db    *sql.DB
	dbDir string
	dir   string
	audit []string
}

// drop closes the database and deletes the folder now: a 200-round loop must
// not keep 200 copies of a migrated database until the test ends.
func (e *credEnv) drop() {
	e.db.Close()
	os.RemoveAll(e.dbDir)
}

// credTemplate holds one migrated database in memory: migrating all files per
// test is what makes the 200-round race slow under -race, and a template file
// left in /tmp would leak. The first test builds it in its own temp folder.
var (
	credTemplateBytes []byte
	credTemplateMu    sync.Mutex // parallel tests all reach the first build
)

func credTemplate(t *testing.T) []byte {
	t.Helper()
	credTemplateMu.Lock()
	defer credTemplateMu.Unlock()
	if credTemplateBytes == nil {
		p := filepath.Join(t.TempDir(), "t.db")
		d, err := db.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Migrate(d, "../../migrations"); err != nil {
			t.Fatal(err)
		}
		d.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		d.Close()
		if credTemplateBytes, err = os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
	}
	return credTemplateBytes
}

func newCredEnv(t *testing.T) *credEnv {
	t.Helper()
	tmpl := credTemplate(t)
	dbDir, err := os.MkdirTemp("", "credenv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "c.db"), tmpl, 0o600); err != nil {
		os.RemoveAll(dbDir)
		t.Fatal(err)
	}
	d, err := db.Open(filepath.Join(dbDir, "c.db"))
	if err != nil {
		os.RemoveAll(dbDir)
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close(); os.RemoveAll(dbDir) })
	e := &credEnv{db: d, repo: repository.New(d), dbDir: dbDir, dir: filepath.Join(dbDir, "credentials")}
	e.store = &CredentialStore{Repo: e.repo, Dir: e.dir, Now: func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) },
		Audit: func(_ context.Context, action, target string) { e.audit = append(e.audit, action+" "+target) }}
	return e
}

func connect(t *testing.T, e *credEnv, secret string) (account string) {
	t.Helper()
	account, err := NewAccountRef()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.Store(context.Background(), StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh,
		Account: account, ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(secret))}); err != nil {
		t.Fatal(err)
	}
	return account
}

func keyNames(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestStoreOpenRoundTripAndNothingInTheDatabase(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	e := newCredEnv(t)
	acct := connect(t, e, fakeRefresh)
	ctx := context.Background()
	o, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	if err != nil || string(o.Secret.Reveal()) != fakeRefresh {
		t.Fatalf("open: %v", err)
	}
	if o.Row.Generation != 1 || o.Row.Epoch != 1 {
		t.Fatalf("row %+v", o.Row)
	}
	names := keyNames(t, e.dir)
	if len(names) != 1 || names[0] != "google_calendar."+o.Row.KeyID+".key" {
		t.Fatalf("key files %v", names)
	}
	fi, _ := os.Stat(filepath.Join(e.dir, names[0]))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode().Perm())
	}
	if di, _ := os.Stat(e.dir); di.Mode().Perm() != 0o700 {
		t.Fatalf("folder mode %v", di.Mode().Perm())
	}
	// c1 at rest: no secret and no key byte in the database, its WAL or a backup.
	key, _ := os.ReadFile(filepath.Join(e.dir, names[0]))
	e.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	bak := filepath.Join(e.dbDir, "bak.db")
	if _, err := e.db.Exec(`VACUUM INTO ?`, bak); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(e.dbDir, "c.db*"))
	matches = append(matches, bak)
	for _, p := range matches {
		raw, _ := os.ReadFile(p)
		if bytes.Contains(raw, []byte(fakeRefresh)) || bytes.Contains(raw, key) {
			t.Fatalf("%s holds a secret or key", filepath.Base(p))
		}
	}
	if len(e.audit) != 1 || e.audit[0] != "credential.created credential:google_calendar" {
		t.Fatalf("audit %v", e.audit)
	}
}

func TestStoreRefusesBadInputAndRevokedGate(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	ctx := context.Background()
	acct, _ := NewAccountRef()
	good := StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct, ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(fakeRefresh))}
	for name, mut := range map[string]func(*StoreInput){
		"app password kind": func(i *StoreInput) { i.Kind = "app_password" },
		"server token kind": func(i *StoreInput) { i.Kind = "api_token" },
		"address account":   func(i *StoreInput) { i.Account = "a@example.test" },
		"refresh no acct":   func(i *StoreInput) { i.Account = "" },
		"bad integration":   func(i *StoreInput) { i.Integration = "Google/Calendar" },
		"empty secret":      func(i *StoreInput) { i.Secret = sealbox.NewSecret(nil) },
		"bad scope":         func(i *StoreInput) { i.ScopeProfile = "a b" },
	} {
		in := good
		mut(&in)
		if err := e.store.Store(ctx, in); !errors.Is(err, ErrCredentialInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := len(keyNames(t, e.dir)); n != 0 {
		t.Fatalf("%d key files after refusals", n)
	}
	if err := e.store.Store(ctx, good); err != nil {
		t.Fatal(err)
	}
	if _, err := e.repo.SetGateState(ctx, "google_calendar", "revoked", "2026-12-01T00:01:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	acct2, _ := NewAccountRef()
	good.Account = acct2
	before := keyNames(t, e.dir)
	if err := e.store.Store(ctx, good); !errors.Is(err, ErrIntegrationOff) {
		t.Fatalf("revoked gate: %v", err)
	}
	if len(keyNames(t, e.dir)) != len(before) {
		t.Fatal("a key file was made while the gate was revoked")
	}
}

func TestOpenFailsClosedAndNeverMakesAKey(t *testing.T) {
	t.Parallel()
	cases := map[string]func(e *credEnv, path string){
		"missing":     func(e *credEnv, p string) { os.Remove(p) },
		"short":       func(e *credEnv, p string) { os.WriteFile(p, make([]byte, 31), 0o600) },
		"long":        func(e *credEnv, p string) { os.WriteFile(p, make([]byte, 33), 0o600) },
		"loose":       func(e *credEnv, p string) { os.Chmod(p, 0o640) },
		"symlink":     func(e *credEnv, p string) { os.Rename(p, p+".real"); os.Symlink(p+".real", p) },
		"wrong":       func(e *credEnv, p string) { os.WriteFile(p, bytes.Repeat([]byte{9}, 32), 0o600) },
		"folder 0755": func(e *credEnv, p string) { os.Chmod(e.dir, 0o755) },
	}
	for name, mutate := range cases {
		e := newCredEnv(t)
		acct := connect(t, e, fakeRefresh)
		o, _ := e.store.Open(context.Background(), "google_calendar", CredentialKindOAuthRefresh, acct)
		p := filepath.Join(e.dir, "google_calendar."+o.Row.KeyID+".key")
		mutate(e, p)
		before := len(keyNames(t, e.dir))
		_, err := e.store.Open(context.Background(), "google_calendar", CredentialKindOAuthRefresh, acct)
		if !errors.Is(err, ErrConnectAgain) {
			t.Errorf("%s: %v", name, err)
		}
		if name == "folder 0755" {
			os.Chmod(e.dir, 0o700)
		}
		if len(keyNames(t, e.dir)) > before {
			t.Errorf("%s: a new key file appeared", name)
		}
	}
	// A changed blob in the row.
	e := newCredEnv(t)
	acct := connect(t, e, fakeRefresh)
	if _, err := e.db.Exec(`DROP TRIGGER credential_generation`); err != nil {
		t.Fatal(err)
	}
	e.db.Exec(`UPDATE integration_credentials SET ciphertext = randomblob(40)`)
	if _, err := e.store.Open(context.Background(), "google_calendar", CredentialKindOAuthRefresh, acct); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("changed blob: %v", err)
	}
}

func TestReconnectDeletesTheOldKeyAndRefreshKeepsTheKey(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	ctx := context.Background()
	acct := connect(t, e, fakeRefresh)
	o1, _ := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)

	// Refresh: generation +1, same key file, new value readable.
	if err := e.store.CommitRefresh(ctx, o1, sealbox.NewSecret([]byte(fakeRefresh2))); err != nil {
		t.Fatal(err)
	}
	o2, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	if err != nil || string(o2.Secret.Reveal()) != fakeRefresh2 || o2.Row.Generation != 2 || o2.Row.KeyID != o1.Row.KeyID {
		t.Fatalf("after refresh: %v %+v", err, o2.Row)
	}
	// A stale writer (still holding generation 1) changes nothing.
	if err := e.store.CommitRefresh(ctx, o1, sealbox.NewSecret([]byte("fictional-stale-0000000000000"))); !errors.Is(err, repository.ErrCredentialConflict) {
		t.Fatalf("stale refresh: %v", err)
	}
	if o3, _ := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); string(o3.Secret.Reveal()) != fakeRefresh2 {
		t.Fatal("a stale refresh changed the value")
	}

	// Reconnect: a new row and key, the old key file gone, one file left.
	if err := e.store.Store(ctx, StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct,
		ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte("fictional-refresh-RECONNECT-3"))}); err != nil {
		t.Fatal(err)
	}
	o4, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	if err != nil || o4.Row.KeyID == o1.Row.KeyID {
		t.Fatalf("reconnect: %v", err)
	}
	if n := keyNames(t, e.dir); len(n) != 1 || n[0] != "google_calendar."+o4.Row.KeyID+".key" {
		t.Fatalf("key files after reconnect: %v", n)
	}
}

func TestRotateMovesToANewKeyAndDeletesTheOld(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	ctx := context.Background()
	acct := connect(t, e, fakeRefresh)
	o1, _ := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	if err := e.store.Rotate(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); err != nil {
		t.Fatal(err)
	}
	o2, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	if err != nil || string(o2.Secret.Reveal()) != fakeRefresh || o2.Row.KeyID == o1.Row.KeyID || o2.Row.Generation != 2 {
		t.Fatalf("after rotate: %v %+v", err, o2.Row)
	}
	if n := keyNames(t, e.dir); len(n) != 1 || n[0] != "google_calendar."+o2.Row.KeyID+".key" {
		t.Fatalf("key files %v", n)
	}
	if e.audit[len(e.audit)-1] != "credential.rotated credential:google_calendar" {
		t.Fatalf("audit %v", e.audit)
	}
}

// Plan review C1: a backup taken before the revoke, restored after it, must not
// open, even when it is restored over a later connect.
func TestRestoreAfterRevokeCannotOpen(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	ctx := context.Background()
	acct := connect(t, e, fakeRefresh)
	bak := filepath.Join(e.dbDir, "before-revoke.db")
	if _, err := e.db.Exec(`VACUUM INTO ?`, bak); err != nil {
		t.Fatal(err)
	}
	if _, err := e.repo.SetGateState(ctx, "google_calendar", "revoked", "2026-12-01T00:01:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("after revoke: %v", err)
	}
	n, err := e.store.RemoveKeyFilesOf("google_calendar")
	if err != nil || n != 1 {
		t.Fatalf("remove: %d %v", n, err)
	}
	if len(keyNames(t, e.dir)) != 0 {
		t.Fatal("key files left")
	}
	// Restore the old database next to the (now empty) key folder.
	rd, err := db.Open(bak)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	restored := &CredentialStore{Repo: repository.New(rd), Dir: e.dir, Now: e.store.Now}
	before := len(keyNames(t, e.dir))
	if _, err := restored.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("restored row opened: %v", err)
	}
	if len(keyNames(t, e.dir)) != before {
		t.Fatal("a key appeared for the restored row")
	}
	// The other flow: an earlier backup, a later connect, a revoke by name only.
	if got, _ := restored.KeyFilesOf("google_calendar"); len(got) != 0 {
		t.Fatalf("leftover %v", got)
	}
}

func TestRemoveKeyFilesOfIsByNameAndTouchesNothingElse(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	connect(t, e, fakeRefresh)
	if err := os.WriteFile(filepath.Join(e.dir, "google_calendar."+strings.Repeat("9", 32)+".key"), make([]byte, 32), 0o600); err != nil {
		t.Fatal(err) // a file no row names
	}
	other := filepath.Join(e.dir, "ms_calendar."+strings.Repeat("8", 32)+".key")
	os.WriteFile(other, make([]byte, 32), 0o600)
	note := filepath.Join(e.dir, "README.txt")
	os.WriteFile(note, []byte("x"), 0o600)
	n, err := e.store.RemoveKeyFilesOf("google_calendar")
	if err != nil || n != 2 {
		t.Fatalf("removed %d %v", n, err)
	}
	for _, p := range []string{other, note} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was touched", filepath.Base(p))
		}
	}
	if _, err := e.store.RemoveKeyFilesOf("../x"); !errors.Is(err, ErrCredentialInvalid) {
		t.Fatalf("bad name: %v", err)
	}
}

func TestSweepDeletesRevokedListsOrphansAndMissing(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	ctx := context.Background()
	a1 := connect(t, e, fakeRefresh)
	o1, _ := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, a1)
	// An orphan: no row names it.
	orphan := filepath.Join(e.dir, "google_calendar."+strings.Repeat("7", 32)+".key")
	os.WriteFile(orphan, make([]byte, 32), 0o600)
	rep, err := e.store.Sweep(ctx)
	if err != nil || len(rep.Orphans) != 1 || len(rep.Deleted) != 0 || len(rep.Missing) != 0 {
		t.Fatalf("sweep 1: %+v %v", rep, err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatal("an orphan was deleted")
	}
	// A revoked row's file (put back by hand, as a restore might) is deleted.
	e.repo.SetGateState(ctx, "google_calendar", "revoked", "2026-12-01T00:01:00.000000000Z")
	rep, _ = e.store.Sweep(ctx)
	if len(rep.Deleted) != 1 || rep.Deleted[0].KeyID != o1.Row.KeyID {
		t.Fatalf("sweep 2: %+v", rep)
	}
	// A live row with no file is listed as missing, never recreated.
	e2 := newCredEnv(t)
	a2 := connect(t, e2, fakeRefresh)
	o, _ := e2.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, a2)
	os.Remove(filepath.Join(e2.dir, "google_calendar."+o.Row.KeyID+".key"))
	rep, _ = e2.store.Sweep(ctx)
	if len(rep.Missing) != 1 || len(keyNames(t, e2.dir)) != 0 {
		t.Fatalf("sweep 3: %+v", rep)
	}
}

// Refresh against revoke, 200 rounds. After every round no secret is alive: a
// revoke always wins, so the row ends revoked with no blob.
//
// The order is fixed by construction, not by timing (GYST-297): a round in three
// is forced refresh-then-revoke, a round in three forced revoke-then-refresh, and
// the rest race freely with a jittered start. The old test counted which order
// the scheduler happened to produce and failed when a loaded CI runner skewed it.
func TestRefreshRevokeRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	refreshFirst, revokeFirst, free := 0, 0, 0
	// 200 rounds in the non-race job; under -race each round costs about 0.12 s of
	// setup (24 s in all), and 60 still give 20 forced rounds of each order.
	rounds := 200
	if raceBuild {
		rounds = 60
	}
	for i := 0; i < rounds; i++ {
		e := newCredEnv(t)
		acct := connect(t, e, fakeRefresh)
		o, _ := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
		var wg sync.WaitGroup
		start := make(chan struct{})
		refreshDone, revokeDone := make(chan struct{}), make(chan struct{})
		var refreshErr error
		mode := i % 3 // 0: refresh first, 1: revoke first, 2: free race
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(refreshDone)
			<-start
			if mode == 1 {
				<-revokeDone
			} else if mode == 2 {
				time.Sleep(time.Duration(i%5) * 60 * time.Microsecond)
			}
			refreshErr = e.store.CommitRefresh(ctx, o, sealbox.NewSecret([]byte(fakeRefresh2)))
		}()
		go func() {
			defer wg.Done()
			defer close(revokeDone)
			<-start
			if mode == 0 {
				<-refreshDone
			} else if mode == 2 {
				time.Sleep(time.Duration(i%11) * 400 * time.Microsecond)
			}
			e.repo.SetGateState(ctx, "google_calendar", "revoked", "2026-12-01T00:01:00.000000000Z")
		}()
		close(start)
		wg.Wait()
		switch mode {
		case 0:
			refreshFirst++
			if refreshErr != nil {
				t.Fatalf("round %d: a refresh with no revoke yet failed: %v", i, refreshErr)
			}
		case 1:
			revokeFirst++
		default:
			free++
		}
		var alive int
		e.db.QueryRow(`SELECT count(*) FROM integration_credentials WHERE ciphertext IS NOT NULL OR nonce IS NOT NULL OR state <> 'revoked'`).Scan(&alive)
		if alive != 0 {
			t.Fatalf("round %d (mode %d): %d secrets alive after the revoke", i, mode, alive)
		}
		if refreshErr != nil && !errors.Is(refreshErr, repository.ErrCredentialConflict) && !errors.Is(refreshErr, ErrCredentialStore) {
			t.Fatalf("round %d: %v", i, refreshErr)
		}
		e.drop()
	}
	if refreshFirst < 10 || revokeFirst < 10 || free < 10 {
		t.Fatalf("an order was not covered: refresh first %d, revoke first %d, free %d", refreshFirst, revokeFirst, free)
	}
}

// twoStoreRounds: 30 in the non-race job, 10 under -race (each round is about 0.2 s raced).
var twoStoreRounds = func() int {
	if raceBuild {
		return 10
	}
	return 30
}()

// ---- crash points and two stores at once (GYST-201 K1) ----

type crashSignal struct{ point string }

// crashAt runs fn with a store that "dies" at point: the panic skips every
// cleanup after it, as a kill would. It reports whether the point was hit.
func crashAt(t *testing.T, s *CredentialStore, point string, fn func() error) (hit bool) {
	t.Helper()
	s.crashAt = func(p string) {
		if p == point {
			panic(crashSignal{p})
		}
	}
	defer func() {
		s.crashAt = nil
		if r := recover(); r != nil {
			if cs, ok := r.(crashSignal); ok && cs.point == point {
				hit = true
				return
			}
			panic(r)
		}
	}()
	_ = fn()
	return false
}

// restarted is a new store over the same database and folder: a process that
// started after the kill.
func (e *credEnv) restarted() *CredentialStore {
	return &CredentialStore{Repo: repository.New(e.db), Dir: e.dir, Now: e.store.Now}
}

func (e *credEnv) activeRows(t *testing.T) int {
	t.Helper()
	var n int
	e.db.QueryRow(`SELECT count(*) FROM integration_credentials WHERE state = 'active'`).Scan(&n)
	return n
}

func (e *credEnv) noPlaintextAnywhere(t *testing.T) {
	t.Helper()
	e.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	files, _ := filepath.Glob(filepath.Join(e.dbDir, "c.db*"))
	for _, p := range files {
		raw, _ := os.ReadFile(p)
		for _, v := range []string{fakeRefresh, fakeRefresh2} {
			if bytes.Contains(raw, []byte(v)) {
				t.Fatalf("%s holds a plaintext value", filepath.Base(p))
			}
		}
	}
}

func TestCrashPoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reconnect := func(e *credEnv, acct string) func() error {
		return func() error {
			return e.store.Store(ctx, StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct,
				ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(fakeRefresh2))})
		}
	}
	type crashCase struct {
		name, point string
		// op builds the operation to kill; setup has already connected fakeRefresh.
		op func(e *credEnv, acct string) func() error
		// open: the value a restarted store reads ("" = Connect again).
		open string
		// after Sweep: deleted and orphans counted.
		deleted, orphans int
	}
	cases := []crashCase{
		{"reconnect after key file", "store:keyfile", func(e *credEnv, a string) func() error { return reconnect(e, a) }, fakeRefresh, 0, 1},
		{"reconnect after sealing", "store:sealed", func(e *credEnv, a string) func() error { return reconnect(e, a) }, fakeRefresh, 0, 1},
		{"reconnect after commit, old key kept", "store:committed", func(e *credEnv, a string) func() error { return reconnect(e, a) }, fakeRefresh2, 1, 0},
		{"refresh before commit", "refresh:sealed", func(e *credEnv, a string) func() error {
			return func() error {
				o, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, a)
				if err != nil {
					return err
				}
				return e.store.CommitRefresh(ctx, o, sealbox.NewSecret([]byte(fakeRefresh2)))
			}
		}, fakeRefresh, 0, 0},
		{"refresh after commit", "refresh:committed", func(e *credEnv, a string) func() error {
			return func() error {
				o, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, a)
				if err != nil {
					return err
				}
				return e.store.CommitRefresh(ctx, o, sealbox.NewSecret([]byte(fakeRefresh2)))
			}
		}, fakeRefresh2, 0, 0},
		{"rotate after key file", "rotate:keyfile", func(e *credEnv, a string) func() error {
			return func() error { return e.store.Rotate(ctx, "google_calendar", CredentialKindOAuthRefresh, a) }
		}, fakeRefresh, 0, 1},
		{"rotate after sealing", "rotate:sealed", func(e *credEnv, a string) func() error {
			return func() error { return e.store.Rotate(ctx, "google_calendar", CredentialKindOAuthRefresh, a) }
		}, fakeRefresh, 0, 1},
		{"rotate after commit, old key kept", "rotate:committed", func(e *credEnv, a string) func() error {
			return func() error { return e.store.Rotate(ctx, "google_calendar", CredentialKindOAuthRefresh, a) }
		}, fakeRefresh, 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCredEnv(t)
			acct := connect(t, e, fakeRefresh)
			if !crashAt(t, e.store, c.point, c.op(e, acct)) {
				t.Fatalf("point %s was never hit", c.point)
			}
			e.noPlaintextAnywhere(t)
			if n := e.activeRows(t); n != 1 {
				t.Fatalf("%d active rows after the kill", n)
			}
			r := e.restarted()
			o, err := r.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
			if err != nil || string(o.Secret.Reveal()) != c.open {
				t.Fatalf("after restart: %q %v, want %q", func() string {
					if err != nil {
						return ""
					}
					return string(o.Secret.Reveal())
				}(), err, c.open)
			}
			rep, err := r.Sweep(ctx)
			if err != nil || len(rep.Deleted) != c.deleted || len(rep.Orphans) != c.orphans || len(rep.Missing) != 0 {
				t.Fatalf("sweep: %+v %v", rep, err)
			}
			// Still usable after the sweep: the live row's key was never touched.
			if _, err := r.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); err != nil {
				t.Fatalf("after sweep: %v", err)
			}
		})
	}

	// A first connect killed before its commit leaves no row and an orphan key;
	// the next connect works and the orphan is still only listed.
	for _, point := range []string{"store:keyfile", "store:sealed"} {
		t.Run("first connect "+point, func(t *testing.T) {
			e := newCredEnv(t)
			acct, _ := NewAccountRef()
			first := func() error {
				return e.store.Store(ctx, StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct,
					ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(fakeRefresh))})
			}
			if !crashAt(t, e.store, point, first) {
				t.Fatal("point not hit")
			}
			r := e.restarted()
			if _, err := r.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); !errors.Is(err, ErrConnectAgain) {
				t.Fatalf("no row yet: %v", err)
			}
			rep, _ := r.Sweep(ctx)
			if len(rep.Orphans) != 1 || len(rep.Deleted) != 0 {
				t.Fatalf("sweep: %+v", rep)
			}
			if err := r.Store(ctx, StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct,
				ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(fakeRefresh))}); err != nil {
				t.Fatal(err)
			}
			if o, err := r.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct); err != nil || string(o.Secret.Reveal()) != fakeRefresh {
				t.Fatalf("reconnect: %v", err)
			}
			if len(keyNames(t, e.dir)) != 2 {
				t.Fatalf("expected the orphan and the new key, got %v", keyNames(t, e.dir))
			}
			e.noPlaintextAnywhere(t)
		})
	}
}

// Two stores on two connection pools of one database file stand for two
// processes (plan: "two pools"). Their in-process mutexes are separate.
func (e *credEnv) second(t *testing.T) *CredentialStore {
	t.Helper()
	d, err := db.Open(filepath.Join(e.dbDir, "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return &CredentialStore{Repo: repository.New(d), Dir: e.dir, Now: e.store.Now}
}

func TestTwoStoresConnectAtOnceLeaveOneKeyAndOneRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for round := 0; round < twoStoreRounds; round++ {
		e := newCredEnv(t)
		other := e.second(t)
		acct, _ := NewAccountRef()
		in := func(v string) StoreInput {
			return StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct,
				ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(v))}
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2)
		for i, s := range []*CredentialStore{e.store, other} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = s.Store(ctx, in([]string{fakeRefresh, fakeRefresh2}[i]))
			}()
		}
		close(start)
		wg.Wait()
		if errs[0] != nil && errs[1] != nil {
			t.Fatalf("round %d: both failed: %v %v", round, errs[0], errs[1])
		}
		if n := e.activeRows(t); n != 1 {
			t.Fatalf("round %d: %d active rows", round, n)
		}
		o, err := e.restarted().Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		// Whatever the order, key files named by the live row: exactly one; a
		// loser's file is removed by the loser, or is a revoked row's (swept).
		if _, err := e.restarted().Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if n := keyNames(t, e.dir); len(n) != 1 || n[0] != "google_calendar."+o.Row.KeyID+".key" {
			t.Fatalf("round %d: key files %v", round, n)
		}
		e.drop()
	}
}

func TestTwoStoresRefreshAtOnceExactlyOneWins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for round := 0; round < twoStoreRounds; round++ {
		e := newCredEnv(t)
		other := e.second(t)
		acct := connect(t, e, fakeRefresh)
		o, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2)
		vals := []string{fakeRefresh2, "fictional-refresh-OTHER-0003-xxxx"}
		for i, s := range []*CredentialStore{e.store, other} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = s.CommitRefresh(ctx, o, sealbox.NewSecret([]byte(vals[i])))
			}()
		}
		close(start)
		wg.Wait()
		wins := 0
		winner := -1
		for i, err := range errs {
			switch {
			case err == nil:
				wins++
				winner = i
			case errors.Is(err, repository.ErrCredentialConflict):
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: %d writers won", round, wins)
		}
		got, err := e.restarted().Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
		if err != nil || string(got.Secret.Reveal()) != vals[winner] || got.Row.Generation != 2 {
			t.Fatalf("round %d: stored value is not the winner's: %v gen %d", round, err, got.Row.Generation)
		}
		e.drop()
	}
}

// K2 (K1 review LOW): a folder that can't be trusted is neither swept nor
// emptied by a revoke.
func TestSweepAndRemoveRefuseAnUntrustedFolder(t *testing.T) {
	t.Parallel()
	e := newCredEnv(t)
	ctx := context.Background()
	acct := connect(t, e, fakeRefresh)
	o, _ := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	e.repo.SetGateState(ctx, "google_calendar", "revoked", "2026-12-01T00:01:00.000000000Z")
	os.Chmod(e.dir, 0o755)
	defer os.Chmod(e.dir, 0o700)
	if _, err := e.store.Sweep(ctx); !errors.Is(err, ErrCredentialFolder) {
		t.Fatalf("sweep of a loose folder: %v", err)
	}
	if n, err := e.store.RemoveKeyFilesOf("google_calendar"); !errors.Is(err, ErrCredentialFolder) || n != 0 {
		t.Fatalf("remove in a loose folder: %d %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "google_calendar."+o.Row.KeyID+".key")); err != nil {
		t.Fatal("a key file was deleted from a loose folder")
	}
}
