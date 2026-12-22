package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// The send engine for the company mailbox (GYST-322, ADR 0017 section 8, 19A
// M14 and M22). The Secretary only drafts. A send happens when Jay taps
// Confirm with his password checked in that request; the row then waits out a
// 20 second hold (Cancel works), and a separate worker, outside jobs and
// assistant turns, makes at most one provider call through MailSender. The
// provider itself is not in this file: a later PR plugs in the transport.

const (
	// KindMailSend is the approval kind and the audit action.
	KindMailSend = "zoho.mail.send"
	// MailHold is the time between Confirm and the first attempt.
	MailHold = 20 * time.Second

	// The caps are counted on attempts, so a Cancel or a refusal never uses one up.
	mailMaxPerHour     = 10
	mailMaxPerDay      = 30
	mailMaxNewPerDay   = 5
	mailMaxRecipients  = 10
	mailMaxBodyBytes   = 3000 // Jay, GYST-322 Q2: about 3000 characters, plain text
	mailMaxSubjectRune = 200
	mailMaxAddrBytes   = 254
	mailSendTimeout    = 30 * time.Second
	mailPoll           = 2 * time.Second
)

// MailMessage is exactly what the sender receives: the stored canonical fields
// and a Message-ID, nothing else. There is no From: the transport takes the
// company mailbox identity from its own grant.
type MailMessage struct {
	MessageID string
	To, Cc    []string
	Bcc       []string
	Subject   string
	Body      string
}

// MailSender makes the one provider call. nil means accepted. ErrMailRefused
// means the provider definitely refused and nothing was sent; any other error
// (timeout, 5xx, crash) means it is not known whether the mail left.
type MailSender interface {
	Send(ctx context.Context, m MailMessage) error
}

// ErrMailRefused is a definite refusal by the provider.
var ErrMailRefused = errors.New("mail refused")

// ---- payload -----------------------------------------------------------------

type mailPayload struct {
	To      []string `json:"to"`
	Cc      []string `json:"cc"`
	Bcc     []string `json:"bcc"`
	Subject string   `json:"subject"`
	Body    string   `json:"body"`
}

var mailAddrPattern = regexp.MustCompile(`^[a-z0-9._%+'-]+@[a-z0-9-]+(\.[a-z0-9-]+)+$`)

func cleanAddrs(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, a := range in {
		a = strings.ToLower(strings.TrimSpace(a))
		// A bare address only: no display name, no CR or LF, no angle brackets.
		if len(a) > mailMaxAddrBytes || !mailAddrPattern.MatchString(a) {
			return nil, errBadPayload
		}
		out = append(out, a)
	}
	return out, nil
}

// validateMail is strict decode plus every rule, and returns the canonical form.
// A payload with a from field fails strictDecode (unknown field). A body over
// the byte limit is refused, never cut.
func validateMail(raw []byte) ([]byte, mailPayload, error) {
	var p mailPayload
	if err := strictDecode(raw, &p); err != nil {
		return nil, p, err
	}
	var err error
	if p.To, err = cleanAddrs(p.To); err != nil {
		return nil, p, err
	}
	if p.Cc, err = cleanAddrs(p.Cc); err != nil {
		return nil, p, err
	}
	if p.Bcc, err = cleanAddrs(p.Bcc); err != nil {
		return nil, p, err
	}
	seen := map[string]bool{}
	for _, list := range [][]string{p.To, p.Cc, p.Bcc} {
		for _, a := range list {
			if seen[a] {
				return nil, p, errBadPayload
			}
			seen[a] = true
		}
	}
	if len(p.To) == 0 || len(seen) > mailMaxRecipients {
		return nil, p, errBadPayload
	}
	if p.Subject, err = cleanText(p.Subject, 1, mailMaxSubjectRune, false); err != nil {
		return nil, p, err
	}
	if p.Body, err = cleanText(p.Body, 1, mailMaxBodyBytes, true); err != nil {
		return nil, p, err
	}
	if len(p.Body) > mailMaxBodyBytes {
		return nil, p, errBadPayload
	}
	canonical, err := json.Marshal(p)
	return canonical, p, err
}

func (p mailPayload) recipients() []string {
	out := append(append(append([]string{}, p.To...), p.Cc...), p.Bcc...)
	return out
}

// ---- the approval Action -------------------------------------------------------

type mailSend struct{ s *Service }

func (*mailSend) Kind() string                  { return KindMailSend }
func (*mailSend) Agent() string                 { return secretaryAgent }
func (*mailSend) AllowedWhenTainted() bool      { return false } // S11: never after reading outside text
func (*mailSend) StepUp() approvals.StepUpLevel { return approvals.StepUpReauth }
func (*mailSend) Hold() time.Duration           { return MailHold }

func (*mailSend) Validate(raw []byte) ([]byte, error) {
	c, _, err := validateMail(raw)
	return c, err
}

func (a *mailSend) Card(canonical []byte) approvals.CardLines {
	var p mailPayload
	_ = json.Unmarshal(canonical, &p)
	lines := []approvals.CardLine{{Label: "From", Value: "Company mailbox"}}
	for _, g := range []struct {
		label string
		list  []string
	}{{"To", p.To}, {"Cc", p.Cc}, {"Bcc", p.Bcc}} {
		for _, r := range g.list {
			lines = append(lines, approvals.CardLine{Label: g.label, Value: r})
		}
	}
	lines = append(lines, approvals.CardLine{Label: "Subject", Value: p.Subject}, approvals.CardLine{Label: "Message", Value: p.Body})
	if n := a.s.newRecipientCount(p); n > 0 {
		lines = append(lines, approvals.CardLine{Label: "New", Value: fmt.Sprintf("%d new recipient(s): you have not sent to them before", n)})
	}
	return approvals.CardLines{Heading: "Send this email?", Lines: lines}
}

// Apply is never called: the kind is Deferred, so Confirm only claims the row
// and the worker sends.
func (*mailSend) Apply(context.Context, *sql.Tx, approvals.Proposal) (approvals.Ref, error) {
	return approvals.Ref{}, errors.New("mail.send is applied by the send worker")
}

// ---- new-address cap -------------------------------------------------------------

// mailMAC is the keyed HMAC of an address. The key is a 0600 file, never the
// environment, so a copy of the database alone cannot test a guessed address.
func (s *Service) mailKey(create bool) ([]byte, error) {
	if s.MailMACKeyPath == "" {
		return nil, errors.New("no mac key path")
	}
	key, err := sealbox.ReadKeyFile(s.MailMACKeyPath)
	if errors.Is(err, sealbox.ErrKeyMissing) && create {
		key, err = sealbox.CreateKeyFile(s.MailMACKeyPath)
		if err != nil { // lost a race with another process
			key, err = sealbox.ReadKeyFile(s.MailMACKeyPath)
		}
	}
	return key, err
}

func macOf(key []byte, addr string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(strings.ToLower(addr)))
	return hex.EncodeToString(m.Sum(nil))
}

// newRecipientCount is for the card only. With no key yet nothing was ever
// sent, so every recipient is new. It reads and never creates the key.
func (s *Service) newRecipientCount(p mailPayload) int {
	key, err := s.mailKey(false)
	if err != nil {
		if errors.Is(err, sealbox.ErrKeyMissing) {
			return len(p.recipients())
		}
		return 0
	}
	var macs []string
	for _, a := range p.recipients() {
		macs = append(macs, macOf(key, a))
	}
	known, err := s.Repo.KnownSendAddresses(context.Background(), macs)
	if err != nil {
		return 0
	}
	return len(macs) - len(known)
}

// ---- the worker ----------------------------------------------------------------

// RunMailWorker sends due, confirmed mail until ctx ends. It does nothing when
// there is no sender or the process start is unknown: without the start it
// could not tell a row confirmed before a restart.
func (s *Service) RunMailWorker(ctx context.Context) {
	if s.MailSender == nil || s.MailProcessStart.IsZero() {
		return
	}
	// Once, before any attempt of this run: no attempt is in flight in this
	// process yet, so a stamp without an audit row can only be a crash leftover.
	s.SweepUnauditedMailAttempts(ctx)
	t := time.NewTicker(mailPoll)
	defer t.Stop()
	for {
		s.SendDueMail(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SweepUnauditedMailAttempts writes the missing zoho.mail.send row (result
// unknown) for every attempt that was stamped but whose process died before the
// outcome and its row were written. The row stays applying and is never sent
// again; this only restores the one-row-per-attempt audit trail.
func (s *Service) SweepUnauditedMailAttempts(ctx context.Context) int {
	rows, err := s.Repo.UnauditedSendAttempts(ctx, KindMailSend, AuditActionMailSend)
	if err != nil {
		slog.Error("mail attempt sweep failed", "event", "mail.send.sweep_failed")
		return 0
	}
	n := 0
	for _, row := range rows {
		recipients := 0
		if _, p, err := validateMail([]byte(row.Payload)); err == nil {
			recipients = len(p.recipients())
		}
		tx, err := s.Repo.BeginTx(ctx)
		if err != nil {
			continue
		}
		if err := s.mailAudit(ctx, tx, row.ID, "unknown", AuditOutcomeFailed, recipients); err == nil && tx.Commit() == nil {
			n++
		}
		tx.Rollback()
	}
	return n
}

// SendDueMail handles every due row once and returns how many provider calls it
// made. Several callers may run at once (tests do): the guarded UPDATE in
// StampSendAttemptTx lets only one of them reach the provider for a row.
func (s *Service) SendDueMail(ctx context.Context) int {
	if s.MailSender == nil || s.MailProcessStart.IsZero() {
		return 0
	}
	now := clock.FormatInstant(s.Now())
	rows, err := s.Repo.DueSends(ctx, KindMailSend, now, clock.FormatInstant(s.MailProcessStart))
	if err != nil {
		slog.Error("mail send listing failed", "event", "mail.send.list_failed")
		return 0
	}
	calls := 0
	for _, row := range rows {
		if s.sendOne(ctx, row) {
			calls++
		}
	}
	return calls
}

// mailAudit writes the one zoho.mail.send row of a decision or attempt. Fixed
// words and a count only: never an address, subject, body, credential or host.
func (s *Service) mailAudit(ctx context.Context, tx *sql.Tx, id int64, result, outcome string, recipients int) error {
	return s.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: AuditActorMachine, ActorRef: "worker:mail", Ingress: AuditIngressInternal,
		Action: AuditActionMailSend, TargetRef: fmt.Sprintf("approval:%d", id), Outcome: outcome,
		Detail: fmt.Sprintf("result=%s recipients=%d", result, recipients),
	})
}

// closeUnsent ends a due row that is refused before any provider call.
func (s *Service) closeUnsent(ctx context.Context, row repository.ApprovalRequest, result string, recipients int) {
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback()
	ok, err := s.Repo.CloseUnsentTx(tx, row.ID)
	if err != nil || !ok {
		return // Cancel or another worker got there first
	}
	if err := s.mailAudit(ctx, tx, row.ID, result, AuditOutcomeDenied, recipients); err != nil {
		return
	}
	_ = tx.Commit()
}

// sendOne reports whether it made the provider call.
func (s *Service) sendOne(ctx context.Context, row repository.ApprovalRequest) bool {
	// One decision at a time inside a process, so the cap counts below cannot be
	// raced by a second local worker. Across processes the stamp UPDATE still
	// guarantees at most one call per row.
	s.mailMu.Lock()
	defer s.mailMu.Unlock()

	// The message is the stored canonical payload and nothing else: the hash is
	// checked again here, and the payload must still validate to the same bytes.
	canonical, p, verr := validateMail([]byte(row.Payload))
	if approvals.Hash([]byte(row.Payload)) != row.PayloadHash || verr != nil || !bytes.Equal(canonical, []byte(row.Payload)) {
		s.closeUnsent(ctx, row, "changed", 0)
		return false
	}
	recips := p.recipients()
	if s.MailGate == nil || !s.MailGate(ctx) {
		s.closeUnsent(ctx, row, "gate_off", len(recips))
		return false
	}
	key, err := s.mailKey(true)
	if err != nil {
		slog.Error("mail address key unavailable", "event", "mail.send.key_unavailable")
		return false // the row waits; nothing is sent without the cap
	}
	now := s.Now()
	nowS := clock.FormatInstant(now)
	hourly, e1 := s.Repo.CountSendAttempts(ctx, KindMailSend, clock.FormatInstant(now.Add(-time.Hour)))
	daily, e2 := s.Repo.CountSendAttempts(ctx, KindMailSend, clock.FormatInstant(now.Add(-24*time.Hour)))
	var macs []string
	for _, a := range recips {
		macs = append(macs, macOf(key, a))
	}
	known, e3 := s.Repo.KnownSendAddresses(ctx, macs)
	newToday, e4 := s.Repo.CountNewSendAddresses(ctx, clock.FormatInstant(now.Add(-24*time.Hour)))
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
		slog.Error("mail send caps unreadable", "event", "mail.send.caps_failed")
		return false
	}
	if hourly >= mailMaxPerHour || daily >= mailMaxPerDay || newToday+len(macs)-len(known) > mailMaxNewPerDay {
		s.closeUnsent(ctx, row, "cap", len(recips))
		return false
	}

	// The one guarded attempt: stamp, record the new addresses and commit before
	// the provider is called. Only RowsAffected == 1 may go on, so a Cancel that
	// won, a restart, or a second worker ends here.
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	ok, err := s.Repo.StampSendAttemptTx(tx, row.ID, nowS, clock.FormatInstant(s.MailProcessStart))
	if err != nil || !ok {
		return false
	}
	if err := s.Repo.AddSendAddressesTx(tx, macs, nowS); err != nil {
		return false
	}
	if err := tx.Commit(); err != nil {
		return false
	}

	// Never retried: whatever happens next, the stamp stays.
	cctx, cancel := context.WithTimeout(ctx, mailSendTimeout)
	defer cancel()
	sendErr := s.MailSender.Send(cctx, MailMessage{
		// Derived from the idempotency key so the same row always carries the same id.
		MessageID: "<" + row.IdemKey[:40] + "@gyst.invalid>",
		To:        p.To, Cc: p.Cc, Bcc: p.Bcc, Subject: p.Subject, Body: p.Body,
	})

	status, ref, result, outcome := "applied", "mail:sent", "sent", AuditOutcomeSuccess
	switch {
	case sendErr == nil:
	case errors.Is(sendErr, ErrMailRefused):
		status, ref, result, outcome = "failed", "", "refused", AuditOutcomeDenied
	default:
		// Not known whether it left: the row stays applying with its stamp; Jay
		// checks Sent. It is never tried again.
		status, result, outcome = "", "unknown", AuditOutcomeFailed
	}
	ftx, err := s.Repo.BeginTx(context.WithoutCancel(ctx))
	if err != nil {
		slog.Error("mail send outcome not recorded", "event", "mail.send.outcome_failed")
		return true
	}
	defer ftx.Rollback()
	if status != "" {
		if _, err := s.Repo.FinishSendTx(ftx, row.ID, status, ref); err != nil {
			slog.Error("mail send outcome not recorded", "event", "mail.send.outcome_failed")
			return true
		}
	}
	if err := s.mailAudit(context.WithoutCancel(ctx), ftx, row.ID, result, outcome, len(recips)); err != nil {
		slog.Error("mail send audit failed", "event", "mail.send.audit_failed")
		return true
	}
	_ = ftx.Commit()
	return true
}
