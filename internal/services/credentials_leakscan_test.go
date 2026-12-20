package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/sealbox"
)

// GYST-201 S1 (c2): run the leak scan over every sink the store writes to
// while it connects, refreshes, rotates, fails and revokes. The planted values
// are the scanner's fictional list, not the store's own test strings.

func TestLeakScanOverEverySinkOfTheStore(t *testing.T) {
	planted := leakscan.Planted()
	refresh := planted[1].Value // oauth_refresh
	next := planted[1].Value + "-next"

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e := newCredEnv(t)
	ctx := context.Background()
	acct, err := NewAccountRef()
	if err != nil {
		t.Fatal(err)
	}
	var errTexts []string
	note := func(err error) {
		if err != nil {
			errTexts = append(errTexts, err.Error())
		}
	}
	note(e.store.Store(ctx, StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh,
		Account: acct, ScopeProfile: "google_calendar.read", Secret: sealbox.NewSecret([]byte(refresh))}))
	o, err := e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
	note(err)
	// Printing a Secret through every formatter is the commonest leak.
	errTexts = append(errTexts, sprintAll(o.Secret)...)
	note(e.store.CommitRefresh(ctx, o, sealbox.NewSecret([]byte(next))))
	// A failing path: wrong account, then a revoked gate.
	_, err = e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, "no-such-account")
	note(err)
	if _, err := e.repo.SetGateState(ctx, "google_calendar", "off", "2026-12-19T10:00:00Z"); err == nil {
		_, err = e.store.Open(ctx, "google_calendar", CredentialKindOAuthRefresh, acct)
		note(err)
	}

	// Sinks: logs, error texts, audit rows, every database file, a VACUUM
	// backup, and the folder listing (file names).
	e.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	bak := filepath.Join(e.dbDir, "bak2.db")
	if _, err := e.db.Exec(`VACUUM INTO ?`, bak); err != nil {
		t.Fatal(err)
	}
	// The key file's own bytes are a class too: they must not be in any sink
	// except the key file itself.
	var keyBytes []byte
	for _, n := range keyNames(t, e.dir) {
		if filepath.Ext(n) == ".key" {
			keyBytes, _ = os.ReadFile(filepath.Join(e.dir, n))
		}
	}
	classes := []leakscan.Class{planted[1], {Name: "key_file_bytes", Value: string(keyBytes), Binary: true}}
	// The "-next" value shares its first 32 characters with the first, so one
	// class covers both; a second class makes the new value explicit.
	classes = append(classes, leakscan.Class{Name: "oauth_refresh_next", Value: next})
	s := leakscan.New(classes)

	sinks := map[string][]byte{"log": logs.Bytes()}
	var joined []byte
	for _, x := range errTexts {
		joined = append(joined, x...)
		joined = append(joined, '\n')
	}
	sinks["errors"] = joined
	var audits []byte
	for _, a := range e.audit {
		audits = append(audits, a...)
		audits = append(audits, '\n')
	}
	sinks["audit"] = audits
	files, _ := filepath.Glob(filepath.Join(e.dbDir, "c.db*"))
	files = append(files, bak)
	for _, p := range files {
		raw, _ := os.ReadFile(p)
		sinks["db:"+filepath.Base(p)] = raw
	}
	var names []byte
	for _, n := range keyNames(t, e.dir) {
		names = append(names, n...)
	}
	sinks["names"] = names

	for name, data := range sinks {
		if len(data) == 0 && name != "log" {
			t.Fatalf("sink %s is empty: the scan would prove nothing", name)
		}
		for _, f := range s.Scan(name, data) {
			t.Errorf("%s", f.String())
		}
		for _, f := range leakscan.ShapeFindings(name, data) {
			t.Errorf("%s", f.String())
		}
	}
	// The scan must have teeth here: the same sinks with the value planted are caught.
	if len(s.Scan("db", append([]byte("x"), refresh...))) == 0 {
		t.Fatal("scanner is blind")
	}
	_ = errors.Is
}

func sprintAll(s sealbox.Secret) []string {
	return []string{
		fmtS("%v", s), fmtS("%+v", s), fmtS("%s", s), fmtS("%#v", s), fmtS("%q", s), fmtS("%x", s),
	}
}

func fmtS(f string, v any) string { return fmt.Sprintf(f, v) }
