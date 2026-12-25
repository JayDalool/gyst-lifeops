package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services/jobpermit"
)

// GYST-201 K4: jobs of a switched-off integration. Every name below is made up
// ("ia" and "ib" are test integrations, "probe.*" are test kinds). The schema is
// 200's real one, with its triggers.

type integEnv struct {
	*jobsEnv
	Gate *Integrations
	E    *JobEngine
	Clk  *fakeClock
}

func newIntegEnv(t *testing.T, lease time.Duration, real bool) *integEnv {
	t.Helper()
	env := newJobsEnv(t)
	store := &CredentialStore{Repo: env.Repo, Dir: filepath.Join(env.Dir, "credentials"), Now: time.Now}
	g, err := NewIntegrations(env.Repo, store, "ia", "ib")
	if err != nil {
		t.Fatal(err)
	}
	g.Now = time.Now
	g.Actor.ActorType, g.Actor.ActorRef, g.Actor.Ingress = AuditActorHuman, "owner", AuditIngressInternal
	if _, err := g.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	clk := &fakeClock{t: time.Now()}
	now := clk.Now
	if real {
		now = time.Now
	}
	e := NewJobEngine(env.Repo, env.Mark, now, lease)
	e.SetGate(env.Gate)
	e.SetIntegrations(g)
	g.SetEndJobs(e.EndJobsOfIntegration)
	return &integEnv{jobsEnv: env, Gate: g, E: e, Clk: clk}
}

func (x *integEnv) kind(t *testing.T, name, integ, class string, run func(context.Context, *repository.Job) error) {
	t.Helper()
	k := JobKind{Name: name, Lane: repository.LaneNormal, Class: class, MaxRun: time.Minute, Integration: integ, Adapter: "fake", Run: run}
	if class == repository.ClassEffect {
		k.Run = nil
	}
	if err := x.E.Register(k); err != nil {
		t.Fatal(err)
	}
}

func (x *integEnv) job(t *testing.T, i int, kind, class string, effects int) int64 {
	t.Helper()
	now := x.E.now()
	spec := repository.JobSpec{Kind: kind, Lane: repository.LaneNormal, Class: class, DedupeKey: fmt.Sprintf("ik:%d", i), Origin: "service", Due: now, Now: now}
	if class == repository.ClassEffect {
		spec.Expires = now.Add(time.Hour)
		for k := 1; k <= effects; k++ {
			spec.Effects = append(spec.Effects, repository.EffectSpec{Key: fmt.Sprintf("ik:%d:%d", i, k), Adapter: "fake", ClientKey: token()})
		}
	}
	id, _, err := x.Repo.EnqueueJob(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (x *integEnv) state(id int64) (job, code string) {
	x.DB.QueryRow(`SELECT state, coalesce(code, '') FROM jobs WHERE id = ?`, id).Scan(&job, &code)
	return
}

func (x *integEnv) effects(id int64, state, code string) int {
	return n1(x.DB, `SELECT count(*) FROM job_effects WHERE job_id = ? AND state = ? AND coalesce(code, '') = ?`, id, state, code)
}

func noRun(context.Context, *repository.Job) error { return nil }

// Registration: a kind may name an integration only when the engine has the
// gate, and only one the gate knows. (Before K4 no kind could carry one.)
func TestKindNamesOnlyAKnownIntegration(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	env := newJobsEnv(t)
	bare := NewJobEngine(env.Repo, env.Mark, time.Now, time.Second)
	k := JobKind{Name: "probe.read", Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: time.Minute, Run: noRun, Integration: "ia"}
	if err := bare.Register(k); err == nil {
		t.Fatal("a kind with an integration registered on an engine with no gate")
	}
	x := newIntegEnv(t, time.Second, true)
	k.Integration = "nope"
	if err := x.E.Register(k); err == nil {
		t.Fatal("an unknown integration registered")
	}
	k.Integration = "ia"
	if err := x.E.Register(k); err != nil {
		t.Fatalf("known integration refused: %v", err)
	}
}

// The revoke ends the open jobs of its integration and no other. A running job
// with a call in flight is left for lease recovery, which makes it unknown.
func TestRevokeEndsOnlyItsJobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, noRun)
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	x.kind(t, "probe.b_fx", "ib", repository.ClassEffect, nil)
	x.kind(t, "probe.free", "", repository.ClassRead, noRun)

	ready := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	readyFx := x.job(t, 2, "probe.a_fx", repository.ClassEffect, 2)
	other := x.job(t, 3, "probe.b_fx", repository.ClassEffect, 2)
	free := x.job(t, 4, "probe.free", repository.ClassRead, 0)
	idle := x.job(t, 5, "probe.a_fx", repository.ClassEffect, 1) // claimed, nothing sent yet
	sending := x.job(t, 6, "probe.a_fx", repository.ClassEffect, 2)
	// Claim the two running ones directly (the engine would, then work).
	for _, id := range []int64{idle, sending} {
		if _, err := x.DB.Exec(`UPDATE jobs SET state='running', claim_token=?, lease_until=?, attempts=1 WHERE id=?`,
			token(), clock.FormatInstant(x.Clk.Now().Add(30*time.Second)), id); err != nil {
			t.Fatal(err)
		}
	}
	var tok string
	x.DB.QueryRow(`SELECT claim_token FROM jobs WHERE id=?`, sending).Scan(&tok)
	if _, err := x.Repo.BeginSend(ctx, sending, tok, x.Clk.Now()); err != nil {
		t.Fatal(err)
	}

	if _, err := x.Gate.Revoke(ctx, "ia"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	for _, id := range []int64{ready, readyFx, idle} {
		if s, c := x.state(id); s != "held" || c != "gate_closed" {
			t.Errorf("job %d: %s %s, want held gate_closed", id, s, c)
		}
	}
	if n := x.effects(readyFx, "not_sent", "held"); n != 2 {
		t.Errorf("planned effects held: %d, want 2", n)
	}
	if n := x.effects(idle, "not_sent", "held"); n != 1 {
		t.Errorf("idle job effect: %d, want 1 held", n)
	}
	for _, id := range []int64{other, free} {
		if s, _ := x.state(id); s != "ready" {
			t.Errorf("job %d of another integration: %s, want ready", id, s)
		}
	}
	if n := x.effects(other, "planned", ""); n != 2 {
		t.Errorf("other integration's effects touched: %d planned", n)
	}
	if s, _ := x.state(sending); s != "running" {
		t.Errorf("job with a call in flight: %s, want running until its lease ends", s)
	}

	// Its lease is no longer renewed: past the lease the next claim's recovery
	// makes the send in doubt unknown and the job unknown, never sent again.
	x.Clk.Add(31 * time.Second)
	if _, err := x.E.ClaimAndRun(ctx, repository.LaneNormal); err != nil {
		t.Fatal(err)
	}
	if s, _ := x.state(sending); s != "unknown" {
		t.Errorf("sending job after its lease: %s, want unknown", s)
	}
	if n := x.effects(sending, "unknown", "crash"); n != 1 {
		t.Errorf("sending effect: %d unknown, want 1", n)
	}
	// The planned sibling of an unknown job is not sent either.
	if n := n1(x.DB, `SELECT count(*) FROM job_effects WHERE job_id = ? AND state = 'planned'`, sending); n != 0 {
		t.Errorf("planned effect left on an unknown job: %d", n)
	}
}

// A job made after the revoke (the next slot), and a job a restored database
// brings back, are held at the next claim, and turning on again re-opens nothing.
func TestClosedIntegrationHoldsLaterJobsAndTurnOnReopensNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	ran := 0
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, func(context.Context, *repository.Job) error { ran++; return nil })
	if _, err := x.Gate.Revoke(ctx, "ia"); err != nil {
		t.Fatal(err)
	}
	late := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	if r, err := x.E.ClaimAndRun(ctx, repository.LaneNormal); err != nil || r {
		t.Fatalf("claimed a job of a switched-off integration: %v %v", r, err)
	}
	if s, c := x.state(late); s != "held" || c != "gate_closed" {
		t.Fatalf("late job: %s %s", s, c)
	}
	if err := x.Gate.TurnOn(ctx, "ia"); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.E.ClaimAndRun(ctx, repository.LaneNormal); r {
		t.Fatal("a held job ran after turning on again")
	}
	if s, _ := x.state(late); s != "held" || ran != 0 {
		t.Fatalf("after turn on: %s, ran %d", s, ran)
	}
}

// The gate commits every time. A failing or refused end of jobs leaves the
// revoke unfinished (access stays off) and RetryPending finishes it.
func TestRevokeCommitsWhenJobsCannotEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, noRun)
	id := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	if _, err := x.DB.Exec(`CREATE TRIGGER refuse_hold BEFORE UPDATE ON jobs WHEN NEW.state = 'held' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := x.Gate.Revoke(ctx, "ia")
	if !errors.Is(err, ErrRevokeUnfinished) {
		t.Fatalf("revoke error %v, want unfinished", err)
	}
	if g, _ := x.Repo.GetGate(ctx, "ia"); g == nil || g.State != "revoked" {
		t.Fatalf("gate not committed: %+v", g)
	}
	if err := x.Gate.Allowed(ctx, "ia"); err == nil {
		t.Fatal("access on while the revoke is unfinished")
	}
	if s, _ := x.state(id); s != "ready" {
		t.Fatalf("job %s", s)
	}
	x.DB.Exec(`DROP TRIGGER refuse_hold`)
	x.Gate.RetryPending(ctx)
	if s, c := x.state(id); s != "held" || c != "gate_closed" {
		t.Fatalf("after retry: %s %s", s, c)
	}
	if err := x.Gate.TurnOn(ctx, "ia"); err != nil {
		t.Fatalf("revoke still pending after the retry: %v", err)
	}
}

// Gate check 3: a running job loses its work context when the gate closes, even
// if the end of jobs failed, within one renewal.
func TestRenewalStopsWhenGateCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 300*time.Millisecond, true)
	started, done := make(chan struct{}), make(chan struct{})
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, func(c context.Context, _ *repository.Job) error {
		close(started)
		<-c.Done() // a request that honours cancel
		close(done)
		return c.Err()
	})
	x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	// A failing end of jobs: only the renewal check can stop the work.
	x.Gate.SetEndJobs(func(context.Context, string) error { return errors.New("down") })
	go x.E.ClaimAndRun(ctx, repository.LaneNormal)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("job did not start")
	}
	x.Gate.Revoke(ctx, "ia")
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("work was not cancelled after the gate closed")
	}
}

// holdAdapter waits before Use, so a revoke can land between the sending
// commit and the call (gate check 4: Permit.Use).
type holdAdapter struct {
	reached, go_ chan struct{}
	calls        int
	useErr       error
}

func (a *holdAdapter) Name() string { return "fake" }
func (a *holdAdapter) Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult {
	close(a.reached)
	<-a.go_
	if a.useErr = p.Use(); a.useErr != nil {
		return UnknownResult("late")
	}
	a.calls++
	return SentOK()
}
func (a *holdAdapter) Query(context.Context, repository.Effect) (QueryAnswer, error) {
	return 0, ErrNoQuery
}

func TestPermitUseRefusesAfterRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, true)
	ad := &holdAdapter{reached: make(chan struct{}), go_: make(chan struct{})}
	x.E.RegisterAdapter(ad)
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	id := x.job(t, 1, "probe.a_fx", repository.ClassEffect, 1)
	fin := make(chan struct{})
	go func() { x.E.ClaimAndRun(ctx, repository.LaneNormal); close(fin) }()
	<-ad.reached
	x.Gate.Revoke(ctx, "ia")
	close(ad.go_)
	<-fin
	if !errors.Is(ad.useErr, jobpermit.ErrTooLate) || ad.calls != 0 {
		t.Fatalf("permit after revoke: err %v, provider calls %d", ad.useErr, ad.calls)
	}
	// The effect was committed 'sending' before the call, so it is in doubt, never re-sent.
	if s, _ := x.state(id); s != "unknown" {
		t.Fatalf("job %s, want unknown", s)
	}
}

// A second process: the revoke is made elsewhere (only the database row and the
// marker exist here, no latch). Claim and Permit read them fresh.
func TestSecondProcessSeesTheRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, noRun)
	id := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	if _, err := x.Repo.SetGateState(ctx, "ia", "revoked", clock.FormatInstant(x.Clk.Now())); err != nil {
		t.Fatal(err)
	}
	if r, _ := x.E.ClaimAndRun(ctx, repository.LaneNormal); r {
		t.Fatal("claimed after another process revoked")
	}
	if s, _ := x.state(id); s != "held" {
		t.Fatalf("job %s, want held", s)
	}
}

// Training sync names Hevy (the one kind that carries an integration today).
func TestTrainingStepNamesHevy(t *testing.T) {
	t.Parallel()
	x := newIntegEnv(t, time.Second, true)
	x.Gate.known[IntegrationHevy] = true
	if err := RegisterReconcileKinds(x.E, &fakeTraining{}, time.UTC); err != nil {
		t.Fatal(err)
	}
	if k := x.E.kinds[ReconTrainingKind]; k.Integration != IntegrationHevy {
		t.Fatalf("training step integration %q", k.Integration)
	}
}

// openGate is a gate that allows everything it names (tests of kinds that only
// need the registration rule).
type openGate []string

func (g openGate) Allowed(context.Context, string) error         { return nil }
func (g openGate) Revoked(context.Context, string) (bool, error) { return false, nil }
func (g openGate) Names() []string                               { return g }

// brokenGate wraps the real gate and fails every read: Allowed refuses (fail
// closed) and Revoked is a read error, not a verdict.
type brokenGate struct {
	*Integrations
	mu     sync.Mutex
	broken bool
}

func (g *brokenGate) setBroken(v bool) { g.mu.Lock(); g.broken = v; g.mu.Unlock() }
func (g *brokenGate) isBroken() bool   { g.mu.Lock(); defer g.mu.Unlock(); return g.broken }

func (g *brokenGate) Allowed(ctx context.Context, n string) error {
	if g.isBroken() {
		return ErrIntegrationRevoked
	}
	return g.Integrations.Allowed(ctx, n)
}
func (g *brokenGate) Revoked(ctx context.Context, n string) (bool, error) {
	if g.isBroken() {
		return false, errors.New("read failed")
	}
	return g.Integrations.Revoked(ctx, n)
}

// C4 / rework 1: a gate read that FAILS refuses the claim but ends nothing;
// the jobs wait and run again once the read works. Only a real revoke ends them.
func TestFailedGateReadEndsNothingAndRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	bg := &brokenGate{Integrations: x.Gate}
	bg.setBroken(true)
	x.E.SetIntegrations(bg)
	ran := 0
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, func(context.Context, *repository.Job) error { ran++; return nil })
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	r := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	f := x.job(t, 2, "probe.a_fx", repository.ClassEffect, 2)
	for i := 0; i < 3; i++ {
		if got, err := x.E.ClaimAndRun(ctx, repository.LaneNormal); err != nil || got {
			t.Fatalf("claimed on a failed gate read: %v %v", got, err)
		}
	}
	for _, id := range []int64{r, f} {
		if s, _ := x.state(id); s != "ready" {
			t.Fatalf("job %d is %s after failed reads, want ready (a failed read ends nothing)", id, s)
		}
	}
	if n := x.effects(f, "planned", ""); n != 2 {
		t.Fatalf("planned effects touched by a failed read: %d planned", n)
	}
	bg.setBroken(false)
	if got, _ := x.E.ClaimAndRun(ctx, repository.LaneNormal); !got || ran != 1 {
		t.Fatalf("job did not run once the read worked: ran=%d", ran)
	}
}

// C4: an unknown-effect job, a retry-waiting job and a held job.
func TestRevokeWithUnknownRetryWaitingAndHeldJobs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, noRun)
	unk := x.job(t, 1, "probe.a_fx", repository.ClassEffect, 2)
	wait := x.job(t, 2, "probe.a_read", repository.ClassRead, 0)
	held := x.job(t, 3, "probe.a_read", repository.ClassRead, 0)

	// unk: running, first effect unknown (a crash), second still planned.
	tok := token()
	x.DB.Exec(`UPDATE jobs SET state='running', claim_token=?, lease_until=?, attempts=1 WHERE id=?`, tok, clock.FormatInstant(x.Clk.Now().Add(30*time.Second)), unk)
	if _, err := x.Repo.BeginSend(ctx, unk, tok, x.Clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := x.DB.Exec(`UPDATE job_effects SET state='unknown', code='crash', settled_at=? WHERE job_id=? AND state='sending'`, clock.FormatInstant(x.Clk.Now()), unk); err != nil {
		t.Fatal(err)
	}
	// wait: back to ready after a failure, retry due in the future.
	x.DB.Exec(`UPDATE jobs SET next_at=?, failures=1 WHERE id=?`, clock.FormatInstant(x.Clk.Now().Add(time.Hour)), wait)
	// held: already ended by an earlier restore.
	if _, err := x.DB.Exec(`UPDATE jobs SET state='held', code='restored', finished_at=? WHERE id=?`, clock.FormatInstant(x.Clk.Now()), held); err != nil {
		t.Fatal(err)
	}

	if _, err := x.Gate.Revoke(ctx, "ia"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if s, c := x.state(unk); s != "unknown" || c != "gate_closed" {
		t.Errorf("unknown-effect job: %s %s, want unknown gate_closed", s, c)
	}
	if n := x.effects(unk, "unknown", "crash"); n != 1 {
		t.Errorf("the effect in doubt changed: %d", n)
	}
	if n := x.effects(unk, "not_sent", "held"); n != 1 {
		t.Errorf("planned sibling of the unknown effect: %d held, want 1", n)
	}
	if s, c := x.state(wait); s != "held" || c != "gate_closed" {
		t.Errorf("retry-waiting job: %s %s, want held gate_closed", s, c)
	}
	if s, c := x.state(held); s != "held" || c != "restored" {
		t.Errorf("already-held job changed: %s %s, want held restored", s, c)
	}
}

// C4: a request that ignores cancel. Its work never returns, so only the lost
// renewal ends the job: out of 'running' by t+60 s on the fake clock.
func TestRequestThatIgnoresCancelLeavesRunningWithin60s(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	release := make(chan struct{})
	started := make(chan struct{})
	t.Cleanup(func() { close(release) })
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, func(context.Context, *repository.Job) error {
		close(started)
		<-release // ignores ctx on purpose
		return nil
	})
	x.kind(t, "probe.free", "", repository.ClassRead, noRun)
	id := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	go x.E.ClaimAndRun(ctx, repository.LaneNormal)
	<-started
	t0 := x.Clk.Now()
	// The end of jobs fails here, so only the engine's own tick can end the job.
	x.Gate.SetEndJobs(func(context.Context, string) error { return errors.New("down") })
	if _, err := x.Gate.Revoke(ctx, "ia"); !errors.Is(err, ErrRevokeUnfinished) {
		t.Fatalf("revoke: %v", err)
	}
	for _, step := range []time.Duration{10, 20, 30, 40, 50, 60} {
		x.Clk.Set(t0.Add(step * time.Second))
		x.E.ClaimAndRun(ctx, repository.LaneNormal)
		if s, _ := x.state(id); s != "running" {
			return // out of running, within 60 s
		}
	}
	s, _ := x.state(id)
	t.Fatalf("job still %s at t+60 s", s)
}

// C4: the second process. This engine has no latch; the revoke is only in the
// database row (and the marker). Permit.Use must still refuse.
func TestSecondProcessPermitRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, true)
	ad := &holdAdapter{reached: make(chan struct{}), go_: make(chan struct{})}
	x.E.RegisterAdapter(ad)
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	x.job(t, 1, "probe.a_fx", repository.ClassEffect, 1)
	fin := make(chan struct{})
	go func() { x.E.ClaimAndRun(ctx, repository.LaneNormal); close(fin) }()
	<-ad.reached
	// Another process revokes: only the gate row changes here.
	if _, err := x.Repo.SetGateState(ctx, "ia", "revoked", clock.FormatInstant(time.Now())); err != nil {
		t.Fatal(err)
	}
	close(ad.go_)
	<-fin
	if !errors.Is(ad.useErr, jobpermit.ErrTooLate) || ad.calls != 0 {
		t.Fatalf("permit in a second process: err %v, provider calls %d", ad.useErr, ad.calls)
	}
}

// C4: a transport without an integration fails, at build and at request time.
func TestTransportWithoutIntegrationFails(t *testing.T) {
	t.Parallel()
	x := newIntegEnv(t, time.Second, false)
	p := Profile{Integration: "", Ops: HevyProfile().Ops}
	tok := func(context.Context) (sealbox.Secret, error) {
		return sealbox.NewSecret([]byte("fictional-token-0001")), nil
	}
	if _, err := NewScopedClient(x.Gate, p, tok, nil); err == nil {
		t.Fatal("a client was built with no integration")
	}
	tr := &ScopedTransport{Gate: x.Gate, Profile: p, Token: tok, Next: roundTripFail{}}
	req, _ := http.NewRequest(http.MethodGet, "https://api.hevyapp.com/v1/workouts", nil)
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("a request went out with no integration")
	}
}

type roundTripFail struct{}

func (roundTripFail) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("must not be reached")
}

// Rework 4: reconciliation asks the provider only while the integration is on.
type queryAdapter struct {
	integ string
	asked int
}

func (a *queryAdapter) Name() string        { return "fake" }
func (a *queryAdapter) Integration() string { return a.integ }
func (a *queryAdapter) CanQuery() bool      { return true }
func (a *queryAdapter) Send(context.Context, *jobpermit.Permit, repository.Effect) SendResult {
	return UnknownResult("x")
}
func (a *queryAdapter) Query(context.Context, repository.Effect) (QueryAnswer, error) {
	a.asked++
	return QueryAbsent, nil
}

func TestReconcileUnknownAsksOnlyWhileOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	ad := &queryAdapter{integ: "ia"}
	x.E.RegisterAdapter(ad)
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	id := x.job(t, 1, "probe.a_fx", repository.ClassEffect, 1)
	tok := token()
	x.DB.Exec(`UPDATE jobs SET state='running', claim_token=?, lease_until=?, attempts=1 WHERE id=?`, tok, clock.FormatInstant(x.Clk.Now().Add(30*time.Second)), id)
	if _, err := x.Repo.BeginSend(ctx, id, tok, x.Clk.Now()); err != nil {
		t.Fatal(err)
	}
	x.DB.Exec(`UPDATE job_effects SET state='unknown', code='crash', settled_at=? WHERE job_id=?`, clock.FormatInstant(x.Clk.Now()), id)
	x.DB.Exec(`UPDATE jobs SET state='unknown', code='crash', claim_token=NULL, lease_until=NULL, finished_at=? WHERE id=?`, clock.FormatInstant(x.Clk.Now()), id)
	x.Clk.Add(2 * time.Minute)
	if _, err := x.Gate.Revoke(ctx, "ia"); err != nil {
		t.Fatal(err)
	}
	if due, _ := x.E.UnknownCheckDue(ctx); due {
		t.Fatal("a recheck is due for a switched-off integration")
	}
	if n, err := x.E.ReconcileUnknown(ctx); err != nil || n != 0 || ad.asked != 0 {
		t.Fatalf("switched off: answered %d, provider asked %d, err %v", n, ad.asked, err)
	}
	if c := n1(x.DB, `SELECT checks FROM job_effects WHERE job_id = ?`, id); c != 0 {
		t.Fatalf("a check was counted while off: %d", c)
	}
	if err := x.Gate.TurnOn(ctx, "ia"); err != nil {
		t.Fatal(err)
	}
	if n, _ := x.E.ReconcileUnknown(ctx); n != 1 || ad.asked != 1 {
		t.Fatalf("turned on again: answered %d, asked %d", n, ad.asked)
	}
}

// A gate read that fails for several renewals, then recovers, neither cancels
// the running attempt nor counts a failure: the job completes with failures=0.
func TestRenewalKeepsGoingThroughFailedGateReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 300*time.Millisecond, true) // renew every 100 ms
	bg := &brokenGate{Integrations: x.Gate}
	x.E.SetIntegrations(bg)
	started, release := make(chan struct{}), make(chan struct{})
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, func(c context.Context, _ *repository.Job) error {
		close(started)
		<-release
		return c.Err() // a cancelled attempt would fail here
	})
	id := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	fin := make(chan struct{})
	go func() { x.E.ClaimAndRun(ctx, repository.LaneNormal); close(fin) }()
	<-started
	bg.setBroken(true)
	time.Sleep(450 * time.Millisecond) // four or more renewals read a failing gate
	bg.setBroken(false)
	close(release)
	<-fin
	var state string
	var failures int
	x.DB.QueryRow(`SELECT state, failures FROM jobs WHERE id = ?`, id).Scan(&state, &failures)
	if state != "done" || failures != 0 {
		t.Fatalf("job %s with %d failures after failed gate reads, want done and 0", state, failures)
	}
}

// flipAdapter sends once, then makes the gate unreadable: the next
// between-effects check sees a failed read (GYST-286).
type flipAdapter struct{ after func() }

func (a *flipAdapter) Name() string { return "fake" }
func (a *flipAdapter) Send(context.Context, *jobpermit.Permit, repository.Effect) SendResult {
	a.after()
	return SentOK()
}
func (a *flipAdapter) Query(context.Context, repository.Effect) (QueryAnswer, error) {
	return 0, ErrNoQuery
}

// GYST-286: a gate read that fails at the start of Process gives the claimed
// job back to ready (due one tick later), counts no failure and runs nothing.
func TestFailedGateReadAtStartReleasesJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	bg := &brokenGate{Integrations: x.Gate}
	x.E.SetIntegrations(bg)
	ran := 0
	x.kind(t, "probe.a_read", "ia", repository.ClassRead, func(context.Context, *repository.Job) error { ran++; return nil })
	id := x.job(t, 1, "probe.a_read", repository.ClassRead, 0)
	j, err := x.Repo.ClaimJob(ctx, x.E.now(), repository.LaneNormal, []string{"probe.a_read"}, 30*time.Second, token())
	if err != nil || j == nil {
		t.Fatalf("claim: %v %v", j, err)
	}
	bg.setBroken(true)
	x.E.Process(ctx, j)
	var state string
	var failures int
	var next string
	x.DB.QueryRow(`SELECT state, failures, next_at FROM jobs WHERE id = ?`, id).Scan(&state, &failures, &next)
	if state != "ready" || failures != 0 || ran != 0 {
		t.Fatalf("job %s with %d failures, ran %d; want ready, 0, 0", state, failures, ran)
	}
	if want := clock.FormatInstant(x.E.now().Add(Tick)); next != want {
		t.Fatalf("next_at %s, want one tick later %s", next, want)
	}
	// Once the read works and the tick has passed, the job runs.
	bg.setBroken(false)
	x.Clk.t = x.Clk.t.Add(Tick + time.Second)
	if got, _ := x.E.ClaimAndRun(ctx, repository.LaneNormal); !got || ran != 1 {
		t.Fatalf("job did not run after the read recovered: ran %d", ran)
	}
}

// GYST-286: the same for the check between effects. The sent effect stays sent,
// the planned rest stays planned, the job is ready and no failure is counted.
func TestFailedGateReadBetweenEffectsReleasesJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	bg := &brokenGate{Integrations: x.Gate}
	x.E.SetIntegrations(bg)
	x.E.RegisterAdapter(&flipAdapter{after: func() { bg.setBroken(true) }})
	x.kind(t, "probe.a_fx", "ia", repository.ClassEffect, nil)
	id := x.job(t, 1, "probe.a_fx", repository.ClassEffect, 2)
	if got, err := x.E.ClaimAndRun(ctx, repository.LaneNormal); err != nil || !got {
		t.Fatalf("claim: %v %v", got, err)
	}
	var state string
	var failures int
	x.DB.QueryRow(`SELECT state, failures FROM jobs WHERE id = ?`, id).Scan(&state, &failures)
	if state != "ready" || failures != 0 {
		t.Fatalf("job %s with %d failures, want ready and 0", state, failures)
	}
	if n := x.effects(id, "planned", ""); n != 1 {
		t.Fatalf("planned effects %d, want 1 left", n)
	}
	if n := n1(x.DB, `SELECT count(*) FROM job_effects WHERE job_id = ? AND state = 'sent'`, id); n != 1 {
		t.Fatalf("sent effects %d, want 1", n)
	}
}
