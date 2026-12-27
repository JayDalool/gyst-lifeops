package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services/jobpermit"
)

// GYST-200 GATE J1-8 (disk full and failed commit) and GATE J2-2 (the AI
// meter). Fictional data only.

// ---- J1-8: a full disk at each step of the mark file write ----

func effectState(d *sql.DB, key string) string {
	var s string
	d.QueryRow(`SELECT state FROM job_effects WHERE effect_key = ?`, key).Scan(&s)
	return s
}

// A full disk at any step of the mark file: the effect is committed 'sending'
// (the row exists before the file), the file is never torn or lowered, the
// provider is never called, the effect ends 'unknown', and once space is back
// a later start check removes the leftover temp file and sends work again.
func TestJobsDiskFullAtEachMarkStep(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	for _, step := range []string{"temp", "write", "fsync", "rename", "dirsync"} {
		t.Run(step, func(t *testing.T) {
			f := newEngineFixture(t)
			before, err := f.Mark.Read()
			if err != nil {
				t.Fatal(err)
			}
			f.Mark.Fault = func(s string) error {
				if s == step {
					return errors.New("no space left on device")
				}
				return nil
			}
			addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(time.Hour))
			f.run(t)
			if n := f.P.total(); n != 0 {
				t.Fatalf("step %s: %d requests reached the provider with the mark unwritten", step, n)
			}
			if st := effectState(f.DB, "probe:1:1"); st != "unknown" {
				t.Fatalf("step %s: effect is %q, want unknown", step, st)
			}
			after, err := f.Mark.Read()
			if err != nil {
				t.Fatalf("step %s: the mark file is torn: %v", step, err)
			}
			if after.Seq < before.Seq || after.ID != before.ID {
				t.Fatalf("step %s: the mark was lowered or replaced: %+v then %+v", step, before, after)
			}
			// Space is back: the unknown effect is never sent again, new work is.
			f.Mark.Fault = nil
			f.At = f.At.Add(2 * time.Minute)
			addProbeJob(t, f.Repo, 2, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(time.Hour))
			for i := 0; i < 4; i++ {
				f.run(t)
				f.At = f.At.Add(time.Minute)
			}
			keys, doubled := f.P.counts()
			if keys != 1 || doubled != 0 || effectState(f.DB, "probe:2:1") != "sent" || effectState(f.DB, "probe:1:1") != "unknown" {
				t.Fatalf("step %s: after recovery keys=%d doubled=%d e1=%s e2=%s", step, keys, doubled, effectState(f.DB, "probe:1:1"), effectState(f.DB, "probe:2:1"))
			}
			// A leftover temp file (a crash between create and rename) goes at start.
			stale := f.Mark.Path() + ".deadbeef.tmp"
			os.WriteFile(stale, []byte("x"), 0o600)
			if _, err := StartCheck(context.Background(), f.Repo, f.Mark, f.At, false); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(stale); err == nil {
				t.Fatalf("step %s: the leftover temp file survived the start check", step)
			}
		})
	}
}

// A real read-only folder (the OS error, not an injected one) at the file
// create behaves the same: no request, effect unknown.
func TestJobsDiskFullRealFolderError(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root ignores folder modes")
	}
	f := newEngineFixture(t)
	addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(time.Hour))
	os.Chmod(f.Dir, 0o500)
	defer os.Chmod(f.Dir, 0o700)
	f.run(t)
	os.Chmod(f.Dir, 0o700)
	if f.P.total() != 0 || effectState(f.DB, "probe:1:1") != "unknown" {
		t.Fatalf("requests=%d state=%s", f.P.total(), effectState(f.DB, "probe:1:1"))
	}
}

// ---- J1-8: a failed COMMIT ----

// failCommitOn makes COMMIT fail for any change that sets an effect to state:
// the trigger writes a row whose deferred foreign key has no parent, so the
// statement succeeds and only the commit is refused. This is the failure a
// full disk gives at the commit.
func failCommitOn(t *testing.T, d *sql.DB, state string) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE probe_parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE probe_child (id INTEGER NOT NULL REFERENCES probe_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
		fmt.Sprintf(`CREATE TRIGGER probe_commit_fault AFTER UPDATE OF state ON job_effects WHEN NEW.state = '%s' BEGIN INSERT INTO probe_child (id) VALUES (999); END`, state),
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// The sending commit fails: the row is not 'sending', so no mark and no
// request. The failure is a try (a store error), the job comes back.
func TestJobsFailedCommitAtSending(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	failCommitOn(t, f.DB, "sending")
	addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(time.Hour))
	f.run(t)
	if f.P.total() != 0 {
		t.Fatalf("a request was made although the sending row never committed")
	}
	if st := effectState(f.DB, "probe:1:1"); st != "planned" {
		t.Fatalf("effect is %q after a failed sending commit, want planned (rolled back)", st)
	}
}

// The settle commit fails after the request went out: the row stays
// 'sending', recovery makes it unknown, and it is never sent again.
func TestJobsFailedCommitAtSettle(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	failCommitOn(t, f.DB, "sent")
	addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(time.Hour))
	f.run(t)
	if f.P.total() != 1 {
		t.Fatalf("requests = %d, want 1", f.P.total())
	}
	if st := effectState(f.DB, "probe:1:1"); st != "sending" {
		t.Fatalf("effect is %q, want sending (the settle commit failed, so it must not read as sent)", st)
	}
	for i := 0; i < 5; i++ {
		f.At = f.At.Add(31 * time.Second)
		f.run(t)
	}
	if _, doubled := f.P.counts(); doubled != 0 || f.P.total() != 1 {
		t.Fatalf("sent again: total %d", f.P.total())
	}
	if st := effectState(f.DB, "probe:1:1"); st != "unknown" {
		t.Fatalf("effect is %q after recovery, want unknown", st)
	}
}

// A real SQLITE_FULL (the page limit): new work cannot be written, an effect
// already in the database is still sent at most once (its updates are in
// place), and everything goes on when space is back.
func TestJobsPageLimitFull(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.DB.SetMaxOpenConns(1)
	addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(time.Hour))
	var pages int
	f.DB.QueryRow(`PRAGMA page_count`).Scan(&pages)
	if _, err := f.DB.Exec(fmt.Sprintf(`PRAGMA max_page_count = %d`, pages)); err != nil {
		t.Fatal(err)
	}
	fills := 0
	for ; fills < 20000; fills++ {
		if _, err := f.DB.Exec(`INSERT INTO probe_runs (job_id) VALUES (1)`); err != nil {
			break
		}
	}
	if fills == 20000 {
		t.Fatal("the database never filled")
	}
	spec := func(i int) repository.JobSpec {
		return repository.JobSpec{Kind: "probe.effect", Lane: repository.LaneNormal, Class: repository.ClassEffect,
			DedupeKey: fmt.Sprintf("probe:%d", i), Origin: "service", Due: f.At, Now: f.At, Expires: f.At.Add(time.Hour),
			Effects: []repository.EffectSpec{{Key: fmt.Sprintf("probe:%d:1", i), Adapter: "fake", ClientKey: token()}}}
	}
	var werr error
	for i := 2; i < 400 && werr == nil; i++ { // more jobs than the last free page holds
		_, _, werr = f.Repo.EnqueueJob(f.ctx, spec(i))
	}
	if werr == nil || !strings.Contains(strings.ToLower(werr.Error()), "full") {
		t.Fatalf("new work was written into a full database: %v", werr)
	}
	for i := 0; i < 3; i++ {
		f.E.ClaimAndRun(f.ctx, repository.LaneNormal) // may or may not run; must never double
		f.At = f.At.Add(31 * time.Second)
	}
	if _, doubled := f.P.counts(); doubled != 0 {
		t.Fatal("a key was sent twice on a full database")
	}
	sentWhileFull := f.P.total()
	f.DB.Exec(`PRAGMA max_page_count = 1000000`)
	f.DB.Exec(`DELETE FROM probe_runs`)
	for i := 0; i < 12; i++ {
		f.At = f.At.Add(31 * time.Second)
		f.run(t)
	}
	if _, doubled := f.P.counts(); doubled != 0 {
		t.Fatal("a key was sent twice after space came back")
	}
	t.Logf("page limit: rows before full=%d, write error=%v, sent while full=%d, total after=%d", fills, werr, sentWhileFull, f.P.total())
	if f.P.total() < 1 {
		t.Fatal("work did not resume after space came back")
	}
}

// ---- J2-2: the AI meter (fake) in front of one provider send ----

var errMeterRefused = errors.New("meter refused: no row reserved") // stands for 199's typed refusal

// aiAdapter is the AI provider with a fake meter in front. Only the typed
// refusal is a safe "not sent"; any other error or a panic in the meter is
// unknown. Point names let a crash test stop it before, during and after.
type aiAdapter struct {
	url   string
	meter func(client string) error
	point func(string)
}

func (a *aiAdapter) Name() string { return "ai" }
func (a *aiAdapter) Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult {
	if a.meter != nil {
		if err := a.meter(e.Client); err != nil {
			if errors.Is(err, errMeterRefused) {
				return Refused()
			}
			return UnknownResult("meter")
		}
	}
	if err := p.Use(); err != nil {
		return UnknownResult("late")
	}
	if a.point != nil {
		a.point("before_send")
	}
	body := &pointReader{r: strings.NewReader(strings.Repeat("x", 4096)), point: a.point}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.url+"/send?k="+e.Client, body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return UnknownResult("timeout")
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		return SentOK()
	}
	return UnknownResult("status")
}
func (a *aiAdapter) Query(ctx context.Context, e repository.Effect) (QueryAnswer, error) {
	return 0, ErrNoQuery
}

// pointReader calls the "during_send" point while the request body is read:
// the request is under way and no answer has come back.
type pointReader struct {
	r     io.Reader
	point func(string)
	done  bool
}

func (p *pointReader) Read(b []byte) (int, error) {
	if !p.done && p.point != nil {
		p.done = true
		p.point("during_send")
	}
	return p.r.Read(b)
}

func aiKind(maxRun time.Duration) JobKind {
	return JobKind{Name: "probe.ai", Lane: repository.LaneAI, Class: repository.ClassEffect, MaxRun: maxRun, Adapter: "ai"}
}

func addAIJob(t *testing.T, repo *repository.Repository, i int, at time.Time) {
	t.Helper()
	_, _, err := repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: "probe.ai", Lane: repository.LaneAI, Class: repository.ClassEffect,
		DedupeKey: fmt.Sprintf("probe.ai:%d", i), Origin: "service", Due: at, Now: at, Expires: at.Add(10 * time.Hour),
		Effects: []repository.EffectSpec{{Key: fmt.Sprintf("probe.ai:%d:1", i), Adapter: "ai", ClientKey: token()}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestJobsAIKindsStillRefusedByDefault(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	if err := f.E.Register(aiKind(time.Minute)); err == nil {
		t.Fatal("an AI kind registered before GYST-199 A2 is live")
	}
}

// Meter outcomes: ok sends once; the typed refusal is not_sent with no
// request; an untyped error or a panic in the meter is unknown with no
// request, and neither is ever sent later.
func TestJobsAIMeterOutcomes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		meter        func(string) error
		state        string
		wantRequests int
	}{
		{"ok", func(string) error { return nil }, "sent", 1},
		{"typed_refusal", func(string) error { return fmt.Errorf("wrapped: %w", errMeterRefused) }, "not_sent", 0},
		{"untyped_error", func(string) error { return errors.New("db is locked") }, "unknown", 0},
		{"panic", func(string) error { panic("meter bug") }, "unknown", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newEngineFixture(t)
			f.E.AllowAIKinds()
			if err := f.E.Register(aiKind(time.Minute)); err != nil {
				t.Fatal(err)
			}
			f.E.RegisterAdapter(&aiAdapter{url: f.P.srv.URL, meter: c.meter})
			addAIJob(t, f.Repo, 1, f.At)
			for i := 0; i < 5; i++ {
				if _, err := f.E.ClaimAndRun(f.ctx, repository.LaneAI); err != nil {
					t.Fatal(err)
				}
				f.At = f.At.Add(31 * time.Second)
			}
			if st := effectState(f.DB, "probe.ai:1:1"); st != c.state {
				t.Fatalf("effect %q, want %q", st, c.state)
			}
			if n := f.P.total(); n != c.wantRequests {
				t.Fatalf("requests = %d, want %d", n, c.wantRequests)
			}
		})
	}
}

// Kill before, during and after the AI request: one send at most, the effect
// ends unknown after the restart, and no later start sends it again.
func TestJobsAIKillBeforeDuringAfter(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	at := time.Unix(1796020000, 0)
	p := newJobsProvider(t, nil)
	cf := filepath.Join(env.Dir, "clock")
	writeClock(t, cf, at)
	for i, k := range []string{"before_send", "during_send", "after_send"} {
		addAIJob(t, env.Repo, i+1, at)
		c := spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_AI=1", "JOBS_KILL="+k, "JOBS_KILLN=1")
		out, err := c.CombinedOutput()
		if err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("not killed at %s: %v %.300s", k, err, out)
		}
		at = at.Add(31 * time.Second)
		writeClock(t, cf, at)
		for r := 0; r < 3; r++ { // restarts: recovery, then idle
			spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_AI=1").Run()
			at = at.Add(31 * time.Second)
			writeClock(t, cf, at)
		}
		key := fmt.Sprintf("probe.ai:%d:1", i+1)
		if st := effectState(env.DB, key); st != "unknown" {
			t.Errorf("kill at %s: effect %q, want unknown", k, st)
		}
	}
	keys, doubled := p.counts()
	if doubled != 0 || keys > 3 || keys < 1 {
		t.Errorf("provider saw %d keys, %d of them twice", keys, doubled)
	}
	if got := p.total(); got != keys {
		t.Errorf("total requests %d for %d keys", got, keys)
	}
	t.Logf("AI kill before/during/after: keys reached the provider=%d doubled=%d", keys, doubled)
}
