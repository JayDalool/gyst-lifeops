package services_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
	"lifeops-tracker/internal/services"
)

// GYST-322: the send engine, against a fake sender. Every address, subject and
// body is made up (example.com); no provider is called.

type fakeSender struct {
	mu    sync.Mutex
	calls []services.MailMessage
	err   error
}

func (f *fakeSender) Send(_ context.Context, m services.MailMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, m)
	return f.err
}

func (f *fakeSender) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type mailRig struct {
	t      *testing.T
	env    *secretarytest.Env
	appr   *approvals.Service
	sender *fakeSender
	start  time.Time
}

var jay = approvals.Actor{Ref: "session:0a1b2c3d", SessionRef: "session:0a1b2c3d", Ingress: "internal"}
var jayPw = approvals.Actor{Ref: "session:0a1b2c3d", SessionRef: "session:0a1b2c3d", Ingress: "internal", PasswordChecked: true}

func newMailRig(t *testing.T) *mailRig {
	t.Helper()
	env := secretarytest.New(t)
	r := &mailRig{t: t, env: env, sender: &fakeSender{}, start: env.Svc.Now().Add(-time.Hour)}
	env.Svc.MailSender = r.sender
	env.Svc.MailGate = func(context.Context) bool { return true }
	env.Svc.MailMACKeyPath = filepath.Join(t.TempDir(), "mail_mac.key")
	env.Svc.MailProcessStart = r.start
	r.appr = &approvals.Service{
		Repo: env.Svc.Repo, Audit: env.Svc,
		Guard: func(b []byte) error {
			if secretary.Guard(string(b)) {
				return errors.New("hit")
			}
			return nil
		},
		Enabled:      func(string) bool { return true },
		Now:          func() time.Time { return env.Svc.Now() },
		ProcessStart: r.start,
	}
	for _, a := range env.Svc.SecretaryActions() {
		r.appr.Register(a)
	}
	return r
}

const okMail = `{"to":["pat@example.com"],"subject":"Example meeting time","body":"Hello, can we meet at 10:00?"}`

func (r *mailRig) propose(payload string, tainted bool) (int64, error) {
	return r.appr.Propose(context.Background(), approvals.ProposeInput{Agent: "secretary", Kind: services.KindMailSend, Origin: "chat", Payload: []byte(payload), Tainted: tainted})
}

func (r *mailRig) hash(id int64) string {
	var h string
	if err := r.env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&h); err != nil {
		r.t.Fatal(err)
	}
	return h
}

// confirmed proposes and confirms with a password check.
func (r *mailRig) confirmed(payload string) int64 {
	r.t.Helper()
	id, err := r.propose(payload, false)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.appr.Confirm(context.Background(), id, r.hash(id), jayPw); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *mailRig) advance(d time.Duration) { r.env.SetNow(r.env.Svc.Now().Add(d)) }

func (r *mailRig) status(id int64) string {
	var s string
	if err := r.env.DB.QueryRow(`SELECT status FROM approval_requests WHERE id = ?`, id).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *mailRig) count(q string, args ...any) int {
	var n int
	if err := r.env.DB.QueryRow(q, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *mailRig) sendRows(result string) int {
	return r.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'zoho.mail.send' AND detail LIKE ?`, "result="+result+" %")
}

// sendOnce confirms a message and runs the worker after the hold.
func (r *mailRig) sendOnce(payload string) int64 {
	id := r.confirmed(payload)
	r.advance(services.MailHold + time.Second)
	r.env.Svc.SendDueMail(context.Background())
	return id
}

// c3: Confirm without a password check in the request is refused.
func TestMailConfirmWithoutPasswordCheckIsRefused(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	r := newMailRig(t)
	id, err := r.propose(okMail, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.appr.Confirm(context.Background(), id, r.hash(id), jay); !errors.Is(err, approvals.ErrStepUp) {
		t.Fatalf("err = %v", err)
	}
	r.advance(time.Minute)
	r.env.Svc.SendDueMail(context.Background())
	if r.status(id) != "pending" || r.sender.n() != 0 {
		t.Fatalf("status %s, sender calls %d", r.status(id), r.sender.n())
	}
	if r.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE 'reason=step_up%'`) != 1 {
		t.Fatal("no step_up refusal row")
	}
}

// c3 hold: nothing is sent during the 20 s hold, one send after it, byte-equal to the stored payload.
func TestMailSendsOnceAfterHoldWithTheStoredFields(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	id := r.confirmed(`{"to":["Pat@Example.com"],"cc":["lee@example.com"],"bcc":["kim@example.com"],"subject":"Example meeting time","body":"Hello, can we meet at 10:00?"}`)
	if r.status(id) != "applying" {
		t.Fatalf("status %s", r.status(id))
	}
	r.advance(services.MailHold - time.Second)
	r.env.Svc.SendDueMail(context.Background())
	if r.sender.n() != 0 {
		t.Fatal("sent during the hold")
	}
	r.advance(2 * time.Second)
	if got := r.env.Svc.SendDueMail(context.Background()); got != 1 {
		t.Fatalf("calls = %d", got)
	}
	m := r.sender.calls[0]
	want := services.MailMessage{MessageID: m.MessageID, To: []string{"pat@example.com"}, Cc: []string{"lee@example.com"}, Bcc: []string{"kim@example.com"},
		Subject: "Example meeting time", Body: "Hello, can we meet at 10:00?"}
	if a, b := mustJSON(m), mustJSON(want); a != b {
		t.Fatalf("sender got %s, want %s", a, b)
	}
	if r.status(id) != "applied" || r.sendRows("sent") != 1 {
		t.Fatalf("status %s, sent rows %d", r.status(id), r.sendRows("sent"))
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// c3: a hash for another payload is refused; a payload edited after Confirm is never sent.
func TestMailChangedPayloadIsNotSent(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	id, _ := r.propose(okMail, false)
	if _, err := r.appr.Confirm(context.Background(), id, strings.Repeat("0", 64), jayPw); !errors.Is(err, approvals.ErrChanged) {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.appr.Confirm(context.Background(), id, r.hash(id), jayPw); err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.DB.Exec(`UPDATE approval_requests SET payload = replace(payload, 'pat@', 'eve@') WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	r.advance(time.Minute)
	r.env.Svc.SendDueMail(context.Background())
	if r.sender.n() != 0 || r.status(id) != "failed" || r.sendRows("changed") != 1 {
		t.Fatalf("calls %d status %s changed rows %d", r.sender.n(), r.status(id), r.sendRows("changed"))
	}
}

// c3 hold: Cancel in the hold ends it; Cancel after the hold is refused.
func TestMailCancelDuringHoldAndAfter(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	id := r.confirmed(okMail)
	r.advance(5 * time.Second)
	if err := r.appr.Cancel(context.Background(), id, jay); err != nil {
		t.Fatal(err)
	}
	r.advance(time.Minute)
	r.env.Svc.SendDueMail(context.Background())
	if r.status(id) != "dismissed" || r.sender.n() != 0 {
		t.Fatalf("status %s calls %d", r.status(id), r.sender.n())
	}
	id2 := r.confirmed(okMail)
	r.advance(services.MailHold + time.Second)
	if err := r.appr.Cancel(context.Background(), id2, jay); !errors.Is(err, approvals.ErrUsed) {
		t.Fatalf("late cancel err = %v", err)
	}
	r.env.Svc.SendDueMail(context.Background())
	if r.sender.n() != 1 {
		t.Fatalf("calls = %d", r.sender.n())
	}
}

// Cancel next to the worker at the edge of the hold: the sender is called at most once and a cancelled row is never sent. The row-level race itself is in internal/repository (TestSendStampAndCancel).
func TestMailCancelRacingTheWorkerGivesAtMostOneSend(t *testing.T) {
	t.Parallel()
	for i := 0; i < 25; i++ {
		r := newMailRig(t)
		id := r.confirmed(okMail)
		// Exactly at the boundary the hold is over; Cancel needs send_after > now.
		r.advance(services.MailHold - time.Millisecond)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = r.appr.Cancel(context.Background(), id, jay) }()
		go func() { defer wg.Done(); r.env.Svc.SendDueMail(context.Background()) }()
		wg.Wait()
		r.advance(time.Minute)
		r.env.Svc.SendDueMail(context.Background())
		if r.sender.n() > 1 {
			t.Fatalf("round %d: %d sends", i, r.sender.n())
		}
		if st := r.status(id); st == "dismissed" && r.sender.n() != 0 {
			t.Fatalf("round %d: cancelled but sent", i)
		}
	}
}

// A row confirmed before the process started and not yet attempted is not sent; confirming again starts a new hold.
func TestMailRestartAsksAgain(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	id := r.confirmed(okMail)
	r.advance(10 * time.Second)
	restart := r.env.Svc.Now()
	r.env.Svc.MailProcessStart = restart
	r.appr.ProcessStart = restart
	r.advance(time.Minute)
	if got := r.env.Svc.SendDueMail(context.Background()); got != 0 || r.sender.n() != 0 {
		t.Fatalf("sent a row confirmed before the restart (%d)", got)
	}
	cards, err := r.appr.Cards(context.Background(), nil)
	_ = cards
	_ = err
	if _, err := r.appr.Confirm(context.Background(), id, r.hash(id), jay); !errors.Is(err, approvals.ErrStepUp) {
		t.Fatalf("re-confirm without password: %v", err)
	}
	if _, err := r.appr.Confirm(context.Background(), id, r.hash(id), jayPw); err != nil {
		t.Fatalf("re-confirm: %v", err)
	}
	r.env.Svc.SendDueMail(context.Background())
	if r.sender.n() != 0 {
		t.Fatal("sent inside the new hold")
	}
	r.advance(services.MailHold + time.Second)
	r.env.Svc.SendDueMail(context.Background())
	if r.sender.n() != 1 || r.status(id) != "applied" {
		t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
	}
}

// c4: the same row run twice, or by two racing workers, calls the sender once.
func TestMailIdempotency(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	id := r.confirmed(okMail)
	r.advance(services.MailHold + time.Second)
	// A second Service on the same database stands for a second worker.
	other := services.New(r.env.Svc.Repo)
	other.Clock = r.env.Svc.Clock
	other.MailSender, other.MailGate, other.MailMACKeyPath, other.MailProcessStart = r.sender, r.env.Svc.MailGate, r.env.Svc.MailMACKeyPath, r.start
	var wg sync.WaitGroup
	for _, s := range []*services.Service{r.env.Svc, other, r.env.Svc, other} {
		wg.Add(1)
		go func(s *services.Service) { defer wg.Done(); s.SendDueMail(context.Background()) }(s)
	}
	wg.Wait()
	r.env.Svc.SendDueMail(context.Background())
	if r.sender.n() != 1 || r.status(id) != "applied" {
		t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
	}
	if _, err := r.appr.Confirm(context.Background(), id, r.hash(id), jayPw); !errors.Is(err, approvals.ErrUsed) {
		t.Fatalf("second confirm err = %v", err)
	}
	var key string
	_ = r.env.DB.QueryRow(`SELECT idem_key FROM approval_requests WHERE id = ?`, id).Scan(&key)
	_, err := r.env.DB.Exec(`INSERT INTO approval_requests (agent, kind, origin, payload, payload_hash, idem_key, created_at, expires_at)
		SELECT agent, kind, origin, payload, payload_hash, idem_key, created_at, expires_at FROM approval_requests WHERE id = ?`, id)
	if err == nil {
		t.Fatal("a second row with the same idem_key was accepted")
	}
	if want := "<" + key[:40] + "@"; !strings.HasPrefix(r.sender.calls[0].MessageID, want) {
		t.Fatalf("message id %q is not derived from the key", r.sender.calls[0].MessageID)
	}
}

// c4: a timeout after the stamp leaves the row applying with its stamp, and nothing tries again.
func TestMailTimeoutIsNotRetried(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	r.sender.err = errors.New("timeout")
	id := r.sendOnce(okMail)
	for i := 0; i < 3; i++ {
		r.advance(time.Minute)
		r.env.Svc.SendDueMail(context.Background())
	}
	var attempt *string
	_ = r.env.DB.QueryRow(`SELECT attempt_at FROM approval_requests WHERE id = ?`, id).Scan(&attempt)
	if r.sender.n() != 1 || r.status(id) != "applying" || attempt == nil || r.sendRows("unknown") != 1 {
		t.Fatalf("calls %d status %s stamp %v unknown rows %d", r.sender.n(), r.status(id), attempt, r.sendRows("unknown"))
	}
}

func TestMailDefiniteRefusalFailsTheRow(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	r.sender.err = services.ErrMailRefused
	id := r.sendOnce(okMail)
	if r.status(id) != "failed" || r.sendRows("refused") != 1 || r.sender.n() != 1 {
		t.Fatalf("status %s refused rows %d", r.status(id), r.sendRows("refused"))
	}
}

func TestMailGateOffSendsNothing(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	r.env.Svc.MailGate = func(context.Context) bool { return false }
	id := r.sendOnce(okMail)
	if r.sender.n() != 0 || r.status(id) != "failed" || r.sendRows("gate_off") != 1 {
		t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
	}
}

// c3 audit: no address, subject or body in any audit row; the new-address table holds only MACs.
func TestMailAuditAndAddressTableHoldNoClearText(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	r.sendOnce(`{"to":["planted.person@example.com"],"subject":"Planted subject words","body":"Planted body words here"}`)
	if r.sender.n() != 1 {
		t.Fatal("not sent")
	}
	rows, err := r.env.DB.Query(`SELECT COALESCE(detail,'') || ' ' || COALESCE(target_ref,'') || ' ' || COALESCE(actor_ref,'') FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		for _, bad := range []string{"planted", "example.com", "Planted"} {
			if strings.Contains(s, bad) {
				t.Fatalf("audit row holds %q: %s", bad, s)
			}
		}
	}
	var mac string
	if err := r.env.DB.QueryRow(`SELECT addr_mac FROM mail_send_addresses`).Scan(&mac); err != nil || len(mac) != 64 || strings.Contains(mac, "planted") {
		t.Fatalf("mac %q err %v", mac, err)
	}
	if r.sendRows("sent") != 1 {
		t.Fatal("not exactly one zoho.mail.send row")
	}
}

// c3 caps: the 11th in an hour, the 31st in a day and the 6th new address in a day are refused before the provider.
func TestMailCaps(t *testing.T) {
	t.Parallel()
	seed := func(r *mailRig, n int, ago time.Duration) {
		at := r.env.Svc.Now().Add(-ago).UTC().Format("2006-01-02T15:04:05.000000000Z")
		for i := 0; i < n; i++ {
			key := strings.Repeat("a", 60) + string(rune('0'+i/100)) + string(rune('0'+i/10%10)) + string(rune('0'+i%10)) + string(rune('a'+int(ago/time.Minute)%26))
			if _, err := r.env.DB.Exec(`INSERT INTO approval_requests (agent, kind, origin, payload, payload_hash, idem_key, status, created_at, expires_at, decided_at, send_after, attempt_at)
				VALUES ('secretary', 'zoho.mail.send', 'chat', '{}', ?, ?, 'applied', ?, ?, ?, ?, ?)`, strings.Repeat("b", 64), key, at, at, at, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("hour", func(t *testing.T) {
		r := newMailRig(t)
		seed(r, 10, 10*time.Minute)
		id := r.sendOnce(okMail)
		if r.sender.n() != 0 || r.status(id) != "failed" || r.sendRows("cap") != 1 {
			t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
		}
	})
	t.Run("hour allows ten", func(t *testing.T) {
		r := newMailRig(t)
		seed(r, 9, 10*time.Minute)
		r.sendOnce(okMail)
		if r.sender.n() != 1 {
			t.Fatal("the 10th send was refused")
		}
	})
	t.Run("day", func(t *testing.T) {
		r := newMailRig(t)
		seed(r, 30, 3*time.Hour)
		id := r.sendOnce(okMail)
		if r.sender.n() != 0 || r.status(id) != "failed" || r.sendRows("cap") != 1 {
			t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
		}
	})
	t.Run("new addresses", func(t *testing.T) {
		r := newMailRig(t)
		five := `{"to":["a1@example.com","a2@example.com","a3@example.com","a4@example.com","a5@example.com"],"subject":"Five","body":"Five new"}`
		r.sendOnce(five)
		if r.sender.n() != 1 {
			t.Fatal("five new addresses were refused")
		}
		// A known address is free; a sixth new one is not.
		r.sendOnce(`{"to":["a1@example.com"],"subject":"Again","body":"Known"}`)
		if r.sender.n() != 2 {
			t.Fatal("a known address was counted as new")
		}
		id := r.sendOnce(`{"to":["a6@example.com"],"subject":"Six","body":"Sixth new"}`)
		if r.sender.n() != 2 || r.status(id) != "failed" || r.sendRows("cap") != 1 {
			t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
		}
	})
}

// The size limit counts bytes and refuses; it never cuts.
func TestMailSizeLimitByBytes(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	mail := func(body string) string {
		b, _ := json.Marshal(map[string]any{"to": []string{"pat@example.com"}, "subject": "Example", "body": body})
		return string(b)
	}
	if _, err := r.propose(mail(strings.Repeat("a", 3000)), false); err != nil {
		t.Fatalf("3000 bytes: %v", err)
	}
	if _, err := r.propose(mail(strings.Repeat("a", 3001)), false); !errors.Is(err, approvals.ErrInvalid) {
		t.Fatalf("3001 bytes: %v", err)
	}
	// 1501 two-byte letters are 1501 characters but 3002 bytes.
	if _, err := r.propose(mail(strings.Repeat("é", 1501)), false); !errors.Is(err, approvals.ErrInvalid) {
		t.Fatalf("3002 bytes of 1501 characters: %v", err)
	}
	if _, err := r.propose(mail(strings.Repeat("é", 1500)), false); err != nil {
		t.Fatalf("3000 bytes of 1500 characters: %v", err)
	}
}

// The canonical JSON must fit the row's 4096-byte CHECK: at the cap accepted, one byte over refused, escapes counted.
func TestMailCanonicalPayloadCap(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	long := func(c string) string { return c + strings.Repeat("a", 241) + "@example.com" } // 254 bytes
	build := func(body string) string {
		b, _ := json.Marshal(map[string]any{
			"to": []string{long("1"), long("2"), long("3"), long("4")},
			"cc": []string{}, "bcc": []string{},
			"subject": strings.Repeat("s", 200), "body": body})
		return string(b)
	}
	// The canonical order is to, cc, bcc, subject, body; the map above marshals sorted, so measure with the real shape.
	type shape struct {
		To      []string `json:"to"`
		Cc      []string `json:"cc"`
		Bcc     []string `json:"bcc"`
		Subject string   `json:"subject"`
		Body    string   `json:"body"`
	}
	size := func(body string) int {
		b, _ := json.Marshal(shape{To: []string{long("1"), long("2"), long("3"), long("4")}, Cc: []string{}, Bcc: []string{}, Subject: strings.Repeat("s", 200), Body: body})
		return len(b)
	}
	n := 4096 - size("")
	if n < 1 || n > 3000 {
		t.Fatalf("test setup: body of %d bytes", n)
	}
	if _, err := r.propose(build(strings.Repeat("a", n)), false); err != nil {
		t.Fatalf("at the cap (%d): %v", size(strings.Repeat("a", n)), err)
	}
	if _, err := r.propose(build(strings.Repeat("a", n+1)), false); !errors.Is(err, approvals.ErrInvalid) {
		t.Fatalf("one byte over: %v", err)
	}
	// Quotes escape to two bytes each, so a short-looking body can be over.
	if _, err := r.propose(build(strings.Repeat(`"`, n/2+1)), false); !errors.Is(err, approvals.ErrInvalid) {
		t.Fatalf("escapes not counted: %v", err)
	}
	if r.count(`SELECT COUNT(*) FROM approval_requests WHERE length(payload) > 4096`) != 0 {
		t.Fatal("a payload over the cap was stored")
	}
}

func TestMailPayloadRules(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	for name, p := range map[string]string{
		"from field":        `{"from":"x@example.com","to":["pat@example.com"],"subject":"s","body":"b"}`,
		"no recipient":      `{"to":[],"subject":"s","body":"b"}`,
		"display name":      `{"to":["Pat <pat@example.com>"],"subject":"s","body":"b"}`,
		"newline in addr":   `{"to":["pat@example.com\nbcc: x@example.com"],"subject":"s","body":"b"}`,
		"newline in subj":   `{"to":["pat@example.com"],"subject":"s\r\nbcc: x@example.com","body":"b"}`,
		"eleven recipients": `{"to":["a1@example.com","a2@example.com","a3@example.com","a4@example.com","a5@example.com","a6@example.com","a7@example.com","a8@example.com","a9@example.com","a10@example.com","a11@example.com"],"subject":"s","body":"b"}`,
		"duplicate":         `{"to":["a@example.com"],"cc":["A@example.com"],"subject":"s","body":"b"}`,
		"empty body":        `{"to":["pat@example.com"],"subject":"s","body":" "}`,
		"unknown field":     `{"to":["pat@example.com"],"subject":"s","body":"b","html":"<b>x</b>"}`,
	} {
		if _, err := r.propose(p, false); !errors.Is(err, approvals.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Not allowed after reading outside text (S11).
	if _, err := r.propose(okMail, true); !errors.Is(err, approvals.ErrTainted) {
		t.Fatalf("tainted: %v", err)
	}
}

// The refused-words list is unchanged by this ticket (send stays unreachable for any provider profile).
func TestSendScopeWordsUnchanged(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("scoped_transport.go")
	if err != nil {
		t.Fatal(err)
	}
	want := `var sendScopeWords = []string{"send", "smtp", "app_password", "app-password", "mail.send", "gmail.compose"}`
	if !strings.Contains(string(b), want) {
		t.Fatal("sendScopeWords changed")
	}
}

// The address-cap key comes from a 0600 file, never the environment or config.
func TestMailKeyNeverFromEnvironment(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("mail_send.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"os.Getenv", "os.LookupEnv", "internal/config", "config."} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("mail_send.go mentions %q", bad)
		}
	}
	r := newMailRig(t)
	r.sendOnce(okMail)
	info, err := os.Stat(r.env.Svc.MailMACKeyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", info, err)
	}
}

// The card states follow the row: password field, hold with Cancel, not known, ask again, sent.
func TestMailCardStates(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	ctx := context.Background()
	qid, _ := r.env.Svc.Repo.AddAssistantQuestion("q", r.env.Svc.Now())
	id, err := r.appr.Propose(ctx, approvals.ProposeInput{Agent: "secretary", Kind: services.KindMailSend, Origin: "chat", QuestionID: qid, Payload: []byte(okMail)})
	if err != nil {
		t.Fatal(err)
	}
	card := func() approvals.Card {
		cs, err := r.appr.Cards(ctx, []int64{qid})
		if err != nil || len(cs) != 1 {
			t.Fatalf("cards %v %v", cs, err)
		}
		return cs[0]
	}
	if c := card(); c.State != approvals.StatePending || !c.NeedsPassword || c.Heading != "Send this email?" || c.Lines[0].Value != "Company mailbox" {
		t.Fatalf("pending card %+v", c)
	}
	if _, err := r.appr.Confirm(ctx, id, r.hash(id), jayPw); err != nil {
		t.Fatal(err)
	}
	if c := card(); c.State != approvals.StateHolding || c.CancelURL == "" || c.HoldSeconds < 1 || c.HoldSeconds > 21 {
		t.Fatalf("holding card %+v", c)
	}
	r.advance(services.MailHold + time.Second)
	if c := card(); c.State != approvals.StateSending {
		t.Fatalf("sending card %+v", c)
	}
	r.sender.err = errors.New("timeout")
	r.env.Svc.SendDueMail(ctx)
	if c := card(); c.State != approvals.StateUnknown || c.CancelURL != "" || c.ConfirmURL != "" {
		t.Fatalf("unknown card %+v", c)
	}
	// Ask again after a restart.
	id2, _ := r.appr.Propose(ctx, approvals.ProposeInput{Agent: "secretary", Kind: services.KindMailSend, Origin: "chat", QuestionID: qid, Payload: []byte(okMail)})
	if _, err := r.appr.Confirm(ctx, id2, r.hash(id2), jayPw); err != nil {
		t.Fatal(err)
	}
	r.advance(time.Minute)
	r.appr.ProcessStart = r.env.Svc.Now()
	cs, _ := r.appr.Cards(ctx, []int64{qid})
	if cs[1].State != approvals.StateAskAgain || cs[1].ConfirmURL == "" {
		t.Fatalf("ask-again card %+v", cs[1])
	}
}

// A crash between the attempt stamp and the outcome leaves a stamp and no audit
// row; the startup sweep writes the one missing unknown row, once, and the row is never sent.
func TestMailCrashAfterStampGetsOneUnknownAuditRow(t *testing.T) {
	t.Parallel()
	r := newMailRig(t)
	ctx := context.Background()
	id := r.confirmed(okMail)
	r.advance(services.MailHold + time.Second)
	// The crash: the stamp is committed, the process dies before the provider call and the audit row.
	tx, err := r.env.Svc.Repo.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := r.env.Svc.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	if ok, err := r.env.Svc.Repo.StampSendAttemptTx(tx, id, now, r.start.UTC().Format("2006-01-02T15:04:05.000000000Z")); err != nil || !ok {
		t.Fatalf("stamp: %v %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if r.sendRows("unknown") != 0 {
		t.Fatal("an audit row exists before the sweep")
	}
	if got := r.env.Svc.SweepUnauditedMailAttempts(ctx); got != 1 {
		t.Fatalf("swept %d", got)
	}
	if got := r.env.Svc.SweepUnauditedMailAttempts(ctx); got != 0 || r.sendRows("unknown") != 1 {
		t.Fatalf("second sweep %d, unknown rows %d", got, r.sendRows("unknown"))
	}
	r.advance(time.Minute)
	r.env.Svc.SendDueMail(ctx)
	if r.sender.n() != 0 || r.status(id) != "applying" {
		t.Fatalf("calls %d status %s", r.sender.n(), r.status(id))
	}
	// A finished attempt is not swept again: its own row exists.
	id2 := r.sendOnce(okMail)
	if got := r.env.Svc.SweepUnauditedMailAttempts(ctx); got != 0 || r.status(id2) != "applied" || r.sendRows("sent") != 1 {
		t.Fatalf("sweep %d status %s", got, r.status(id2))
	}
}
