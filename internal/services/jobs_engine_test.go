package services

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services/jobpermit"
)

// GYST-200 J1: the engine's rules in one process (the crash tests are in
// jobs_crash_test.go). Fictional kinds and keys only.

type engineFixture struct {
	*jobsEnv
	E   *JobEngine
	P   *jobsProvider
	At  time.Time
	Ad  *fakeAdapter
	ctx context.Context
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	env := newJobsEnv(t)
	f := &engineFixture{jobsEnv: env, At: time.Unix(1796020000, 0), ctx: context.Background()}
	f.P = newJobsProvider(t, nil)
	f.E = NewJobEngine(env.Repo, env.Mark, func() time.Time { return f.At }, 30*time.Second)
	f.Ad = &fakeAdapter{url: f.P.srv.URL}
	f.E.RegisterAdapter(f.Ad)
	probeKinds(t, f.E, time.Minute)
	f.E.SetGate(env.Gate)
	return f
}

func (f *engineFixture) run(t *testing.T) bool {
	t.Helper()
	ran, err := f.E.ClaimAndRun(f.ctx, repository.LaneNormal)
	if err != nil {
		t.Fatal(err)
	}
	return ran
}

func (f *engineFixture) effectJob(t *testing.T, i int) int64 {
	return addProbeJob(t, f.Repo, i, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.At, f.At.Add(10*time.Hour))
}

func (f *engineFixture) jobState(id int64) (string, string) {
	var st string
	var code sql.NullString
	f.DB.QueryRow(`SELECT state, code FROM jobs WHERE id=?`, id).Scan(&st, &code)
	return st, code.String
}

// c2: a normal send reaches the provider once and the job is done; running
// the claim loop again sends nothing.
func TestJobEngineSendsOnce(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	f := newEngineFixture(t)
	id := f.effectJob(t, 1)
	if !f.run(t) {
		t.Fatal("nothing claimed")
	}
	if st, _ := f.jobState(id); st != "done" {
		t.Fatalf("job is %s", st)
	}
	if f.run(t) || f.run(t) {
		t.Fatal("a finished job was claimed again")
	}
	if keys, doubled := f.P.counts(); keys != 1 || doubled != 0 || f.P.total() != 1 {
		t.Fatalf("provider saw %d keys, %d doubled, %d requests", keys, doubled, f.P.total())
	}
	// the mark followed the number
	m, err := f.Mark.Read()
	if err != nil || m.Seq != 1 {
		t.Fatalf("mark = %+v %v, want seq 1", m, err)
	}
}

// c4: one row per outcome. 2xx sent; 3xx, 4xx, 5xx and connection failures
// after the request may have left are unknown and never re-sent blind.
func TestJobEngineOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		state  string
		code   string
		job    string
	}{
		{"2xx", 201, "sent", "ok", "done"},
		{"3xx", 307, "unknown", "status", "unknown"},
		{"4xx", 404, "unknown", "status", "unknown"},
		{"5xx", 500, "unknown", "status", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t)
			f.P.status.Store(int32(tc.status))
			f.Ad.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			id := f.effectJob(t, 1)
			f.run(t)
			var st, code string
			f.DB.QueryRow(`SELECT state, coalesce(code,'') FROM job_effects WHERE job_id=?`, id).Scan(&st, &code)
			js, _ := f.jobState(id)
			if st != tc.state || code != tc.code || js != tc.job {
				t.Fatalf("effect %s/%s job %s; want %s/%s job %s", st, code, js, tc.state, tc.code, tc.job)
			}
			f.At = f.At.Add(10 * time.Minute)
			f.run(t)
			if f.P.total() != 1 {
				t.Fatalf("provider saw %d requests, want 1 (never re-sent blind)", f.P.total())
			}
		})
	}
}

// c4: timeout and reset after the request left, and a context cancelled
// mid-call, are all unknown; a refused connection (nothing sent) is
// not_connected and gets exactly one new attempt with the same client key.
func TestJobEngineTimeoutResetCancel(t *testing.T) {
	t.Parallel()
	t.Run("timeout", func(t *testing.T) {
		f := newEngineFixture(t)
		f.P.delay = func() time.Duration { return 400 * time.Millisecond }
		f.Ad.client = &http.Client{Timeout: 100 * time.Millisecond}
		id := f.effectJob(t, 1)
		f.run(t)
		if st, _ := f.jobState(id); st != "unknown" {
			t.Fatalf("job %s, want unknown", st)
		}
	})
	t.Run("reset after the body", func(t *testing.T) {
		f := newEngineFixture(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close() // dropped after the request was read
		}))
		defer srv.Close()
		f.Ad.url = srv.URL
		id := f.effectJob(t, 1)
		f.run(t)
		f.At = f.At.Add(time.Hour)
		f.run(t)
		if st, _ := f.jobState(id); st != "unknown" || hits.Load() != 1 {
			t.Fatalf("job %s hits %d, want unknown and 1", st, hits.Load())
		}
	})
	t.Run("cancel mid-call", func(t *testing.T) {
		f := newEngineFixture(t)
		// The provider signals once it has counted the request, then holds the
		// reply; the cancel fires only after that signal, so the request has
		// provably left no matter how slow claiming is on a loaded machine.
		inCall := make(chan struct{})
		var once sync.Once
		f.P.delay = func() time.Duration {
			once.Do(func() { close(inCall) })
			return 500 * time.Millisecond
		}
		ctx, cancel := context.WithCancel(context.Background())
		f.ctx = ctx
		id := f.effectJob(t, 1)
		go func() {
			select {
			case <-inCall:
			case <-time.After(10 * time.Second): // test's own bound; never hang
			}
			cancel()
		}()
		f.E.ClaimAndRun(ctx, repository.LaneNormal)
		f.ctx = context.Background()
		f.At = f.At.Add(time.Hour)
		f.run(t)
		st, _ := f.jobState(id)
		if st != "unknown" || f.P.total() != 1 {
			t.Fatalf("job %s requests %d, want unknown and 1", st, f.P.total())
		}
	})
	t.Run("not connected gets one new attempt", func(t *testing.T) {
		f := newEngineFixture(t)
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		dead := "http://" + l.Addr().String()
		l.Close() // nothing listens: the dial fails, no byte left
		f.Ad.url = dead
		f.Ad.client = &http.Client{}
		// the test adapter maps a dial error like the real one will (GetConn rule): not connected
		notConn := &dialAdapter{fakeAdapter: f.Ad}
		f.E.RegisterAdapter(notConn)
		id := f.effectJob(t, 1)
		f.run(t)
		if st, _ := f.jobState(id); st != "ready" {
			t.Fatalf("after attempt 1 the job is %s, want ready for attempt 2", st)
		}
		f.At = f.At.Add(2 * time.Minute)
		f.run(t)
		st, _ := f.jobState(id)
		attempts := n1(f.DB, `SELECT count(*) FROM job_effects WHERE job_id=?`, id)
		same := n1(f.DB, `SELECT count(DISTINCT client_key) FROM job_effects WHERE job_id=?`, id)
		if st != "failed" || attempts != 2 || same != 1 {
			t.Fatalf("job %s attempts %d distinct keys %d, want failed 2 1", st, attempts, same)
		}
	})
}

// dialAdapter reports a refused dial as not_connected, anything else as the wrapped adapter does.
type dialAdapter struct{ *fakeAdapter }

func (a *dialAdapter) Name() string { return "fake" }
func (a *dialAdapter) Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult {
	if err := p.Use(); err != nil {
		return UnknownResult("late")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.url+"/send?k="+e.Client, strings.NewReader("x"))
	_, err := a.client.Do(req)
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return NotConnected()
	}
	return UnknownResult("timeout")
}

// A panic in an adapter is unknown (the call may have gone out), never a guess.
type panicAdapter struct{ fakeAdapter }

func (a *panicAdapter) Send(context.Context, *jobpermit.Permit, repository.Effect) SendResult {
	panic("secret-looking-value")
}

func TestJobEngineAdapterPanicIsUnknown(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.E.RegisterAdapter(&panicAdapter{fakeAdapter{name: "fake"}})
	id := f.effectJob(t, 1)
	f.run(t)
	if st, _ := f.jobState(id); st != "unknown" {
		t.Fatalf("job %s, want unknown", st)
	}
	var code string
	f.DB.QueryRow(`SELECT code FROM job_effects WHERE job_id=?`, id).Scan(&code)
	if code != "panic" {
		t.Fatalf("code %q", code)
	}
}

// c4: the provider query. found sends the job to done; absent ends it failed
// and listed with no new attempt, ever; an error keeps it unknown and counts.
func TestJobEngineQueryReconciles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ans  QueryAnswer
		err  error
		job  string
		eff  string
	}{
		{"found", QueryFound, nil, "done", "sent"},
		{"absent", QueryAbsent, nil, "failed", "not_sent"},
		{"error", 0, errors.New("provider down"), "unknown", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t)
			f.P.status.Store(500)
			f.Ad.query = func(repository.Effect) (QueryAnswer, error) { return tc.ans, tc.err }
			id := f.effectJob(t, 1)
			f.run(t)
			if n, _ := f.E.ReconcileUnknown(f.ctx); n != 0 {
				t.Fatalf("asked before the first check was due: %d", n)
			}
			f.At = f.At.Add(61 * time.Second)
			f.E.ReconcileUnknown(f.ctx)
			var st string
			f.DB.QueryRow(`SELECT state FROM job_effects WHERE job_id=?`, id).Scan(&st)
			js, _ := f.jobState(id)
			if st != tc.eff || js != tc.job {
				t.Fatalf("effect %s job %s, want %s %s", st, js, tc.eff, tc.job)
			}
			if tc.name == "error" {
				if n1(f.DB, `SELECT checks FROM job_effects WHERE job_id=?`, id) != 1 {
					t.Fatal("the failed check was not counted")
				}
			}
			f.At = f.At.Add(48 * time.Hour)
			f.run(t)
			if f.P.total() != 1 {
				t.Fatalf("%d requests, want 1: a query answer never re-sends", f.P.total())
			}
		})
	}
}

// The check schedule: 1, 5, 30 min, then each six-hour slot for 24 h, then listed only.
func TestUnknownCheckSchedule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		checks int
		age    time.Duration
		due    bool
	}{
		{0, 30 * time.Second, false}, {0, time.Minute, true}, {1, 4 * time.Minute, false}, {1, 5 * time.Minute, true},
		{2, 29 * time.Minute, false}, {2, 30 * time.Minute, true}, {3, 5 * time.Hour, false}, {3, 6 * time.Hour, true},
		{6, 24 * time.Hour, true}, {7, 100 * time.Hour, false},
	} {
		if got := unknownCheckDue(tc.checks, tc.age); got != tc.due {
			t.Errorf("checks %d age %v: due %v, want %v", tc.checks, tc.age, got, tc.due)
		}
	}
}

// N2: an answer is written only after the mark has been raised past the row's
// number; a failed raise writes no answer and the row stays unknown.
func TestJobEngineAnswerRaisesMarkFirst(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.P.status.Store(500)
	f.Ad.query = func(repository.Effect) (QueryAnswer, error) { return QueryFound, nil }
	id := f.effectJob(t, 1)
	f.run(t)
	f.At = f.At.Add(61 * time.Second)
	// make the mark unusable: a foreign id
	other := NewMark(f.Dir)
	if err := other.Create(newMarkID(), 5); err != nil {
		t.Fatal(err)
	}
	f.E.ReconcileUnknown(f.ctx)
	var st string
	f.DB.QueryRow(`SELECT state FROM job_effects WHERE job_id=?`, id).Scan(&st)
	if st != "unknown" {
		t.Fatalf("a row was answered although the mark could not be raised: %s", st)
	}
}

// c7: failures retry with the backoff 1m, 5m, 30m, 2h, 6h and the sixth ends the job.
func TestJobEngineBackoffAndSixTries(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	failing := JobKind{Name: "probe.fail", Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: time.Minute,
		Run: func(context.Context, *repository.Job) error { return errors.New("boom") }}
	if err := f.E.Register(failing); err != nil {
		t.Fatal(err)
	}
	id, _, err := f.Repo.EnqueueJob(f.ctx, repository.JobSpec{Kind: "probe.fail", Lane: "normal", Class: "read", DedupeKey: "fail:1", Origin: "service", Due: f.At, Now: f.At})
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}
	for i, w := range want {
		if !f.run(t) {
			t.Fatalf("try %d: nothing claimed", i+1)
		}
		var next string
		f.DB.QueryRow(`SELECT next_at FROM jobs WHERE id=?`, id).Scan(&next)
		if got := next[:19]; got != f.At.Add(w).UTC().Format("2006-01-02T15:04:05") {
			t.Fatalf("try %d: next_at %s, want now+%v", i+1, next, w)
		}
		f.At = f.At.Add(w - time.Second)
		if f.run(t) {
			t.Fatalf("try %d: claimed one second early", i+1)
		}
		f.At = f.At.Add(time.Second)
	}
	f.run(t)
	if st, _ := f.jobState(id); st != "failed" {
		t.Fatalf("after six failures the job is %s", st)
	}
	if n1(f.DB, `SELECT failures FROM jobs WHERE id=?`, id) != 6 {
		t.Fatal("failures != 6")
	}
}

// A panic in a read job is a failure, with no panic value stored or logged.
func TestJobEnginePanicIsFailureWithoutValue(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.E.Register(JobKind{Name: "probe.panic", Lane: "normal", Class: "read", MaxRun: time.Minute, Run: func(context.Context, *repository.Job) error { panic("token=abc123") }})
	id, _, _ := f.Repo.EnqueueJob(f.ctx, repository.JobSpec{Kind: "probe.panic", Lane: "normal", Class: "read", DedupeKey: "panic:1", Origin: "service", Due: f.At, Now: f.At})
	f.run(t)
	var code string
	var failures int
	f.DB.QueryRow(`SELECT coalesce(code,''), failures FROM jobs WHERE id=?`, id).Scan(&code, &failures)
	if code != "panic" || failures != 1 {
		t.Fatalf("code %q failures %d", code, failures)
	}
	var dump string
	f.DB.QueryRow(`SELECT group_concat(coalesce(code,''), ' ') FROM jobs`).Scan(&dump)
	if strings.Contains(dump, "abc123") {
		t.Fatal("panic value reached a row")
	}
}

// Expiry beats a retry: a failing effect job that expired ends expired.
func TestJobEngineExpiryBeatsRetry(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.E.Register(JobKind{Name: "probe.fail2", Lane: "normal", Class: "effect", MaxRun: time.Minute, Adapter: "fake"})
	// An effect job whose adapter is missing is unknown at send; use a read job with expiry instead.
	id, _, _ := f.Repo.EnqueueJob(f.ctx, repository.JobSpec{Kind: "probe.effect", Lane: "normal", Class: "effect", DedupeKey: "exp:1", Origin: "service",
		Due: f.At, Now: f.At, Expires: f.At.Add(30 * time.Second), Effects: []repository.EffectSpec{{Key: "exp:1:1", Adapter: "fake", ClientKey: token()}}})
	f.At = f.At.Add(time.Minute)
	f.run(t)
	if st, _ := f.jobState(id); st != "expired" {
		t.Fatalf("job %s, want expired", st)
	}
	if f.P.total() != 0 {
		t.Fatal("an expired job sent")
	}
}

// Kind registration refuses provider writes, approval kinds and AI kinds until 199 A2 (N5, N13).
func TestJobKindRegistrationRefuses(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	for _, k := range []JobKind{
		{Name: "mail.send", Lane: "normal", Class: "effect", MaxRun: time.Minute, Adapter: "fake", ProviderWrite: true},
		{Name: "calendar.write", Lane: "normal", Class: "effect", MaxRun: time.Minute, Adapter: "fake", Approval: true},
		{Name: "ai.estimate", Lane: "ai", Class: "effect", MaxRun: time.Minute, Adapter: "ai"},
		{Name: "Bad Name", Lane: "normal", Class: "internal", MaxRun: time.Minute, Tx: func(context.Context, *sql.Conn, *repository.Job) error { return nil }},
		{Name: "probe.nolimit", Lane: "normal", Class: "read", Run: func(context.Context, *repository.Job) error { return nil }},
		{Name: "probe.effect", Lane: "normal", Class: "effect", MaxRun: time.Minute, Adapter: "fake"},
	} {
		if err := f.E.Register(k); err == nil {
			t.Errorf("kind %q was accepted", k.Name)
		}
	}
	f.E.AllowAIKinds()
	if err := f.E.Register(JobKind{Name: "ai.estimate", Lane: "ai", Class: "effect", MaxRun: time.Minute, Adapter: "ai"}); err != nil {
		t.Errorf("AI kind refused although allowed: %v", err)
	}
}

// Closed sends: effect kinds are not claimable, DB-only work runs.
func TestJobEngineClosedGateRunsOnlyDBWork(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.E.SetGate(SendsGate{Open: false, Reason: ClosedNoFile})
	eid := f.effectJob(t, 1)
	iid := addProbeJob(t, f.Repo, 2, "probe.internal", "normal", "internal", 0, f.At, f.At)
	f.run(t)
	f.run(t)
	if st, _ := f.jobState(iid); st != "done" {
		t.Fatalf("DB-only job %s", st)
	}
	if st, _ := f.jobState(eid); st != "ready" || f.P.total() != 0 || n1(f.DB, `SELECT attempts FROM jobs WHERE id=?`, eid) != 0 {
		t.Fatalf("effect job %s requests %d with sends closed (it must not even be claimed)", st, f.P.total())
	}
}

// A lost owner stops: renewal says no, every step changes 0 rows.
func TestJobLostOwnerChangesNothing(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	id := f.effectJob(t, 1)
	j, err := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.effect"}, 30*time.Second, token())
	if err != nil || j == nil || j.ID != id {
		t.Fatal(j, err)
	}
	// the lease ends; another owner claims
	f.At = f.At.Add(31 * time.Second)
	j2, err := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.effect"}, 30*time.Second, token())
	if err != nil || j2 == nil {
		t.Fatal(j2, err)
	}
	if ok, _ := f.Repo.RenewJob(f.ctx, j.ID, j.ClaimToken, f.At, 30*time.Second); ok {
		t.Fatal("the lost owner renewed the new owner's lease")
	}
	if _, err := f.Repo.BeginSend(f.ctx, j.ID, j.ClaimToken, f.At); !errors.Is(err, repository.ErrJobLost) {
		t.Fatalf("the lost owner began a send: %v", err)
	}
	if _, err := f.Repo.FinishEffectJob(f.ctx, j.ID, j.ClaimToken, f.At); !errors.Is(err, repository.ErrJobLost) {
		t.Fatalf("the lost owner finished the job: %v", err)
	}
	if err := f.Repo.CompleteJob(f.ctx, j.ID, j.ClaimToken, f.At, nil); !errors.Is(err, repository.ErrJobLost) {
		t.Fatalf("the lost owner completed the job: %v", err)
	}
	if _, err := f.Repo.FailJobTry(f.ctx, j.ID, j.ClaimToken, "error", f.At); !errors.Is(err, repository.ErrJobLost) {
		t.Fatalf("the lost owner failed the job: %v", err)
	}
	if st, _ := f.jobState(id); st != "running" {
		t.Fatalf("the new owner's job is %s", st)
	}
}

// A settle with another claim's token changes nothing, even on a sending row.
func TestJobSettleNeedsTheSendingClaim(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.effectJob(t, 1)
	tok := token()
	j, _ := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.effect"}, 30*time.Second, tok)
	eff, err := f.Repo.BeginSend(f.ctx, j.ID, tok, f.At)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.Repo.SettleEffect(f.ctx, eff.ID, token(), "sent", "ok", f.At); err != nil || ok {
		t.Fatalf("settled by another token: ok=%v err=%v", ok, err)
	}
	if ok, err := f.Repo.SettleEffect(f.ctx, eff.ID, tok, "sent", "ok", f.At); err != nil || !ok {
		t.Fatalf("settle by the owner: ok=%v err=%v", ok, err)
	}
}

// C6: lost leases do not use the six tries; the 20th is spaced 10 minutes; the 50th fails.
func TestJobLostLeasesAreNotTries(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	id := addProbeJob(t, f.Repo, 1, "probe.internal", "normal", "internal", 0, f.At, f.At)
	for i := 1; i <= 19; i++ {
		j, err := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.internal"}, 30*time.Second, token())
		if err != nil || j == nil {
			t.Fatalf("claim %d: %v %v", i, j, err)
		}
		f.At = f.At.Add(31 * time.Second)
	}
	if n1(f.DB, `SELECT failures FROM jobs WHERE id=?`, id) != 0 {
		t.Fatal("lost leases counted as failures")
	}
	// the 20th claim is allowed; the 21st waits ten minutes after the lease ended
	j, _ := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.internal"}, 30*time.Second, token())
	if j == nil {
		t.Fatal("20th claim refused")
	}
	f.At = f.At.Add(31 * time.Second)
	if j, _ := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.internal"}, 30*time.Second, token()); j != nil {
		t.Fatal("21st claim came before the 10 minute gap")
	}
	f.At = f.At.Add(10 * time.Minute)
	if j, _ := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.internal"}, 30*time.Second, token()); j == nil {
		t.Fatal("21st claim refused after the gap")
	}
	// run it up to 50
	for n1(f.DB, `SELECT attempts FROM jobs WHERE id=?`, id) < 50 {
		f.At = f.At.Add(11 * time.Minute)
		if j, _ := f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.internal"}, 30*time.Second, token()); j == nil {
			break
		}
	}
	f.At = f.At.Add(11 * time.Minute)
	f.Repo.ClaimJob(f.ctx, f.At, "normal", []string{"probe.internal"}, 30*time.Second, token())
	if st, code := f.jobState(id); st != "failed" || code != "lost" {
		t.Fatalf("after 50 lost leases: %s/%s", st, code)
	}
}

// The DB-only work and the end of the job commit together: when the work
// fails nothing of it stays and the job is retried.
func TestJobInternalWorkAndEndAreOneTransaction(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	boom := true
	f.E.Register(JobKind{Name: "probe.atomic", Lane: "normal", Class: "internal", MaxRun: time.Minute,
		Tx: func(ctx context.Context, conn *sql.Conn, j *repository.Job) error {
			conn.ExecContext(ctx, `INSERT INTO probe_runs (job_id) VALUES (?)`, j.ID)
			if boom {
				return errors.New("after the write")
			}
			return nil
		}})
	id, _, _ := f.Repo.EnqueueJob(f.ctx, repository.JobSpec{Kind: "probe.atomic", Lane: "normal", Class: "internal", DedupeKey: "atomic:1", Origin: "service", Due: f.At, Now: f.At})
	f.run(t)
	if n1(f.DB, `SELECT count(*) FROM probe_runs WHERE job_id=?`, id) != 0 {
		t.Fatal("the work stayed although it failed")
	}
	if st, _ := f.jobState(id); st != "ready" {
		t.Fatalf("job %s", st)
	}
	boom = false
	f.At = f.At.Add(2 * time.Minute)
	f.run(t)
	if n1(f.DB, `SELECT count(*) FROM probe_runs WHERE job_id=?`, id) != 1 {
		t.Fatal("not exactly once")
	}
}

// Enqueue with the same dedupe key is not an error and makes no second job.
func TestJobEnqueueDedupes(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a := addProbeJob(t, f.Repo, 1, "probe.internal", "normal", "internal", 0, f.At, f.At)
	b := addProbeJob(t, f.Repo, 1, "probe.internal", "normal", "internal", 0, f.At, f.At)
	if a != b || n1(f.DB, `SELECT count(*) FROM jobs`) != 1 {
		t.Fatalf("ids %d %d", a, b)
	}
}

// Enqueue takes the caller's immediateTx connection: a business change and its
// job commit together. Here the caller's transaction fails after the enqueue.
func TestJobEnqueueRollsBackWithCaller(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	conn, err := f.DB.Conn(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.ExecContext(f.ctx, "BEGIN IMMEDIATE")
	if _, _, err := repository.EnqueueJobTx(f.ctx, conn, repository.JobSpec{Kind: "probe.internal", Lane: "normal", Class: "internal", DedupeKey: "tx:1", Origin: "service", Due: f.At, Now: f.At}); err != nil {
		t.Fatal(err)
	}
	conn.ExecContext(f.ctx, "ROLLBACK")
	if n1(f.DB, `SELECT count(*) FROM jobs`) != 0 {
		t.Fatal("the job outlived the caller's rollback")
	}
}

// N7: an AI job is an effect job with adapter 'ai'. A refusal before any call
// (ledger, breaker, price, label) is not_sent 'refused' and the job fails with
// no new attempt; anything untyped, a panic or a lost context is unknown.
type aiFake struct{ result func() SendResult }

func (a aiFake) Name() string { return "ai" }
func (a aiFake) Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult {
	if err := p.Use(); err != nil {
		return UnknownResult("late")
	}
	return a.result()
}
func (aiFake) Query(context.Context, repository.Effect) (QueryAnswer, error) { return 0, ErrNoQuery }

func TestJobAIJobsAreEffectJobs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, job, eff, code string
		res                  func() SendResult
	}{
		{"settled", "done", "sent", "ok", SentOK},
		{"refused by the ledger", "failed", "not_sent", "refused", Refused},
		{"untyped error", "unknown", "unknown", "meter", func() SendResult { return UnknownResult("meter") }},
		{"panic in the meter", "unknown", "unknown", "panic", func() SendResult { panic("x") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t)
			f.E.AllowAIKinds()
			f.E.RegisterAdapter(aiFake{tc.res})
			if err := f.E.Register(JobKind{Name: "probe.ai", Lane: "ai", Class: "effect", MaxRun: 2 * time.Minute, Adapter: "ai"}); err != nil {
				t.Fatal(err)
			}
			id, _, err := f.Repo.EnqueueJob(f.ctx, repository.JobSpec{Kind: "probe.ai", Lane: "ai", Class: "effect", DedupeKey: "ai:1", Origin: "service", Due: f.At, Now: f.At,
				Expires: f.At.Add(time.Hour), Effects: []repository.EffectSpec{{Key: "ai:1:1", Adapter: "ai", ClientKey: token()}}})
			if err != nil {
				t.Fatal(err)
			}
			f.E.ClaimAndRun(f.ctx, "ai")
			var es, ec string
			f.DB.QueryRow(`SELECT state, coalesce(code,'') FROM job_effects WHERE job_id=?`, id).Scan(&es, &ec)
			js, _ := f.jobState(id)
			if js != tc.job || es != tc.eff || ec != tc.code {
				t.Fatalf("job %s effect %s/%s, want %s %s/%s", js, es, ec, tc.job, tc.eff, tc.code)
			}
			f.At = f.At.Add(time.Hour)
			f.E.ClaimAndRun(f.ctx, "ai")
			if n1(f.DB, `SELECT count(*) FROM job_effects WHERE job_id=?`, id) != 1 {
				t.Fatal("a second attempt was planned")
			}
		})
	}
}

// GYST-200 c4 (engine part, fake provider; the push adapter is J4): a real
// HTTP timeout after the request left makes the effect unknown; a later
// provider query over HTTP resolves it, and nothing is ever sent again. The
// "arrived" case answers found (job done), the "lost" case answers absent
// (not sent, job failed, still not re-sent).
func TestJobEngineTimeoutThenProviderQueryNeverResends(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, arrives, eff, job string }{
		{"arrived", "yes", "sent", "done"},
		{"lost", "no", "not_sent", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			arrived := map[string]int{}
			queries := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				k := r.URL.Query().Get("k")
				switch r.URL.Path {
				case "/send":
					if tc.arrives == "yes" {
						mu.Lock()
						arrived[k]++
						mu.Unlock()
					}
					time.Sleep(400 * time.Millisecond) // longer than the client's timeout
				case "/query":
					mu.Lock()
					queries++
					n := arrived[k]
					mu.Unlock()
					if n == 0 {
						w.WriteHeader(404)
					}
				}
			}))
			defer srv.Close()
			f := newEngineFixture(t)
			ad := &fakeAdapter{url: srv.URL, client: &http.Client{Timeout: 80 * time.Millisecond}}
			ad.query = func(e repository.Effect) (QueryAnswer, error) {
				resp, err := http.Get(srv.URL + "/query?k=" + e.Client)
				if err != nil {
					return 0, err
				}
				resp.Body.Close()
				if resp.StatusCode == 404 {
					return QueryAbsent, nil
				}
				return QueryFound, nil
			}
			f.E.RegisterAdapter(ad)
			id := f.effectJob(t, 1)
			f.run(t)
			if st := effectStateOf(f.DB, id); st != "unknown" {
				t.Fatalf("after the timeout the effect is %q, want unknown", st)
			}
			f.At = f.At.Add(61 * time.Second)
			if n, _ := f.E.ReconcileUnknown(f.ctx); n != 1 {
				t.Fatalf("checks made = %d, want 1", n)
			}
			js, _ := f.jobState(id)
			if st := effectStateOf(f.DB, id); st != tc.eff || js != tc.job {
				t.Fatalf("after the query: effect %s job %s, want %s %s", st, js, tc.eff, tc.job)
			}
			for i := 0; i < 5; i++ { // restarts and days later: never sent again
				f.At = f.At.Add(26 * time.Hour)
				f.run(t)
				f.E.ReconcileUnknown(f.ctx)
			}
			mu.Lock()
			defer mu.Unlock()
			if tc.arrives == "yes" && arrived[f.clientKeyOf(t, id)] != 1 {
				t.Fatalf("provider saw the key %d times, want 1", arrived[f.clientKeyOf(t, id)])
			}
			if queries != 1 {
				t.Fatalf("provider queried %d times, want 1 (a resolved effect is not asked again)", queries)
			}
		})
	}
}

func effectStateOf(d *sql.DB, jobID int64) (s string) {
	d.QueryRow(`SELECT state FROM job_effects WHERE job_id = ?`, jobID).Scan(&s)
	return
}

func (f *engineFixture) clientKeyOf(t *testing.T, jobID int64) (k string) {
	t.Helper()
	f.DB.QueryRow(`SELECT client_key FROM job_effects WHERE job_id = ?`, jobID).Scan(&k)
	return
}
