package approvals

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
)

const (
	// TTL is how long a proposal can be confirmed, counted from its creation.
	TTL = 30 * time.Minute
	// MaxPerTurn and MaxPending are the S23 "not bulk" caps.
	MaxPerTurn = 5
	MaxPending = 10
	// MaxPayloadBytes mirrors the approval_requests payload CHECK.
	MaxPayloadBytes = 4096
)

// Origins and agents are Go lists, not SQL CHECKs, so a later ticket adds one
// without a migration.
var (
	origins = map[string]bool{"chat": true}
	agents  = map[string]bool{"secretary": true}
)

// Where a confirmed proposal sends the browser next. A fixed map: the redirect
// never comes from a request field.
var originRedirect = map[string]string{"chat": "/assistant#latest"}

// RedirectFor is the page to show after Confirm or Dismiss of a row from origin.
func RedirectFor(origin string) string {
	if p, ok := originRedirect[origin]; ok {
		return p
	}
	return "/assistant"
}

// Auditor writes audit rows. services.Service is the implementation.
type Auditor interface {
	RecordAudit(ctx context.Context, e repository.AuditEvent) error
	RecordAuditTx(ctx context.Context, tx *sql.Tx, e repository.AuditEvent) error
}

// Service is the proposal and Confirm engine. Build one per process.
type Service struct {
	Repo  *repository.Repository
	Audit Auditor
	// Guard is the S16 check on a payload; a non-nil error is a hit. Nil fails
	// closed (every proposal is refused as withheld).
	Guard func([]byte) error
	// Enabled says whether the agent is switched on (Secretary off switch, S36).
	Enabled func(agent string) bool
	Now     func() time.Time
	// ProcessStart is when this process began (GYST-322). A deferred send that
	// was confirmed before it and never attempted is not sent on its own: the
	// card asks again. Zero means unknown, and then nothing counts as restarted
	// here while the send worker refuses to run.
	ProcessStart time.Time

	mu      sync.RWMutex
	actions map[string]Action
}

// Register adds an Action. A duplicate kind, an unknown agent or a nil Action
// panics at start-up, never at run time.
func (s *Service) Register(a Action) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actions == nil {
		s.actions = map[string]Action{}
	}
	if a == nil || a.Kind() == "" || !agents[a.Agent()] || s.actions[a.Kind()] != nil {
		panic("approvals: bad or duplicate action")
	}
	s.actions[a.Kind()] = a
}

func (s *Service) action(kind string) Action {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.actions[kind]
}

// ProposeInput is one proposal from an agent.
type ProposeInput struct {
	Agent      string
	Kind       string
	Origin     string
	QuestionID int64
	Payload    []byte
	Tainted    bool
	RequestID  string
}

func (s *Service) ready() bool {
	return s != nil && s.Repo != nil && s.Audit != nil && s.Now != nil && s.Enabled != nil
}

// Hash is the SHA-256 of the canonical payload, in hex.
func Hash(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

func idemKey(id int64, hash string) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(id, 10) + "|" + hash))
	return hex.EncodeToString(sum[:])
}

// refuse writes the one audit row of a refusal. Fixed words only: a reason
// code and the kind, never payload text. The agent is in the actor ref, not
// the detail: the sanitiser redacts a detail holding the word secret, and the
// agent name contains it. A failed write is logged by
// code, and the refusal still stands.
func (s *Service) refuse(ctx context.Context, reason, kind, agent, target string, actorType, actorRef, ingress, requestID string) {
	if actorType == "" {
		actorType, actorRef, ingress = "machine", "agent:"+safeWord(agent), "internal"
	}
	err := s.Audit.RecordAudit(ctx, repository.AuditEvent{
		ActorType: actorType, ActorRef: actorRef, Ingress: ingress,
		Action: "approval.refuse", TargetRef: target, Outcome: "denied",
		Detail:    fmt.Sprintf("reason=%s kind=%s", reason, safeWord(kind)),
		RequestID: requestID,
	})
	if err != nil {
		slog.Error("approval refusal audit failed", "event", "approval.audit_failed", "reason", reason)
	}
}

// safeWord keeps a kind or agent name fit for the audit detail: letters,
// digits and . _ - only, at most 40. Anything else is "other".
func safeWord(s string) string {
	if s == "" || len(s) > 40 {
		return "other"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return "other"
		}
	}
	return s
}

// RefuseProposal writes the one audit row for a proposal refused before it
// reached Propose (the S16 guard on a tool's raw input).
func (s *Service) RefuseProposal(ctx context.Context, kind, agent, reason string) {
	if !s.ready() {
		return
	}
	s.refuse(ctx, safeWord(reason), kind, agent, "", "", "", "", "")
}

// Refuse writes the one audit row for a Confirm or Dismiss the handler refused
// before calling the Service (auth disabled, no checked session).
func (s *Service) Refuse(ctx context.Context, id int64, reason string, actor Actor) {
	if !s.ready() {
		return
	}
	row, _ := s.Repo.ApprovalByID(ctx, id)
	s.actorRefuse(ctx, safeWord(reason), row, id, actor)
}

// Propose stores a pending proposal and returns its id. Every refusal writes
// exactly one approval.refuse audit row and no approval row.
func (s *Service) Propose(ctx context.Context, in ProposeInput) (int64, error) {
	if !s.ready() {
		return 0, ErrUnavailable
	}
	deny := func(reason string, err error) (int64, error) {
		s.refuse(ctx, reason, in.Kind, in.Agent, "", "", "", "", in.RequestID)
		return 0, err
	}
	act := s.action(in.Kind)
	switch {
	case act == nil:
		return deny("unregistered_kind", ErrForbiddenKind)
	case act.Agent() != in.Agent || !agents[in.Agent]:
		return deny("agent", ErrForbiddenKind)
	case !origins[in.Origin]:
		return deny("origin", ErrForbiddenKind)
	case !s.Enabled(in.Agent):
		return deny("off", ErrOff)
	case in.Tainted && !act.AllowedWhenTainted():
		return deny("tainted_not_allowed", ErrTainted)
	case s.Guard == nil || s.Guard(in.Payload) != nil:
		return deny("guard", ErrWithheld)
	}
	if in.QuestionID != 0 {
		if n, err := s.Repo.CountApprovalsForQuestion(ctx, in.QuestionID); err != nil {
			return 0, ErrUnavailable
		} else if n >= MaxPerTurn {
			return deny("cap_turn", ErrCap)
		}
	}
	now := s.Now()
	if n, err := s.Repo.CountPendingApprovals(ctx, clock.FormatInstant(now)); err != nil {
		return 0, ErrUnavailable
	} else if n >= MaxPending {
		return deny("cap_pending", ErrCap)
	}
	canonical, err := act.Validate(in.Payload)
	if err != nil {
		return deny("invalid", ErrInvalid)
	}
	// The row's CHECK allows 4096 bytes. Counting the canonical bytes here (escapes
	// included) refuses a message that is too long instead of cutting it (GYST-322).
	if len(canonical) > MaxPayloadBytes {
		return deny("too_large", ErrInvalid)
	}
	// The canonical form is what Jay sees and what is hashed; it is checked again
	// because Validate may add words (defaults) the raw input did not hold.
	if s.Guard(canonical) != nil {
		return deny("guard", ErrWithheld)
	}
	hash := Hash(canonical)
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return 0, ErrUnavailable
	}
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer tx.Rollback()
	id, err := s.Repo.AddApprovalTx(tx, repository.ApprovalRequest{
		Agent: in.Agent, Kind: in.Kind, Origin: in.Origin, QuestionID: in.QuestionID,
		Payload: string(canonical), PayloadHash: hash, IdemKey: Hash(nonce[:]), Tainted: in.Tainted,
		CreatedAt: clock.FormatInstant(now), ExpiresAt: clock.FormatInstant(now.Add(TTL)),
	})
	if err != nil {
		return 0, ErrUnavailable
	}
	if err := s.Repo.SetApprovalIdemTx(tx, id, idemKey(id, hash)); err != nil {
		return 0, ErrUnavailable
	}
	taint := "0"
	if in.Tainted {
		taint = "1"
	}
	if err := s.Audit.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: "machine", ActorRef: "agent:" + safeWord(in.Agent), Ingress: "internal",
		Action: "approval.propose", TargetRef: "approval:" + strconv.FormatInt(id, 10), Outcome: "success",
		Detail: fmt.Sprintf("kind=%s tainted=%s", safeWord(in.Kind), taint), RequestID: in.RequestID,
	}); err != nil {
		return 0, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return 0, ErrUnavailable
	}
	return id, nil
}

func noSession(a Actor) bool { return a.SessionRef == "" || a.SessionRef == "session:none" }

func (s *Service) actorRefuse(ctx context.Context, reason string, row repository.ApprovalRequest, id int64, a Actor) {
	ref := a.Ref
	if noSession(a) || ref == "" {
		ref = "session:none"
	}
	s.refuse(ctx, reason, row.Kind, row.Agent, "approval:"+strconv.FormatInt(id, 10), "human", ref, ingressOr(a.Ingress), a.RequestID)
}

func ingressOr(i string) string {
	switch i {
	case "public", "tailnet", "internal", "job":
		return i
	}
	return "internal"
}

// Confirm applies one pending proposal. postedHash is the hash the card carried;
// it must equal both the stored hash and the hash of the stored payload. Nothing
// in the request body is used except that hash.
func (s *Service) Confirm(ctx context.Context, id int64, postedHash string, actor Actor) (Ref, error) {
	if !s.ready() {
		return Ref{}, ErrUnavailable
	}
	row, err := s.Repo.ApprovalByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		s.actorRefuse(ctx, "unknown", repository.ApprovalRequest{}, id, actor)
		return Ref{}, ErrUnknown
	}
	if err != nil {
		return Ref{}, ErrUnavailable
	}
	deny := func(reason string, err error) (Ref, error) {
		s.actorRefuse(ctx, reason, row, id, actor)
		return Ref{}, err
	}
	now := s.Now()
	act := s.action(row.Kind)
	_, deferred := act.(Deferred)
	// A held send that this process did not confirm and never attempted may be
	// confirmed again (fresh password, new hold); anything else non-pending is used.
	reconfirm := deferred && s.restarted(row)
	switch {
	case noSession(actor):
		return deny("signed_out", ErrNoSession)
	case row.Status != "pending" && !reconfirm:
		return deny("used", ErrUsed)
	case row.ExpiresAt <= clock.FormatInstant(now):
		return deny("expired", ErrExpired)
	case act == nil || act.Agent() != row.Agent || !agents[row.Agent] || !origins[row.Origin]:
		return deny("unregistered_kind", ErrForbiddenKind)
	case !s.Enabled(row.Agent):
		return deny("off", ErrOff)
	case act.StepUp() > StepUpReauth, act.StepUp() == StepUpReauth && !actor.PasswordChecked:
		return deny("step_up", ErrStepUp)
	case len(postedHash) != 64 || subtle.ConstantTimeCompare([]byte(postedHash), []byte(row.PayloadHash)) != 1,
		Hash([]byte(row.Payload)) != row.PayloadHash:
		return deny("changed", ErrChanged)
	}
	if s.Guard == nil || s.Guard([]byte(row.Payload)) != nil {
		// A stored payload that now holds a key is never applied; the row is closed.
		_, _ = s.Repo.MarkApprovalRefused(ctx, id, clock.FormatInstant(now))
		return deny("guard", ErrWithheld)
	}

	if d, ok := act.(Deferred); ok {
		return s.confirmDeferred(ctx, row, d.Hold(), actor, now, deny)
	}
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return Ref{}, ErrUnavailable
	}
	defer tx.Rollback()
	if err := s.Repo.ClaimApprovalTx(tx, id, row.PayloadHash, row.Agent, clock.FormatInstant(now)); err != nil {
		tx.Rollback()
		if errors.Is(err, repository.ErrApprovalNotClaimed) {
			return deny("used", ErrUsed)
		}
		return Ref{}, ErrUnavailable
	}
	ref, err := act.Apply(ctx, tx, Proposal{ID: id, Agent: row.Agent, Kind: row.Kind, Payload: []byte(row.Payload), Tainted: row.Tainted, Actor: actor})
	if err != nil {
		slog.Error("approval apply failed", "event", "approval.apply_failed", "kind", safeWord(row.Kind))
		return Ref{}, ErrUnavailable
	}
	if err := s.Repo.SetApprovalRefTx(tx, id, ref.Type+":"+strconv.FormatInt(ref.ID, 10)); err != nil {
		return Ref{}, ErrUnavailable
	}
	taint := "0"
	if row.Tainted {
		taint = "1"
	}
	if err := s.Audit.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: "human", ActorRef: actor.Ref, Ingress: ingressOr(actor.Ingress),
		Action: "approval.confirm", TargetRef: "approval:" + strconv.FormatInt(id, 10), Outcome: "success",
		Detail: fmt.Sprintf("kind=%s tainted=%s", safeWord(row.Kind), taint), RequestID: actor.RequestID,
	}); err != nil {
		return Ref{}, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return Ref{}, ErrUnavailable
	}
	return ref, nil
}

// Dismiss closes one pending proposal without doing anything.
func (s *Service) Dismiss(ctx context.Context, id int64, actor Actor) error {
	if !s.ready() {
		return ErrUnavailable
	}
	row, err := s.Repo.ApprovalByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		s.actorRefuse(ctx, "unknown", repository.ApprovalRequest{}, id, actor)
		return ErrUnknown
	}
	if err != nil {
		return ErrUnavailable
	}
	deny := func(reason string, err error) error {
		s.actorRefuse(ctx, reason, row, id, actor)
		return err
	}
	now := s.Now()
	switch {
	case noSession(actor):
		return deny("signed_out", ErrNoSession)
	case row.Status != "pending":
		return deny("used", ErrUsed)
	case row.ExpiresAt <= clock.FormatInstant(now):
		return deny("expired", ErrExpired)
	}
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback()
	ok, err := s.Repo.DismissApprovalTx(tx, id, row.Agent, clock.FormatInstant(now))
	if err != nil {
		return ErrUnavailable
	}
	if !ok {
		tx.Rollback()
		return deny("used", ErrUsed)
	}
	if err := s.Audit.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: "human", ActorRef: actor.Ref, Ingress: ingressOr(actor.Ingress),
		Action: "approval.dismiss", TargetRef: "approval:" + strconv.FormatInt(id, 10), Outcome: "success",
		Detail: fmt.Sprintf("kind=%s", safeWord(row.Kind)), RequestID: actor.RequestID,
	}); err != nil {
		return ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return ErrUnavailable
	}
	return nil
}

// Origin returns a row's origin for the redirect, or "" when unknown.
func (s *Service) Origin(ctx context.Context, id int64) string {
	if s == nil || s.Repo == nil {
		return ""
	}
	row, err := s.Repo.ApprovalByID(ctx, id)
	if err != nil {
		return ""
	}
	return row.Origin
}

// restarted reports a held send that was confirmed before this process started
// and never attempted.
func (s *Service) restarted(row repository.ApprovalRequest) bool {
	return !s.ProcessStart.IsZero() && row.Status == "applying" && row.AttemptAt == "" &&
		row.DecidedAt != "" && row.DecidedAt < clock.FormatInstant(s.ProcessStart)
}

// confirmDeferred is Confirm for a Deferred kind: one transaction claims the row
// into 'applying' with its hold and writes the approval.confirm row. Nothing is
// sent here; the worker does that once send_after has passed (GYST-322).
func (s *Service) confirmDeferred(ctx context.Context, row repository.ApprovalRequest, hold time.Duration, actor Actor, now time.Time, deny func(string, error) (Ref, error)) (Ref, error) {
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return Ref{}, ErrUnavailable
	}
	defer tx.Rollback()
	start := ""
	if !s.ProcessStart.IsZero() {
		start = clock.FormatInstant(s.ProcessStart)
	}
	if err := s.Repo.ClaimApprovalForSendTx(tx, row.ID, row.PayloadHash, row.Agent, clock.FormatInstant(now), clock.FormatInstant(now.Add(hold)), start); err != nil {
		tx.Rollback()
		if errors.Is(err, repository.ErrApprovalNotClaimed) {
			return deny("used", ErrUsed)
		}
		return Ref{}, ErrUnavailable
	}
	taint := "0"
	if row.Tainted {
		taint = "1"
	}
	if err := s.Audit.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: "human", ActorRef: actor.Ref, Ingress: ingressOr(actor.Ingress),
		Action: "approval.confirm", TargetRef: "approval:" + strconv.FormatInt(row.ID, 10), Outcome: "success",
		Detail: fmt.Sprintf("kind=%s tainted=%s hold=%d", safeWord(row.Kind), taint, int(hold/time.Second)), RequestID: actor.RequestID,
	}); err != nil {
		return Ref{}, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return Ref{}, ErrUnavailable
	}
	return Ref{Type: "hold", ID: row.ID}, nil
}

// Cancel closes a held send before its hold ends: applying -> dismissed. After
// send_after, or once an attempt is stamped, it is refused as used, so Cancel
// and the worker never both win (the same guarded row decides).
func (s *Service) Cancel(ctx context.Context, id int64, actor Actor) error {
	if !s.ready() {
		return ErrUnavailable
	}
	row, err := s.Repo.ApprovalByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		s.actorRefuse(ctx, "unknown", repository.ApprovalRequest{}, id, actor)
		return ErrUnknown
	}
	if err != nil {
		return ErrUnavailable
	}
	deny := func(reason string, err error) error {
		s.actorRefuse(ctx, reason, row, id, actor)
		return err
	}
	if noSession(actor) {
		return deny("signed_out", ErrNoSession)
	}
	if _, ok := s.action(row.Kind).(Deferred); !ok || row.Status != "applying" {
		return deny("used", ErrUsed)
	}
	now := s.Now()
	tx, err := s.Repo.BeginTx(ctx)
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback()
	ok, err := s.Repo.CancelApprovalSendTx(tx, id, row.Agent, clock.FormatInstant(now))
	if err != nil {
		return ErrUnavailable
	}
	if !ok {
		tx.Rollback()
		return deny("used", ErrUsed)
	}
	if err := s.Audit.RecordAuditTx(ctx, tx, repository.AuditEvent{
		ActorType: "human", ActorRef: actor.Ref, Ingress: ingressOr(actor.Ingress),
		Action: "approval.dismiss", TargetRef: "approval:" + strconv.FormatInt(id, 10), Outcome: "success",
		Detail: fmt.Sprintf("kind=%s phase=hold", safeWord(row.Kind)), RequestID: actor.RequestID,
	}); err != nil {
		return ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return ErrUnavailable
	}
	return nil
}
