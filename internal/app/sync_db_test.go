package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-270: data/sync.db at the app level. Every title and ref is made up.

const liveRef = "0123456789abcdef0123456789abcdef"

const plantedTitle = "FICTIONAL-SYNC-DB-TITLE-7731"

func syncApp(t *testing.T, path string, mutate func(*Config)) *App {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(appTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{DBPath: path, MigrationsDir: "../../migrations", TemplateDir: "../../web/templates", StaticDir: "../../web/static", PasswordHash: string(hash)}
	if mutate != nil {
		mutate(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func plant(t *testing.T, a *App, ref string) {
	t.Helper()
	store := repository.NewCalendarStore(a.syncDB)
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	if err := store.ReplaceWindow(context.Background(), services.IntegrationGoogleCalendar, ref, []repository.CalendarRow{{ID: "e1", Start: at, End: at.Add(time.Hour), Busy: true, Title: plantedTitle}}, at); err != nil {
		t.Fatal(err)
	}
}

func syncRows(t *testing.T, a *App) int {
	t.Helper()
	var n int
	if err := a.syncDB.QueryRow(`SELECT (SELECT count(*) FROM calendar_events) + (SELECT count(*) FROM calendar_sync)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func addAccount(t *testing.T, a *App, ref string) {
	t.Helper()
	if err := a.service.Repo.InsertAccount(context.Background(), services.IntegrationGoogleCalendar, ref, services.LabelMain, clock.FormatInstant(a.service.Now())); err != nil {
		t.Fatal(err)
	}
}

// sync.db sits in the DBPath directory, 0600, with its own schema_migrations; the
// lifeops backup holds none of its rows.
func TestSyncDBIsSeparateAndPrivate(t *testing.T) {
	dir := t.TempDir()
	a := syncApp(t, filepath.Join(dir, "lifeops.db"), nil)
	defer a.Close()
	plant(t, a, "ref-a")
	fi, err := os.Stat(filepath.Join(dir, "sync.db"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("sync.db: %v %v", fi, err)
	}
	var n int
	if err := a.syncDB.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil || n != 3 { // calendar, mail count, mail headers (GYST-323)
		t.Errorf("sync.db schema_migrations: %d %v", n, err)
	}
	if err := a.DB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'calendar_%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("lifeops.db has %d calendar tables", n)
	}
	backup := filepath.Join(t.TempDir(), "backup.db")
	if _, err := db.Backup(filepath.Join(dir, "lifeops.db"), backup); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{backup, filepath.Join(dir, "lifeops.db"), filepath.Join(dir, "lifeops.db-wal")} {
		if b, err := os.ReadFile(f); err == nil && bytes.Contains(b, []byte(plantedTitle)) {
			t.Errorf("%s holds a calendar title", filepath.Base(f))
		}
	}
}

// A broken sync.db at start is moved aside and the app starts with a fresh one.
func TestBrokenSyncDBDoesNotStopTheStart(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sync.db"), []byte(strings.Repeat("not a database ", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	a := syncApp(t, filepath.Join(dir, "lifeops.db"), nil)
	defer a.Close()
	if a.syncDB == nil || a.jobs.calendar == nil {
		t.Fatal("the calendar did not come back on a fresh file")
	}
	moved, _ := filepath.Glob(filepath.Join(dir, "sync.broken-*.db"))
	if len(moved) != 1 {
		t.Errorf("moved aside: %v", moved)
	}
}

// Even a second failure only turns the calendar off: the start goes on, and the
// log line holds no path or error text.
func TestSyncDBThatCannotOpenLeavesTheCalendarOff(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	a := syncApp(t, filepath.Join(dir, "lifeops.db"), func(c *Config) {
		c.SyncMigrationsDir = filepath.Join(dir, "no-such-folder")
		c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	defer a.Close()
	if a.syncDB != nil || a.jobs.calendar != nil {
		t.Fatal("the calendar is on")
	}
	if !strings.Contains(logs.String(), "calendar.store_unavailable") || strings.Contains(logs.String(), dir) {
		t.Errorf("log: %s", logs.String())
	}
	if rec := probe(a, "GET", "/healthz", nil); rec.Code != 200 {
		t.Errorf("healthz %d", rec.Code)
	}
}

// With App.Start never called (endJobs is nil), the start sweep still removes the
// rows of a revoked grant and the rows of a ref with no account row.
func TestSweepPurgesWithoutTheJobRunner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifeops.db")
	a := syncApp(t, path, nil)
	addAccount(t, a, liveRef)
	plant(t, a, liveRef)
	plant(t, a, "ref-orphan")
	if _, err := a.service.Gate.Revoke(context.Background(), services.IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	if syncRows(t, a) == 0 {
		t.Fatal("the rows should survive a revoke when no job runner ever started")
	}
	a.Close()
	a = syncApp(t, path, nil) // the start sweep
	defer a.Close()
	if n := syncRows(t, a); n != 0 {
		t.Errorf("%d rows after the start sweep", n)
	}
}

func TestStartSweepKeepsLiveAccountsAndRemovesOrphans(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifeops.db")
	a := syncApp(t, path, nil)
	addAccount(t, a, liveRef)
	plant(t, a, liveRef)
	plant(t, a, "ref-orphan")
	a.Close()
	a = syncApp(t, path, nil)
	defer a.Close()
	keys, err := repository.NewCalendarStore(a.syncDB).Keys(context.Background())
	if err != nil || len(keys) != 1 || keys[0].AccountRef != liveRef {
		t.Errorf("keys %v %v", keys, err)
	}
}

// Revoke deletes the grant's rows after the key files; a purge that fails leaves
// the revoke pending and RetryPending finishes it; another grant's revoke leaves
// the calendar rows alone.
func TestRevokeGoogleCalendarPurgesSyncDB(t *testing.T) {
	ctx := context.Background()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	addAccount(t, a, liveRef)
	plant(t, a, liveRef)
	gate := a.service.Gate
	if _, err := gate.Revoke(ctx, services.IntegrationGoogleMail); err != nil {
		t.Fatal(err)
	}
	if syncRows(t, a) == 0 {
		t.Fatal("revoking google_mail removed calendar rows")
	}
	// Break the purge: the revoke commits locally but stays pending.
	if _, err := a.syncDB.Exec(`ALTER TABLE calendar_sync RENAME TO calendar_sync_away`); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Revoke(ctx, services.IntegrationGoogleCalendar); !errors.Is(err, services.ErrRevokeUnfinished) {
		t.Fatalf("revoke with a failing purge = %v", err)
	}
	var n int
	if err := a.syncDB.QueryRow(`SELECT count(*) FROM calendar_events`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows while the purge is pending: %d %v", n, err)
	}
	if _, err := a.syncDB.Exec(`ALTER TABLE calendar_sync_away RENAME TO calendar_sync`); err != nil {
		t.Fatal(err)
	}
	gate.RetryPending(ctx)
	if n := syncRows(t, a); n != 0 {
		t.Errorf("%d rows after RetryPending", n)
	}
	if err := gate.Allowed(ctx, services.IntegrationGoogleCalendar); err == nil {
		t.Error("the grant is on after a revoke")
	}
}

// calendar.sync names its integration: its open jobs end 'held' on a revoke, and
// the tick's job is made once per quarter hour.
func TestCalendarSyncJobNamesItsIntegration(t *testing.T) {
	ctx := context.Background()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Due an hour ahead, so the running job runner never claims the job before
	// the revoke: an open job is the state this test needs, and a job the runner
	// had already finished ('done') is rightly not held.
	now := time.Now().Add(time.Hour)
	for i := 0; i < 3; i++ {
		if err := services.EnqueueCalendarSync(ctx, a.service.Repo, now); err != nil {
			t.Fatal(err)
		}
	}
	state := func() (string, int) {
		var s string
		var n int
		a.DB.QueryRow(`SELECT count(*) FROM jobs WHERE kind = 'calendar.sync'`).Scan(&n)
		a.DB.QueryRow(`SELECT state FROM jobs WHERE kind = 'calendar.sync' LIMIT 1`).Scan(&s)
		return s, n
	}
	if s, n := state(); n != 1 || s == "held" {
		t.Fatalf("before the revoke: %q x%d", s, n)
	}
	if _, err := a.service.Gate.Revoke(ctx, services.IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	if s, _ := state(); s != "held" {
		t.Errorf("job state after a revoke: %q", s)
	}
}

// GYST-308: the Zoho mail count lives in the same sync.db. A revoke of zoho_mail
// removes its rows after its jobs (the same revoke hook as the calendar's), a
// revoke of google_calendar leaves them, and a revoke of zoho_mail leaves the
// calendar rows.
func TestRevokePurgesMailRowsAndOnlyThoseOfItsGrant(t *testing.T) {
	ctx := context.Background()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if a.jobs.mail == nil {
		t.Fatal("the mail sync is off")
	}
	addAccount(t, a, liveRef)
	plant(t, a, liveRef)
	store := repository.NewMailStore(a.syncDB)
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	if err := store.ReplaceCount(ctx, services.IntegrationZohoMail, liveRef, 7, false, at); err != nil {
		t.Fatal(err)
	}
	mailRows := func() int {
		var n int
		if err := a.syncDB.QueryRow(`SELECT count(*) FROM mail_sync`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	gate := a.service.Gate
	if _, err := gate.Revoke(ctx, services.IntegrationGoogleMail); err != nil {
		t.Fatal(err)
	}
	if mailRows() != 1 {
		t.Fatal("revoking google_mail removed the Zoho count")
	}
	// The calendar's revoke runs the same hook and leaves the mail count.
	if _, err := gate.Revoke(ctx, services.IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	if mailRows() != 1 {
		t.Fatal("revoking google_calendar removed the Zoho count")
	}
	if _, err := gate.Revoke(ctx, services.IntegrationZohoMail); err != nil {
		t.Fatal(err)
	}
	if mailRows() != 0 {
		t.Errorf("%d mail rows after revoking zoho_mail", mailRows())
	}
}

func TestMailRowsOfAnotherGrantSurviveARevokeOfZohoMail(t *testing.T) {
	ctx := context.Background()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	addAccount(t, a, liveRef)
	plant(t, a, liveRef)
	if _, err := a.service.Gate.Revoke(ctx, services.IntegrationZohoMail); err != nil {
		t.Fatal(err)
	}
	if n := syncRows(t, a); n == 0 {
		t.Error("revoking zoho_mail removed calendar rows")
	}
}

// The start sweep removes a count whose account is gone and a revoked grant's
// count, with no job runner.
func TestStartSweepRemovesOrphanMailCounts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "lifeops.db")
	a := syncApp(t, path, nil)
	at := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	if err := repository.NewMailStore(a.syncDB).ReplaceCount(ctx, services.IntegrationZohoMail, "ref-orphan", 4, false, at); err != nil {
		t.Fatal(err)
	}
	a.Close()
	a = syncApp(t, path, nil)
	defer a.Close()
	var n int
	if err := a.syncDB.QueryRow(`SELECT count(*) FROM mail_sync`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d mail rows after the start sweep (%v)", n, err)
	}
}

// zoho_mail.sync names its integration: its open jobs end 'held' on a revoke.
func TestMailSyncJobNamesItsIntegration(t *testing.T) {
	ctx := context.Background()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// GYST-327: due an hour ahead (as GYST-320 did for the calendar job), so the
	// running job runner cannot claim and finish the job before the revoke; a
	// 'done' job is rightly not held, which made this test fail at random.
	if err := services.EnqueueMailSync(ctx, a.service.Repo, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		var s string
		a.DB.QueryRow(`SELECT state FROM jobs WHERE kind = 'zoho_mail.sync' LIMIT 1`).Scan(&s)
		return s
	}
	if s := state(); s == "" || s == "held" {
		t.Fatalf("before the revoke: %q", s)
	}
	if _, err := a.service.Gate.Revoke(ctx, services.IntegrationZohoMail); err != nil {
		t.Fatal(err)
	}
	if s := state(); s != "held" {
		t.Errorf("job state after a revoke: %q", s)
	}
}

// The one account hook fans out: a Zoho Disconnect purges the Zoho count and
// leaves calendar rows; a calendar Disconnect purges calendar rows and leaves the
// Zoho count.
func TestAccountHookFansOutToCalendarAndMail(t *testing.T) {
	ctx := context.Background()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	oc, err := services.NewOAuthConnector(a.service, "https://box.tail1234.ts.net:3443", "ca")
	if err != nil {
		t.Fatal(err)
	}
	// Rewire the hook the way New does, on the same sync.db.
	cal := services.NewCalendarSyncer(oc, repository.NewCalendarStore(a.syncDB))
	mail := services.NewZohoMailSyncer(oc, repository.NewMailStore(a.syncDB))
	oc.SetAccountHook(func(ctx context.Context, grant, ref, event string) error {
		return errors.Join(cal.OnAccount(ctx, grant, ref, event), mail.OnAccount(ctx, grant, ref, event))
	})
	repo := a.service.Repo
	at := clock.FormatInstant(a.service.Now())
	if err := repo.InsertAccount(ctx, services.IntegrationGoogleCalendar, liveRef, services.LabelMain, at); err != nil {
		t.Fatal(err)
	}
	zref := "fedcba9876543210fedcba9876543210"
	if err := repo.InsertAccount(ctx, services.IntegrationZohoMail, zref, services.LabelCompany, at); err != nil {
		t.Fatal(err)
	}
	plant(t, a, liveRef)
	store := repository.NewMailStore(a.syncDB)
	if err := store.ReplaceCount(ctx, services.IntegrationZohoMail, zref, 5, false, a.service.Now()); err != nil {
		t.Fatal(err)
	}
	mailRows := func() int {
		var n int
		a.syncDB.QueryRow(`SELECT count(*) FROM mail_sync`).Scan(&n)
		return n
	}
	actor := repository.AuditEvent{ActorType: services.AuditActorHuman, ActorRef: "session:abcd1234", Ingress: services.AuditIngressTailnet, RequestID: "0a1b2c3d4e5f6071"}

	if err := oc.Disconnect(ctx, services.IntegrationZohoMail, services.LabelCompany, actor); err != nil {
		t.Fatal(err)
	}
	if mailRows() != 0 || syncRows(t, a) == 0 {
		t.Fatalf("after a Zoho Disconnect: %d mail rows, %d calendar rows", mailRows(), syncRows(t, a))
	}
	if err := store.ReplaceCount(ctx, services.IntegrationZohoMail, zref, 5, false, a.service.Now()); err != nil {
		t.Fatal(err)
	}
	if err := oc.Disconnect(ctx, services.IntegrationGoogleCalendar, services.LabelMain, actor); err != nil {
		t.Fatal(err)
	}
	if syncRows(t, a) != 0 || mailRows() != 1 {
		t.Errorf("after a calendar Disconnect: %d calendar rows, %d mail rows", syncRows(t, a), mailRows())
	}
}
