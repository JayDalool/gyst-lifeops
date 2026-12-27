package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/parser"
	gotoken "go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-200 J2, c6: the six-hour job. Fictional data; rows measured on the
// pinned tzdb in the plan (detail.slotRows).

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := clock.Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestSlotRowsOnPinnedZones(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	for _, tc := range []struct {
		zone, date string
		want       [4]string // UTC instants of 00, 06, 12, 18
	}{
		{"America/Winnipeg", "2026-03-07", [4]string{"03-07T06:00Z", "03-07T12:00Z", "03-07T18:00Z", "03-08T00:00Z"}},
		{"America/Winnipeg", "2026-03-08", [4]string{"03-08T06:00Z", "03-08T11:00Z", "03-08T17:00Z", "03-08T23:00Z"}},
		{"America/Winnipeg", "2026-03-09", [4]string{"03-09T05:00Z", "03-09T11:00Z", "03-09T17:00Z", "03-09T23:00Z"}},
		{"America/Winnipeg", "2026-11-01", [4]string{"11-01T05:00Z", "11-01T11:00Z", "11-01T17:00Z", "11-01T23:00Z"}},
		{"America/Winnipeg", "2026-12-01", [4]string{"12-01T05:00Z", "12-01T11:00Z", "12-01T17:00Z", "12-01T23:00Z"}},
		{"Europe/London", "2026-03-29", [4]string{"03-29T00:00Z", "03-29T05:00Z", "03-29T11:00Z", "03-29T17:00Z"}},
		{"Africa/Cairo", "2026-04-24", [4]string{"04-23T22:00Z", "04-24T03:00Z", "04-24T09:00Z", "04-24T15:00Z"}},   // 00:00 does not exist: Go's instant
		{"America/Havana", "2026-11-01", [4]string{"11-01T04:00Z", "11-01T10:00Z", "11-01T16:00Z", "11-01T22:00Z"}}, // 00:00 twice: the first
	} {
		loc := mustZone(t, tc.zone)
		day, _ := time.ParseInLocation("2006-01-02", tc.date, loc)
		slots := SlotsBetween(loc, day.Add(-time.Second-24*time.Hour), day.Add(30*time.Hour))
		got := map[string]string{}
		for _, s := range slots {
			if strings.Contains(s.Key, ":"+tc.date+"t") {
				got[s.Key[len(s.Key)-2:]] = s.At.UTC().Format("01-02T15:04Z")
			}
		}
		for i, h := range []string{"00", "06", "12", "18"} {
			if got[h] != tc.want[i] {
				t.Errorf("%s %s hour %s: %q, want %q", tc.zone, tc.date, h, got[h], tc.want[i])
			}
		}
	}
}

type fakeTraining struct{ calls int }

func (f *fakeTraining) SyncTraining(context.Context) error { f.calls++; return nil }

func newSlotFixture(t *testing.T) (*laneFixture, *time.Location, *fakeTraining) {
	f := newLaneFixture(t)
	loc := mustZone(t, "America/Winnipeg")
	tr := &fakeTraining{}
	f.E.SetIntegrations(openGate{IntegrationHevy}) // the training step names Hevy (K4)
	if err := RegisterReconcileKinds(f.E, tr, loc); err != nil {
		t.Fatal(err)
	}
	f.R.Loc = loc
	return f, loc, tr
}

// c6: the slot job runs at its time with its three steps, once; origin schedule, missed 0.
func TestSlotRunsWithItsSteps(t *testing.T) {
	t.Parallel()
	f, loc, tr := newSlotFixture(t)
	f.Clk.Set(time.Date(2026, 12, 1, 6, 0, 10, 0, loc))
	f.R.Start(context.Background())
	waitForJobs(t, "slot and steps done", func() bool {
		f.Tk.Fire() // the scheduler may enqueue after the workers' first look: a tick is what makes them look again
		return n1(f.DB, `SELECT count(*) FROM jobs WHERE kind IN ('recon.six_hour','recon.effects','recon.training','recon.freshness') AND state='done'`) == 4
	})
	var origin string
	var missed int
	var due string
	f.DB.QueryRow(`SELECT origin, missed, due_at FROM jobs WHERE kind='recon.six_hour'`).Scan(&origin, &missed, &due)
	if origin != "schedule" || missed != 0 || due != "2026-12-01T11:00:00.000000000Z" {
		t.Fatalf("origin %s missed %d due %s", origin, missed, due)
	}
	if tr.calls != 1 {
		t.Fatalf("training step ran %d times", tr.calls)
	}
}

// c6: down over 1, 4 and 100 slots: one run, with the right number missed, origin catch_up.
func TestSlotCatchUpOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		down   time.Duration
		missed int
	}{{6*time.Hour + 5*time.Minute, 0}, {24*time.Hour + 5*time.Minute, 3}, {100*6*time.Hour + 5*time.Minute, 99}} {
		f, loc, _ := newSlotFixture(t)
		t0 := time.Date(2026, 12, 1, 6, 0, 30, 0, loc)
		if _, _, err := EnsureSlot(context.Background(), f.Repo, loc, t0); err != nil {
			t.Fatal(err)
		}
		now := t0.Add(tc.down)
		key, created, err := EnsureSlot(context.Background(), f.Repo, loc, now)
		if err != nil || !created {
			t.Fatalf("down %v: %v %v", tc.down, created, err)
		}
		if _, again, _ := EnsureSlot(context.Background(), f.Repo, loc, now.Add(time.Minute)); again {
			t.Fatalf("down %v: a second catch-up job was made", tc.down)
		}
		var origin string
		var missed int
		f.DB.QueryRow(`SELECT origin, missed FROM jobs WHERE dedupe_key=?`, key).Scan(&origin, &missed)
		if missed != tc.missed || origin != "catch_up" || n1(f.DB, `SELECT count(*) FROM jobs WHERE kind='recon.six_hour'`) != 2 {
			t.Errorf("down %v: origin %s missed %d (want catch_up %d), jobs %d", tc.down, origin, missed, tc.missed, n1(f.DB, `SELECT count(*) FROM jobs WHERE kind='recon.six_hour'`))
		}
	}
}

// c6: a clock set back over a slot, and a zone changed twice in a day, make no second job for the same slot.
func TestSlotClockBackAndZoneChange(t *testing.T) {
	t.Parallel()
	f, loc, _ := newSlotFixture(t)
	now := time.Date(2026, 12, 1, 12, 0, 5, 0, loc)
	EnsureSlot(context.Background(), f.Repo, loc, now)
	EnsureSlot(context.Background(), f.Repo, loc, now.Add(-2*time.Hour)) // clock set back
	EnsureSlot(context.Background(), f.Repo, loc, now)
	london := mustZone(t, "Europe/London")
	EnsureSlot(context.Background(), f.Repo, london, now.Add(time.Minute)) // zone changed
	EnsureSlot(context.Background(), f.Repo, loc, now.Add(2*time.Minute))  // and back
	if n := n1(f.DB, `SELECT count(*) FROM jobs WHERE kind='recon.six_hour'`); n != 1 {
		t.Fatalf("%d slot jobs for one slot", n)
	}
}

// c6: a crash between the slot job and its steps leaves each step once: the
// slot's end and its steps are one transaction.
func TestSlotAndStepsAreOneTransaction(t *testing.T) {
	t.Parallel()
	f, loc, _ := newSlotFixture(t)
	now := time.Date(2026, 12, 1, 12, 0, 5, 0, loc)
	EnsureSlot(context.Background(), f.Repo, loc, now)
	id := n1(f.DB, `SELECT id FROM jobs WHERE kind='recon.six_hour'`)
	tok := token()
	j, _ := f.Repo.ClaimJob(context.Background(), now, "normal", []string{SlotKind}, 30*time.Second, tok)
	if j == nil {
		t.Fatal("no claim")
	}
	boom := errors.New("crash after the steps were written")
	err := f.Repo.CompleteJob(context.Background(), int64(id), tok, now, func(ctx context.Context, conn *sql.Conn) error {
		if err := slotJob(ctx, conn, j); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) || n1(f.DB, `SELECT count(*) FROM jobs WHERE kind LIKE 'recon.%' AND kind<>'recon.six_hour'`) != 0 {
		t.Fatalf("a crash left steps without the slot job's end: %v", err)
	}
	// the lost owner's job is claimed again and finished: steps once each
	later := now.Add(time.Minute)
	j2, _ := f.Repo.ClaimJob(context.Background(), later, "normal", []string{SlotKind}, 30*time.Second, token())
	if j2 == nil {
		t.Fatal("not reclaimed")
	}
	if err := f.Repo.CompleteJob(context.Background(), j2.ID, j2.ClaimToken, later, func(ctx context.Context, conn *sql.Conn) error { return slotJob(ctx, conn, j2) }); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"recon.effects", "recon.training", "recon.freshness"} {
		if n := n1(f.DB, `SELECT count(*) FROM jobs WHERE kind=?`, k); n != 1 {
			t.Errorf("step %s exists %d times", k, n)
		}
	}
}

// The freshness step fails (and is listed) when a job sits ready for more than two slots.
func TestFreshnessFailsOnStaleJobs(t *testing.T) {
	t.Parallel()
	f, _, _ := newSlotFixture(t)
	old := f.Clk.Now().Add(-48 * time.Hour)
	f.enqueue(t, 1, "lane.other", repository.LaneNormal, repository.ClassInternal, old)
	conn, _ := f.DB.Conn(context.Background())
	defer conn.Close()
	if err := freshnessCheck(context.Background(), conn, f.Clk.Now()); !errors.Is(err, ErrStaleJobs) {
		t.Fatalf("%v", err)
	}
	if err := freshnessCheck(context.Background(), conn, old.Add(time.Hour)); err != nil {
		t.Fatalf("fresh data flagged: %v", err)
	}
}

// Prune: retention boundaries, open rows kept, the newest slot kept, a clock behind the data refused.
func TestJobsPruneBoundaries(t *testing.T) {
	t.Parallel()
	f, loc, _ := newSlotFixture(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, loc)
	mk := func(i int, kind, class string, state string, finished time.Time) int64 {
		id, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: kind, Lane: "normal", Class: class, DedupeKey: fmt.Sprintf("prune:%d", i), Origin: "service", Due: finished.Add(-time.Hour), Now: finished.Add(-time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		f.DB.Exec(`PRAGMA foreign_keys=ON`)
		// move the row to its final state through the allowed steps
		tok := token()
		f.Repo.ClaimJob(context.Background(), finished.Add(-time.Minute), "normal", []string{kind}, time.Minute, tok)
		switch state {
		case "done":
			f.Repo.CompleteJob(context.Background(), id, tok, finished, nil)
		case "failed":
			for k := 0; k < 6; k++ {
				at := finished.Add(time.Duration(k) * 7 * time.Hour)
				_, _ = f.Repo.FailJobTry(context.Background(), id, tok, "error", at)
				if k < 5 {
					tok = token()
					f.Repo.ClaimJob(context.Background(), at.Add(7*time.Hour-time.Minute), "normal", []string{kind}, time.Minute, tok)
				}
			}
		}
		return id
	}
	d30 := 30 * 24 * time.Hour
	oldDone := mk(1, "lane.normal", "internal", "done", now.Add(-d30-time.Hour))
	youngDone := mk(2, "lane.normal", "internal", "done", now.Add(-d30+time.Hour))
	open := f.enqueue(t, 3, "lane.normal", "normal", "internal", now.Add(-200*24*time.Hour))
	slotOld := mk(4, SlotKind, "internal", "done", now.Add(-40*24*time.Hour))
	jobs, _, err := f.Repo.PruneJobs(context.Background(), now, SlotKind)
	if err != nil {
		t.Fatal(err)
	}
	has := func(id int64) bool { return n1(f.DB, `SELECT count(*) FROM jobs WHERE id=?`, id) == 1 }
	if has(oldDone) || !has(youngDone) || !has(open) || !has(slotOld) || jobs != 1 {
		t.Fatalf("pruned %d; old done kept=%v young done kept=%v open kept=%v newest slot kept=%v", jobs, has(oldDone), has(youngDone), has(open), has(slotOld))
	}
	// a clock far behind the data prunes nothing
	if _, _, err := f.Repo.PruneJobs(context.Background(), now.Add(-90*24*time.Hour), SlotKind); !errors.Is(err, repository.ErrClockBehind) {
		t.Fatalf("clock guard: %v", err)
	}
}

// The webhook ids in prune: a key is never freed while its job is open or younger than 30 days.
func TestJobsPruneWebhookIDs(t *testing.T) {
	t.Parallel()
	f, loc, _ := newSlotFixture(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, loc)
	openJob := f.enqueue(t, 1, "lane.normal", repository.LaneNormal, repository.ClassInternal, now.Add(-100*24*time.Hour))
	ins := func(hash string, at time.Time, job any) {
		if _, err := f.DB.Exec(`INSERT INTO job_webhook_events (source, event_hash, event_at, received_at, job_id) VALUES ('s', ?, ?, ?, ?)`, strings.Repeat(hash, 64), clock.FormatInstant(at), clock.FormatInstant(at), job); err != nil {
			t.Fatal(err)
		}
	}
	ins("a", now.Add(-31*24*time.Hour), nil)     // old, no job: pruned
	ins("b", now.Add(-31*24*time.Hour), openJob) // old but its job is open: kept
	ins("c", now.Add(-29*24*time.Hour), nil)     // young: kept
	if _, ev, err := f.Repo.PruneJobs(context.Background(), now, SlotKind); err != nil || ev != 1 {
		t.Fatalf("pruned %d events: %v", ev, err)
	}
	if n1(f.DB, `SELECT count(*) FROM job_webhook_events WHERE event_hash IN (?, ?)`, strings.Repeat("b", 64), strings.Repeat("c", 64)) != 2 {
		t.Fatal("a key was freed while its job was open or younger than 30 days")
	}
}

// The typed training errors keep the user's texts.
func TestTrainingErrorsAreTypedAndTextsUnchanged(t *testing.T) {
	t.Parallel()
	s := testService(t)
	err := s.SyncTraining(context.Background())
	if !errors.Is(err, ErrTrainingNotConnected) {
		t.Fatalf("%v", err)
	}
	if msg, ok := UserMessage(err); !ok || msg != "Hevy is not connected" {
		t.Fatalf("text %q ok=%v", msg, ok)
	}
	// running and too soon, with their texts
	s.Training = &TrainingSync{Provider: emptyTraining{}}
	s.Training.mu.Lock()
	err = s.SyncTraining(context.Background())
	s.Training.mu.Unlock()
	if msg, _ := UserMessage(err); !errors.Is(err, ErrTrainingRunning) || msg != "A training sync is already running" {
		t.Fatalf("running: %v %q", err, msg)
	}
	if err := s.SyncTraining(context.Background()); err != nil {
		t.Fatal(err)
	}
	err = s.SyncTraining(context.Background())
	if msg, _ := UserMessage(err); !errors.Is(err, ErrTrainingWait) || msg != "Please wait one minute before syncing again" {
		t.Fatalf("wait: %v %q", err, msg)
	}
}

type emptyTraining struct{}

func (emptyTraining) Fetch(context.Context) ([]models.TrainingEntry, error) { return nil, nil }

// c5: the lane code imports no AI, meter or HTTP client package, so a critical job
// cannot depend on them.
func TestJobFilesImportNoAIMeterOrHTTP(t *testing.T) {
	t.Parallel()
	files, _ := filepath.Glob("jobs_*.go")
	forbidden := []string{"internal/healthcoach", "internal/spendmeter", "net/http", "internal/providers", "internal/assistant", "internal/secretary"}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		checked++
		src, err := parser.ParseFile(gotoken.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range src.Imports {
			for _, bad := range forbidden {
				// The push adapter is the HTTP client of the critical lane (it has no AI or
				// meter import: those stay forbidden for it too). It is the one file allowed net/http.
				if f == "jobs_push.go" && bad == "net/http" {
					continue
				}
				if strings.Contains(imp.Path.Value, bad) {
					t.Errorf("%s imports %s: a critical job must not depend on it", f, imp.Path.Value)
				}
			}
		}
	}
	if checked < 5 {
		t.Fatalf("only %d jobs_*.go files checked", checked)
	}
}
