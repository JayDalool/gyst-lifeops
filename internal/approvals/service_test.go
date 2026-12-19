package approvals_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// Every value is made up.

func newService(t *testing.T) (*approvals.Service, *secretarytest.Env) {
	t.Helper()
	env := secretarytest.New(t)
	on := true
	s := &approvals.Service{
		Repo: env.Svc.Repo, Audit: env.Svc,
		Guard: func(b []byte) error {
			if secretary.Guard(string(b)) {
				return errors.New("hit")
			}
			return nil
		},
		Enabled: func(string) bool { return on },
		Now:     func() time.Time { return env.Svc.Now() },
	}
	for _, a := range env.Svc.SecretaryActions() {
		s.Register(a)
	}
	return s, env
}

var signedIn = approvals.Actor{Ref: "session:0a1b2c3d", SessionRef: "session:0a1b2c3d", Ingress: "internal"}

func count(t *testing.T, env *secretarytest.Env, q string, args ...any) int {
	t.Helper()
	var n int
	if err := env.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const taskJSON = `{"title":"Water the example ferns","due_date":"2026-11-20"}`

func propose(t *testing.T, s *approvals.Service, payload string, tainted bool) (int64, error) {
	return s.Propose(context.Background(), approvals.ProposeInput{Agent: "secretary", Kind: "task.create", Origin: "chat", Payload: []byte(payload), Tainted: tainted})
}

// Test 4: Confirm runs claim, insert, reminder sync and audit on one transaction
// from a production-pragma database and finishes far below the busy timeout.
func TestConfirmIsOneTransactionWithReminder(t *testing.T) {
	s, env := newService(t)
	id, err := propose(t, s, `{"title":"Call the example plumber","due_date":"2026-11-25"}`, false)
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	_ = env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&hash)
	start := time.Now()
	ref, err := s.Confirm(context.Background(), id, hash, signedIn)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Confirm took %v: a second writer waited on the busy timeout", d)
	}
	if ref.Type != "task" || ref.URL == "" || count(t, env, `SELECT COUNT(*) FROM tasks WHERE id = ?`, ref.ID) != 1 {
		t.Fatalf("ref %+v", ref)
	}
	// Task payloads carry no reminder time, so no reminder row; the sync still ran on the tx.
	if count(t, env, `SELECT COUNT(*) FROM reminders WHERE source_type = 'task'`) != 0 {
		t.Fatal("a reminder appeared with no reminder time")
	}
}

func TestConfirmWithNoSessionIsRefused(t *testing.T) {
	s, env := newService(t)
	id, _ := propose(t, s, taskJSON, false)
	var hash string
	_ = env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&hash)
	for _, a := range []approvals.Actor{{}, {Ref: "session:none", SessionRef: "session:none"}} {
		if _, err := s.Confirm(context.Background(), id, hash, a); !errors.Is(err, approvals.ErrNoSession) {
			t.Fatalf("err = %v", err)
		}
	}
	if count(t, env, `SELECT COUNT(*) FROM tasks`) != 0 {
		t.Fatal("a task exists")
	}
}

func TestInvalidInputsAreRefusedWithOneAuditRowAndNoRow(t *testing.T) {
	s, env := newService(t)
	for _, bad := range []string{`{"title":""}`, `{"title":"x","extra":1}`, `{"title":"x"} {}`, `{"title":"x","priority":"urgent"}`, `{"title":"x","due_date":"2026-13-40"}`, `not json`} {
		before := count(t, env, `SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse'`)
		if _, err := propose(t, s, bad, false); !errors.Is(err, approvals.ErrInvalid) {
			t.Fatalf("%s: %v", bad, err)
		}
		if got := count(t, env, `SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse'`) - before; got != 1 {
			t.Fatalf("%s: refusal rows %d", bad, got)
		}
	}
	if count(t, env, `SELECT COUNT(*) FROM approval_requests`) != 0 {
		t.Fatal("a refused proposal left a row")
	}
}

// Test 10: the 11th pending proposal is refused.
func TestPendingCap(t *testing.T) {
	s, env := newService(t)
	for i := 0; i < approvals.MaxPending; i++ {
		if _, err := propose(t, s, taskJSON, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := propose(t, s, taskJSON, false); !errors.Is(err, approvals.ErrCap) {
		t.Fatalf("err = %v", err)
	}
	if count(t, env, `SELECT COUNT(*) FROM approval_requests`) != approvals.MaxPending ||
		count(t, env, `SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%cap_pending%'`) != 1 {
		t.Fatal("cap did not leave exactly the ten rows and one refusal")
	}
	// Expired rows do not count: after the TTL a new one fits.
	env.SetNow(env.Svc.Now().Add(approvals.TTL + time.Minute))
	if _, err := propose(t, s, taskJSON, false); err != nil {
		t.Fatalf("expired rows still count: %v", err)
	}
}

// Test 2 and 11: a second Action plugs in unchanged; one that is not allowed
// after outside text is refused when tainted; a step-up kind is refused at Confirm.
type fakeAction struct {
	kind    string
	tainted bool
	step    approvals.StepUpLevel
}

func (f fakeAction) Kind() string                  { return f.kind }
func (fakeAction) Agent() string                   { return "secretary" }
func (f fakeAction) AllowedWhenTainted() bool      { return f.tainted }
func (f fakeAction) StepUp() approvals.StepUpLevel { return f.step }
func (fakeAction) Validate(raw []byte) ([]byte, error) {
	if !json.Valid(raw) {
		return nil, errors.New("bad")
	}
	return raw, nil
}
func (fakeAction) Card([]byte) approvals.CardLines {
	return approvals.CardLines{Heading: "Fake?", Lines: []approvals.CardLine{{Label: "A", Value: "b"}}}
}
func (fakeAction) Apply(_ context.Context, _ *sql.Tx, p approvals.Proposal) (approvals.Ref, error) {
	return approvals.Ref{Type: "fake", ID: p.ID}, nil
}

func TestSecondActionPlugsIn(t *testing.T) {
	s, env := newService(t)
	s.Register(fakeAction{kind: "fake.ok", tainted: true})
	s.Register(fakeAction{kind: "fake.notainted"})
	s.Register(fakeAction{kind: "fake.step", tainted: true, step: approvals.StepUpReauth})
	ctx := context.Background()
	in := func(kind string, tainted bool) approvals.ProposeInput {
		return approvals.ProposeInput{Agent: "secretary", Kind: kind, Origin: "chat", Payload: []byte(`{"a":1}`), Tainted: tainted}
	}
	id, err := s.Propose(ctx, in("fake.ok", true))
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	_ = env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&hash)
	if ref, err := s.Confirm(ctx, id, hash, signedIn); err != nil || ref.Type != "fake" {
		t.Fatalf("confirm: %v %+v", err, ref)
	}
	before := count(t, env, `SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse'`)
	if _, err := s.Propose(ctx, in("fake.notainted", true)); !errors.Is(err, approvals.ErrTainted) {
		t.Fatalf("err = %v", err)
	}
	if count(t, env, `SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse'`)-before != 1 || count(t, env, `SELECT COUNT(*) FROM approval_requests WHERE kind = 'fake.notainted'`) != 0 {
		t.Fatal("tainted refusal wrote the wrong rows")
	}
	if _, err := s.Propose(ctx, in("fake.notainted", false)); err != nil {
		t.Fatal(err)
	}
	sid, err := s.Propose(ctx, in("fake.step", false))
	if err != nil {
		t.Fatal(err)
	}
	_ = env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, sid).Scan(&hash)
	if _, err := s.Confirm(ctx, sid, hash, signedIn); !errors.Is(err, approvals.ErrStepUp) {
		t.Fatalf("step-up err = %v", err)
	}
	if _, err := s.Propose(ctx, approvals.ProposeInput{Agent: "secretary", Kind: "nope", Origin: "chat", Payload: []byte(`{}`)}); !errors.Is(err, approvals.ErrForbiddenKind) {
		t.Fatalf("unregistered kind err = %v", err)
	}
	if _, err := s.Propose(ctx, approvals.ProposeInput{Agent: "coach", Kind: "fake.ok", Origin: "chat", Payload: []byte(`{}`)}); !errors.Is(err, approvals.ErrForbiddenKind) {
		t.Fatalf("other agent err = %v", err)
	}
}

// Cards only reads: expiry shows as a state and nothing is written.
func TestCardsReadOnlyAndExpiry(t *testing.T) {
	s, env := newService(t)
	qid, _ := env.Svc.Repo.AddAssistantQuestion("q", env.Svc.Now())
	id, err := s.Propose(context.Background(), approvals.ProposeInput{Agent: "secretary", Kind: "task.create", Origin: "chat", QuestionID: qid, Payload: []byte(taskJSON), Tainted: true})
	if err != nil {
		t.Fatal(err)
	}
	env.SetNow(env.Svc.Now().Add(approvals.TTL + time.Second))
	before := secretarytest.DumpTables(t, env.DB)
	cards, err := s.Cards(context.Background(), []int64{qid})
	if err != nil || len(cards) != 1 || cards[0].ID != id {
		t.Fatalf("cards %v %v", cards, err)
	}
	c := cards[0]
	if c.State != approvals.StateExpired || c.ConfirmURL != "" || c.Label != approvals.TaintedLabel || !strings.Contains(c.Lines[0].Value, "ferns") {
		t.Fatalf("card %+v", c)
	}
	if got := secretarytest.Changed(before, secretarytest.DumpTables(t, env.DB)); len(got) != 0 {
		t.Fatalf("Cards wrote %v", got)
	}
}
