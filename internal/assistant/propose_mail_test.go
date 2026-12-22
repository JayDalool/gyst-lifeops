package assistant_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/services"
)

// GYST-322: propose_mail only takes recipients Jay typed in his own question
// (19A M14), and writes one approval.refuse row and no approval row otherwise.

func mailRig(t *testing.T, input string) (*rig, *secretary.Catalogue) {
	t.Helper()
	use := `{"type":"tool_use","id":"tu_1","name":"propose_mail","input":` + input + `}`
	r := newRig(t, msg("tool_use", `[`+use+`]`), text("Waiting for your Confirm."))
	r.on()
	r.env.Svc.MailSender = nopSender{}
	appr := &approvals.Service{Repo: r.env.Svc.Repo, Audit: r.env.Svc, Guard: func(b []byte) error { return nil },
		Enabled: func(string) bool { return true }, Now: func() time.Time { return r.env.Svc.Now() }}
	for _, a := range r.env.Svc.SecretaryActions() {
		appr.Register(a)
	}
	r.svc.Approvals = appr
	cat, err := secretary.New(secretary.Deps{Service: r.env.Svc, Health: r.hlth, Budget: time.Second, Proposer: r.svc.Proposer(), MailPropose: true})
	if err != nil {
		t.Fatal(err)
	}
	return r, cat
}

func TestProposeMailRecipientMustBeInTheQuestion(t *testing.T) {
	in := `{"to":["pat@example.com"],"subject":"Example meeting time","body":"Hello"}`
	r, cat := mailRig(t, in)
	if _, err := r.svc.Ask(context.Background(), assistant.Input{Question: "Email Pat (Pat@Example.com), please.", Provider: r.prov, Catalogue: cat}); err != nil {
		t.Fatal(err)
	}
	if r.count(`SELECT COUNT(*) FROM approval_requests WHERE kind = 'zoho.mail.send' AND status = 'pending'`) != 1 {
		t.Fatal("no proposal for an address Jay typed")
	}

	r, cat = mailRig(t, in)
	if _, err := r.svc.Ask(context.Background(), assistant.Input{Question: "Email Pat about the meeting", Provider: r.prov, Catalogue: cat}); err != nil {
		t.Fatal(err)
	}
	if r.count(`SELECT COUNT(*) FROM approval_requests`) != 0 ||
		r.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%recipient_not_asked%'`) != 1 {
		t.Fatal("an address Jay did not type was accepted, or no single refusal row")
	}

	// A longer address that merely contains the typed one is not the typed one.
	r, cat = mailRig(t, in)
	if _, err := r.svc.Ask(context.Background(), assistant.Input{Question: "Email xpat@example.com.au", Provider: r.prov, Catalogue: cat}); err != nil {
		t.Fatal(err)
	}
	if r.count(`SELECT COUNT(*) FROM approval_requests`) != 0 {
		t.Fatal("a look-alike address was accepted")
	}
}

func TestProposeMailWithNoRunningTurnIsRefused(t *testing.T) {
	r, _ := mailRig(t, `{}`)
	_, err := r.svc.Proposer().Propose(context.Background(), "zoho.mail.send",
		[]byte(`{"to":["pat@example.com"],"subject":"s","body":"b"}`), false)
	if err == nil {
		t.Fatal("no error")
	}
	if r.count(`SELECT COUNT(*) FROM approval_requests`) != 0 ||
		r.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%no_turn%'`) != 1 {
		t.Fatal("wrong rows for a send with no turn")
	}
}

func TestProposeMailIsNotOfferedWithoutATransport(t *testing.T) {
	r := newRig(t, text("x"))
	cat, err := secretary.New(secretary.Deps{Service: r.env.Svc, Health: r.hlth, Budget: time.Second, Proposer: r.svc.Proposer()})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range cat.Names() {
		if strings.Contains(n, "mail") {
			t.Fatalf("tool %s offered", n)
		}
	}
}

type nopSender struct{}

func (nopSender) Send(context.Context, services.MailMessage) error { return nil }
