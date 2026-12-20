package services

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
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

func (g openGate) Allowed(context.Context, string) error { return nil }
func (g openGate) Names() []string                       { return g }
