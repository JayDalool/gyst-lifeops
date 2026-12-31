package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"path/filepath"
	"sync"
	"testing"
)

// GYST-220 c2: the feed digest and its audit row commit or roll back together.
// Digests here are random at run time, never a literal.

const testFeedKey = "calendar_feed_sha256"

func feedTxRepo(t *testing.T) (*Repository, *sql.DB) {
	t.Helper()
	database := migratedDBAt(t, filepath.Join(t.TempDir(), "lifeops.db"))
	t.Cleanup(func() { database.Close() })
	return New(database), database
}

func randomDigest(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func feedAuditRows() map[CalendarFeedChange]AuditEvent {
	row := func(action, detail string) AuditEvent {
		return AuditEvent{At: "2026-12-30T12:00:00.000000000Z", ActorType: "human", ActorRef: "session:test", Ingress: "tailnet",
			Action: action, TargetRef: "settings:calendar_feed", Outcome: "success", Detail: detail}
	}
	return map[CalendarFeedChange]AuditEvent{
		CalendarFeedCreated:    row("settings.calendar_feed.create", ""),
		CalendarFeedReplaced:   row("settings.calendar_feed.replace", ""),
		CalendarFeedRevoked:    row("settings.calendar_feed.revoke", ""),
		CalendarFeedAlreadyOff: row("settings.calendar_feed.revoke", "already off"),
	}
}

func feedState(t *testing.T, database *sql.DB) (digest string, actions []string) {
	t.Helper()
	if err := database.QueryRow(`SELECT COALESCE((SELECT setting_value FROM app_settings WHERE setting_key = ?), '')`, testFeedKey).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	rows, err := database.Query(`SELECT action || '/' || detail FROM audit_events WHERE target_ref = 'settings:calendar_feed' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, a)
	}
	return digest, actions
}

func TestChangeCalendarFeedClassifiesAndWritesOneRowEach(t *testing.T) {
	repo, database := feedTxRepo(t)
	ctx := context.Background()
	first, second := randomDigest(t), randomDigest(t)
	steps := []struct {
		digest string
		want   CalendarFeedChange
		stored string
	}{
		{"", CalendarFeedAlreadyOff, ""},
		{first, CalendarFeedCreated, first},
		{second, CalendarFeedReplaced, second},
		{"", CalendarFeedRevoked, ""},
		{"", CalendarFeedAlreadyOff, ""},
	}
	for i, s := range steps {
		got, err := repo.ChangeCalendarFeed(ctx, testFeedKey, s.digest, feedAuditRows())
		if err != nil || got != s.want {
			t.Fatalf("step %d: change = %q, %v; want %q", i, got, err, s.want)
		}
		digest, actions := feedState(t, database)
		if digest != s.stored || len(actions) != i+1 {
			t.Fatalf("step %d: stored digest matches = %v, rows = %d, want %d", i, digest == s.stored, len(actions), i+1)
		}
	}
	_, actions := feedState(t, database)
	want := []string{
		"settings.calendar_feed.revoke/already off", "settings.calendar_feed.create/",
		"settings.calendar_feed.replace/", "settings.calendar_feed.revoke/", "settings.calendar_feed.revoke/already off",
	}
	for i := range want {
		if actions[i] != want[i] {
			t.Errorf("row %d = %q, want %q", i, actions[i], want[i])
		}
	}
}

// A trigger makes the audit insert fail inside the transaction: the digest
// write before it rolls back too.
func TestChangeCalendarFeedAuditFailureRollsBackTheDigest(t *testing.T) {
	repo, database := feedTxRepo(t)
	ctx := context.Background()
	before := randomDigest(t)
	if _, err := repo.ChangeCalendarFeed(ctx, testFeedKey, before, feedAuditRows()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`CREATE TRIGGER test_fail_audit BEFORE INSERT ON audit_events
		BEGIN SELECT RAISE(ABORT, 'forced audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	for _, digest := range []string{randomDigest(t), ""} {
		if _, err := repo.ChangeCalendarFeed(ctx, testFeedKey, digest, feedAuditRows()); err == nil {
			t.Fatal("change succeeded although its audit row failed")
		}
		stored, actions := feedState(t, database)
		if stored != before || len(actions) != 1 {
			t.Fatalf("after a failed audit insert: digest unchanged = %v, rows = %d, want 1", stored == before, len(actions))
		}
	}
}

// A trigger makes the digest write fail: no success row is written.
func TestChangeCalendarFeedDigestFailureWritesNoRow(t *testing.T) {
	repo, database := feedTxRepo(t)
	ctx := context.Background()
	if _, err := database.Exec(`CREATE TRIGGER test_fail_digest BEFORE INSERT ON app_settings
		WHEN NEW.setting_key = 'calendar_feed_sha256'
		BEGIN SELECT RAISE(ABORT, 'forced digest failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ChangeCalendarFeed(ctx, testFeedKey, randomDigest(t), feedAuditRows()); err == nil {
		t.Fatal("create succeeded although the digest write failed")
	}
	stored, actions := feedState(t, database)
	if stored != "" || len(actions) != 0 {
		t.Fatalf("after a failed digest write: digest set = %v, rows = %d, want 0", stored != "", len(actions))
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE setting_key = ?`, testFeedKey).Scan(&n); err != nil || n != 0 {
		t.Fatalf("app_settings feed rows = %d, %v", n, err)
	}
}

// A result with no audit row given is refused and changes nothing.
func TestChangeCalendarFeedNeedsTheRowForItsResult(t *testing.T) {
	repo, database := feedTxRepo(t)
	rows := feedAuditRows()
	delete(rows, CalendarFeedCreated)
	if _, err := repo.ChangeCalendarFeed(context.Background(), testFeedKey, randomDigest(t), rows); err == nil {
		t.Fatal("create without its audit row succeeded")
	}
	if stored, actions := feedState(t, database); stored != "" || len(actions) != 0 {
		t.Fatalf("digest set = %v, rows = %d", stored != "", len(actions))
	}
}

// Two generates at once: the state is read inside BEGIN IMMEDIATE, so they end
// as one create and one replace with one digest, never two creates.
func TestChangeCalendarFeedConcurrentGeneratesAreCreateThenReplace(t *testing.T) {
	repo, database := feedTxRepo(t)
	digests := []string{randomDigest(t), randomDigest(t)}
	var wg sync.WaitGroup
	results := make([]CalendarFeedChange, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range digests {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = repo.ChangeCalendarFeed(context.Background(), testFeedKey, digests[i], feedAuditRows())
		}(i)
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	creates := 0
	for _, r := range results {
		if r == CalendarFeedCreated {
			creates++
		}
	}
	stored, actions := feedState(t, database)
	if creates != 1 || len(actions) != 2 || actions[0] != "settings.calendar_feed.create/" || actions[1] != "settings.calendar_feed.replace/" {
		t.Fatalf("results = %v, rows = %v; want one create then one replace", results, actions)
	}
	if stored != digests[0] && stored != digests[1] {
		t.Fatal("stored digest is neither generated digest")
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM app_settings WHERE setting_key = ?`, testFeedKey).Scan(&n); err != nil || n != 1 {
		t.Fatalf("feed rows = %d, %v; want 1", n, err)
	}
}
