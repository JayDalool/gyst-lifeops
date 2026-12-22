package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/services"
)

// GYST-322: the send Confirm over HTTP. Addresses are made up (example.com);
// the fake sender never leaves the process.

type noSender struct{}

func (noSender) Send(context.Context, services.MailMessage) error { return nil }

func newSendFixture(t *testing.T) *secFixture {
	t.Helper()
	f := newSecFixture(t)
	f.on()
	f.env.Svc.MailSender = noSender{}
	f.env.Svc.MailGate = func(context.Context) bool { return true }
	f.env.Svc.MailMACKeyPath = t.TempDir() + "/mac.key"
	f.env.Svc.MailProcessStart = f.env.Svc.Now().Add(-time.Hour)
	f.h.Approvals.ProcessStart = f.env.Svc.MailProcessStart
	acts := f.env.Svc.SecretaryActions()
	f.h.Approvals.Register(acts[len(acts)-1])
	return f
}

func (f *secFixture) proposeMail() (int64, string) {
	f.t.Helper()
	id, err := f.h.Approvals.Propose(context.Background(), approvals.ProposeInput{Agent: "secretary", Kind: services.KindMailSend, Origin: "chat",
		Payload: []byte(`{"to":["pat@example.com"],"subject":"Example meeting time","body":"Hello, can we meet at 10:00?"}`)})
	if err != nil {
		f.t.Fatal(err)
	}
	var hash string
	_ = f.env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&hash)
	return id, hash
}

func (f *secFixture) confirmWith(id int64, hash, password string) int {
	f.t.Helper()
	form := url.Values{"hash": {hash}}
	if password != "" {
		form.Set("password", password)
	}
	return f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/confirm", id), form).Code
}

func TestMailConfirmNeedsThePasswordOverHTTP(t *testing.T) {
	f := newSendFixture(t)
	id, hash := f.proposeMail()
	// No password at all: refused, nothing moves.
	if code := f.confirmWith(id, hash, ""); code != http.StatusForbidden || f.status(id) != "pending" {
		t.Fatalf("no password: %d %s", code, f.status(id))
	}
	// Wrong password: one reauth.failed row, nothing moves.
	if code := f.confirmWith(id, hash, "not-the-password"); code != http.StatusUnauthorized || f.status(id) != "pending" {
		t.Fatalf("wrong password: %d %s", code, f.status(id))
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'reauth.failed'`) != 1 {
		t.Fatal("no reauth.failed row")
	}
	// The login throttle applies: the next try right after a failure is held off.
	if code := f.confirmWith(id, hash, testPassword); code != http.StatusTooManyRequests || f.status(id) != "pending" {
		t.Fatalf("throttle: %d %s", code, f.status(id))
	}
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	// Right password: the hold starts; nothing is sent from the request.
	if code := f.confirmWith(id, hash, testPassword); code != http.StatusSeeOther || f.status(id) != "applying" {
		t.Fatalf("right password: %d %s", code, f.status(id))
	}
	if f.count(`SELECT COUNT(*) FROM approval_requests WHERE id = ? AND send_after IS NOT NULL AND attempt_at IS NULL`, id) != 1 {
		t.Fatal("hold not recorded")
	}
	if code := f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/cancel", id), url.Values{}).Code; code != http.StatusSeeOther || f.status(id) != "dismissed" {
		t.Fatalf("cancel: %d %s", code, f.status(id))
	}
	// A second Confirm of a used row is refused as used.
	if code := f.confirmWith(id, hash, testPassword); code != http.StatusConflict {
		t.Fatalf("confirm after cancel: %d", code)
	}
}

// A task's Confirm needs no password and is unchanged by the step-up.
func TestTaskConfirmStillNeedsNoPassword(t *testing.T) {
	f := newSendFixture(t)
	id, err := f.h.Approvals.Propose(context.Background(), approvals.ProposeInput{Agent: "secretary", Kind: "task.create", Origin: "chat", Payload: []byte(`{"title":"Water the example ferns"}`)})
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	_ = f.env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&hash)
	if code := f.confirm(id, hash); code != http.StatusSeeOther || f.status(id) != "applied" {
		t.Fatalf("%d %s", code, f.status(id))
	}
}
