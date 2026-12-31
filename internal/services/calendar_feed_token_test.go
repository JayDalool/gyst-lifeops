package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
)

// GYST-220. Every token here is made at run time by the code under test or by
// crypto/rand; none is a literal.

func feedWho() repository.AuditEvent {
	return repository.AuditEvent{ActorType: AuditActorHuman, ActorRef: "session:test", Ingress: AuditIngressTailnet, TargetRef: "settings:calendar_feed"}
}

func feedServiceAt(t *testing.T) (*Service, *sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lifeops.db")
	database := migratedDBAt(t, path)
	t.Cleanup(func() { database.Close() })
	return New(repository.New(database)), database, path
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// c1: the database holds the digest only; no value, file, WAL or backup copy
// holds the token.
func TestCalendarFeedStoresOnlyTheDigest(t *testing.T) {
	svc, database, path := feedServiceAt(t)
	token, change, err := svc.GenerateCalendarToken(context.Background(), feedWho())
	if err != nil || change != repository.CalendarFeedCreated {
		t.Fatalf("generate = %q, %v", change, err)
	}
	if len(token) != 64 {
		t.Fatalf("token length = %d, want 64", len(token))
	}
	digest, err := svc.Repo.GetSetting(calendarFeedDigestKey)
	if err != nil || !sha256Hex.MatchString(digest) || digest == token || digest != calendarFeedDigest(token) {
		t.Fatalf("stored digest is not the hex SHA-256 of the token (err %v)", err)
	}
	rows, err := database.Query(`SELECT setting_key, setting_value FROM app_settings`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(v, token) || strings.Contains(k, token) {
			t.Errorf("app_settings %q holds the token", k)
		}
	}
	rows.Close()
	if legacy, _ := svc.Repo.GetSetting(legacyCalendarTokenKey); legacy != "" {
		t.Error("a legacy calendar_token row was written")
	}

	backup := filepath.Join(t.TempDir(), "copy.db")
	if _, err := db.Backup(path, backup); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, path + "-wal", backup} {
		b, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(token)) {
			t.Errorf("%s holds the token", filepath.Base(file))
		}
	}
	// No audit column holds the token or its digest.
	assertFeedAuditClean(t, svc, token, digest)
}

func assertFeedAuditClean(t *testing.T, svc *Service, secrets ...string) {
	t.Helper()
	events, err := svc.Repo.RecentAuditEvents(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		all := e.At + e.ActorType + e.ActorRef + e.Ingress + e.Action + e.TargetRef + e.Outcome + e.Detail + e.RequestID
		for _, s := range secrets {
			if s != "" && strings.Contains(all, s) {
				t.Errorf("audit row %s holds a feed secret", e.Action)
			}
		}
	}
}

// ValidCalendarFeedToken: only the token whose digest is stored opens the feed.
// ConstantTimeCompare on equal-length digests is a code-review check (F4): its
// timing has no runtime test.
func TestValidCalendarFeedToken(t *testing.T) {
	svc, database, _ := feedServiceAt(t)
	random := func() string {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(b)
	}
	other := random()
	if svc.ValidCalendarFeedToken(other) || svc.ValidCalendarFeedToken("") {
		t.Fatal("a token opened the feed while none is set")
	}
	// c3: a legacy plaintext row alone opens no feed.
	if err := svc.Repo.SetSetting(legacyCalendarTokenKey, other); err != nil {
		t.Fatal(err)
	}
	if svc.ValidCalendarFeedToken(other) {
		t.Fatal("the legacy plaintext row opened the feed")
	}
	if on, _ := svc.CalendarFeedOn(); on {
		t.Fatal("a legacy row alone shows the feed as on")
	}
	token, _, err := svc.GenerateCalendarToken(context.Background(), feedWho())
	if err != nil {
		t.Fatal(err)
	}
	if !svc.ValidCalendarFeedToken(token) {
		t.Fatal("the new token does not open the feed")
	}
	for name, bad := range map[string]string{"empty": "", "other": other, "digest itself": calendarFeedDigest(token), "prefix": token[:63], "upper": strings.ToUpper(token)} {
		if svc.ValidCalendarFeedToken(bad) {
			t.Errorf("%s opened the feed", name)
		}
	}
	// A stored value that is not a 64-hex digest never matches.
	if _, err := database.Exec(`UPDATE app_settings SET setting_value = ? WHERE setting_key = ?`, calendarFeedDigest(token)[:32], calendarFeedDigestKey); err != nil {
		t.Fatal(err)
	}
	if svc.ValidCalendarFeedToken(token) {
		t.Error("a wrong-length stored digest matched")
	}
}

// c3: replace and revoke close the old token.
func TestCalendarFeedReplaceAndRevoke(t *testing.T) {
	svc, _, _ := feedServiceAt(t)
	ctx := context.Background()
	old, _, err := svc.GenerateCalendarToken(ctx, feedWho())
	if err != nil {
		t.Fatal(err)
	}
	next, change, err := svc.GenerateCalendarToken(ctx, feedWho())
	if err != nil || change != repository.CalendarFeedReplaced {
		t.Fatalf("replace = %q, %v", change, err)
	}
	if svc.ValidCalendarFeedToken(old) || !svc.ValidCalendarFeedToken(next) {
		t.Fatal("after replace: old must be closed and new open")
	}
	if change, err := svc.RevokeCalendarToken(ctx, feedWho()); err != nil || change != repository.CalendarFeedRevoked {
		t.Fatalf("revoke = %q, %v", change, err)
	}
	if svc.ValidCalendarFeedToken(next) {
		t.Fatal("the token still opens the feed after revoke")
	}
	if change, err := svc.RevokeCalendarToken(ctx, feedWho()); err != nil || change != repository.CalendarFeedAlreadyOff {
		t.Fatalf("second revoke = %q, %v", change, err)
	}
	events, _ := svc.Repo.RecentAuditEvents(ctx, 100)
	var got []string
	for i := len(events) - 1; i >= 0; i-- {
		got = append(got, events[i].Action+"/"+events[i].Outcome+"/"+events[i].Detail)
	}
	want := []string{
		"settings.calendar_feed.create/success/", "settings.calendar_feed.replace/success/",
		"settings.calendar_feed.revoke/success/", "settings.calendar_feed.revoke/success/already off",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("audit rows = %v, want %v", got, want)
	}
	assertFeedAuditClean(t, svc, old, next, calendarFeedDigest(old), calendarFeedDigest(next))
}

// c3 limit, stated to Jay (answer 465): a backup made before a revoke holds the
// digest, so restoring it brings that link back. The docs say to turn the feed
// off or make new links after any restore. This test pins the limit, so a
// change that closes it shows up here.
func TestCalendarFeedRestoredPreRevokeBackupReopensTheLink(t *testing.T) {
	svc, _, path := feedServiceAt(t)
	ctx := context.Background()
	token, _, err := svc.GenerateCalendarToken(ctx, feedWho())
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "before-revoke.db")
	if _, err := db.Backup(path, backup); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RevokeCalendarToken(ctx, feedWho()); err != nil {
		t.Fatal(err)
	}
	if svc.ValidCalendarFeedToken(token) {
		t.Fatal("token open after revoke")
	}
	restored, err := db.Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if !New(repository.New(restored)).ValidCalendarFeedToken(token) {
		t.Fatal("the stated limit changed: a restored pre-revoke backup no longer reopens the link; update docs/google-calendar-plan.md and restore.md B7")
	}
}

// An audit row that fails validation is refused before the transaction:
// nothing changes.
func TestCalendarFeedInvalidAuditRowChangesNothing(t *testing.T) {
	svc, _, _ := feedServiceAt(t)
	who := feedWho()
	who.ActorType = "robot"
	if _, _, err := svc.GenerateCalendarToken(context.Background(), who); !errors.Is(err, ErrAuditInvalid) {
		t.Fatalf("generate with a bad row = %v, want ErrAuditInvalid", err)
	}
	if on, _ := svc.CalendarFeedOn(); on {
		t.Fatal("feed turned on although its audit row was invalid")
	}
	if events, _ := svc.Repo.RecentAuditEvents(context.Background(), 10); len(events) != 0 {
		t.Fatalf("audit rows = %d, want 0", len(events))
	}
}
