package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// A marker READ error at Start (here a key folder with no search bit, so lstat
// of the marker fails with EACCES) is not a marker: it must not revoke, set the
// latch or end any job. The gate still refuses meanwhile (fail closed).
func TestStartMarkerReadErrorEndsNoJobs(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	dir := filepath.Join(env.Dir, "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o600); err != nil { // r+w, no x: lstat of a child fails
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	store := &CredentialStore{Repo: env.Repo, Dir: dir, Now: time.Now}
	g, err := NewIntegrations(env.Repo, store, "ia")
	if err != nil {
		t.Fatal(err)
	}
	g.Now = time.Now
	g.Actor.ActorType, g.Actor.ActorRef, g.Actor.Ingress = AuditActorHuman, "owner", AuditIngressInternal
	// The test only means something if the read really fails (root can search
	// the folder anyway).
	if _, lerr := os.Lstat(filepath.Join(dir, "ia.revoked")); lerr == nil || errors.Is(lerr, os.ErrNotExist) {
		t.Skip("this user can search the key folder, so the marker read does not fail")
	}
	if _, err := g.Start(context.Background()); err != nil {
		t.Fatalf("Start failed on a marker read error: %v", err)
	}
	rev, rerr := g.Revoked(context.Background(), "ia")
	t.Logf("after Start: Revoked=%v err=%v pending=%v", rev, rerr, g.States(context.Background()))
	e := NewJobEngine(env.Repo, env.Mark, time.Now, 30*time.Second)
	e.SetGate(env.Gate)
	e.SetIntegrations(g)
	g.SetEndJobs(e.EndJobsOfIntegration)
	if err := e.Register(JobKind{Name: "probe.a_read", Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: time.Minute, Integration: "ia", Run: noRun}); err != nil {
		t.Fatal(err)
	}
	now := e.now()
	id, _, err := env.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: "probe.a_read", Lane: repository.LaneNormal, Class: repository.ClassRead, DedupeKey: "p:1", Origin: "service", Due: now, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	e.ClaimAndRun(context.Background(), repository.LaneNormal)
	var st, code string
	env.DB.QueryRow(`SELECT state, coalesce(code,'') FROM jobs WHERE id = ?`, id).Scan(&st, &code)
	t.Logf("job after one tick: %s %s", st, code)
	if st == "held" {
		t.Errorf("a marker READ error at Start ended a job: %s %s", st, code)
	}
}

// The same read error, then the folder is fixed: nothing is pending, the gate
// stays on and the stored credential and its key file are still there.
func TestStartReadErrorThenFixKeepsCredential(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	dir := filepath.Join(env.Dir, "credentials")
	store := &CredentialStore{Repo: env.Repo, Dir: dir, Now: time.Now}
	g, _ := NewIntegrations(env.Repo, store, "ia")
	g.Now = time.Now
	g.Actor.ActorType, g.Actor.ActorRef, g.Actor.Ingress = AuditActorHuman, "owner", AuditIngressInternal
	ctx := context.Background()
	if _, err := g.Start(ctx); err != nil {
		t.Fatal(err)
	}
	acct, _ := NewAccountRef()
	if err := store.Store(ctx, StoreInput{Integration: "ia", Kind: CredentialKindOAuthRefresh, Account: acct, ScopeProfile: "ia.read", Secret: sealboxSecret("fictional-refresh-0001-abcdefgh")}); err != nil {
		t.Fatal(err)
	}
	// "Restart" with the folder briefly unsearchable.
	g2, _ := NewIntegrations(env.Repo, store, "ia")
	g2.Now = time.Now
	g2.Actor = g.Actor
	os.Chmod(dir, 0o600)
	defer os.Chmod(dir, 0o700)
	if _, lerr := os.Lstat(filepath.Join(dir, "ia.revoked")); lerr == nil || errors.Is(lerr, os.ErrNotExist) {
		t.Skip("this user can search the key folder, so the marker read does not fail")
	}
	_, serr := g2.Start(ctx)
	os.Chmod(dir, 0o700)
	t.Logf("start: %v", serr)
	g2.RetryPending(ctx)
	gate, _ := env.Repo.GetGate(ctx, "ia")
	files, _ := store.KeyFilesOf("ia")
	row, _ := env.Repo.GetActiveCredential(ctx, "ia", CredentialKindOAuthRefresh, acct)
	t.Logf("gate=%s keyfiles=%d activeRow=%v", gate.State, len(files), row != nil)
	if gate.State != "on" || row == nil || len(files) != 1 {
		t.Errorf("a transient read error at start revoked the integration and destroyed its credential")
	}
}

func sealboxSecret(s string) sealbox.Secret { return sealbox.NewSecret([]byte(s)) }

// The other side: a marker that is really there still revokes at Start, the
// gate row says on (a restored older database), and the job is ended.
func TestStartWithARealMarkerStillRevokes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x := newIntegEnv(t, 30*time.Second, false)
	os.MkdirAll(x.Gate.Dir, 0o700)
	if err := os.WriteFile(x.Gate.markerPath("ia"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g2, err := NewIntegrations(x.Repo, x.Gate.Store, "ia")
	if err != nil {
		t.Fatal(err)
	}
	g2.Now = time.Now
	g2.Actor = x.Gate.Actor
	if _, err := g2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if g, _ := x.Repo.GetGate(ctx, "ia"); g == nil || g.State != "revoked" {
		t.Fatalf("a real marker did not revoke at start: %+v", g)
	}
}

// aiKeyText opens the ai_key row of the provider itself, gate first: a stored
// OAuth token is never returned, an ai_key row is, a revoked provider gives none.
func TestAIKeyTextNeverRevealsAnotherCredential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, gate := newGateEnv(t, "ia", "anthropic")
	svc := &Service{Gate: gate}
	acct, _ := NewAccountRef()
	if err := e.store.Store(ctx, StoreInput{Integration: "ia", Kind: CredentialKindOAuthRefresh, Account: acct, ScopeProfile: "ia.read", Secret: sealboxSecret("fictional-refresh-0002-abcdefgh")}); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.aiKeyText(ctx, "ia"); err == nil || got != "" {
		t.Fatalf("aiKeyText returned %q (err %v) with only an OAuth token stored", got, err)
	}
	if err := e.store.Store(ctx, StoreInput{Integration: "anthropic", Kind: CredentialKindAIKey, Account: "", ScopeProfile: aiKeyScope, Secret: sealboxSecret("fictional-ai-key-0003-abcdefgh"), ClearLegacyAIKey: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.aiKeyText(ctx, "anthropic"); err != nil || got != "fictional-ai-key-0003-abcdefgh" {
		t.Fatalf("aiKeyText of the ai_key row: %q, %v", got, err)
	}
	// The gate is asked first: a switched-off provider gives no key.
	if _, err := gate.Revoke(ctx, "anthropic"); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.aiKeyText(ctx, "anthropic"); err == nil || got != "" {
		t.Fatalf("aiKeyText returned %q (err %v) for a revoked provider", got, err)
	}
}
