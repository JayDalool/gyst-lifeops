// Package approvals is the one place where something an agent proposed becomes
// real after Jay taps Confirm (GYST-269, ADR 0007, D10). It owns the proposal
// row, the card shown to Jay, the single-use Confirm and the audit trail. What a
// proposal does is an Action registered by its owner (services for tasks and
// projects today; calendar writes and Zoho sends later), so a new kind needs no
// new boundary and no migration.
//
// Boundary: this package imports only repository, clock and the standard
// library. It never imports handlers, assistant, secretary or a provider, so
// nothing here can reach a model, and no model text can reach Confirm except as
// the escaped payload shown on the card (boundary_test.go checks the imports).
//
// What approves: a Confirm call whose Actor holds a checked, signed-in session
// ref. Slack, voice and model text never do (ADR 0007, D-059). The handler
// checks the session; the Service refuses an empty one again (defence in depth).
package approvals

import (
	"context"
	"database/sql"
	"errors"
)

// StepUpLevel is how much extra proof a kind needs before Confirm. Calendar
// writes and sends set a level later (S23); every kind here needs none, and
// Confirm refuses any other level until a later ticket builds the step.
type StepUpLevel int

// StepUpNone is a Confirm tap by a signed-in session and nothing more.
const StepUpNone StepUpLevel = 0

// StepUpReauth is reserved for the later step-up ticket.
const StepUpReauth StepUpLevel = 1

// Ref names what a confirmed proposal created.
type Ref struct {
	Type string // "task", "project"
	ID   int64
	URL  string // an in-app path, never a model's text
}

// Actor is who taps Confirm or Dismiss. Ref is the audit actor ref
// ("session:" plus 8 hex); SessionRef is the same value, and an empty one or
// "session:none" means no checked session.
type Actor struct {
	Ref        string
	SessionRef string
	Ingress    string
	RequestID  string
}

// Proposal is what Apply receives: the stored canonical payload, never a
// request field.
type Proposal struct {
	ID      int64
	Agent   string
	Kind    string
	Payload []byte
	Tainted bool
	Actor   Actor
}

// CardLine is one label and value on a card.
type CardLine struct{ Label, Value string }

// CardLines is a proposal described for the card, from the canonical payload.
type CardLines struct {
	Heading string
	Lines   []CardLine
}

// Action is one kind of thing an agent may propose.
type Action interface {
	Kind() string
	// Agent is the only agent that may own a proposal of this kind.
	Agent() string
	// AllowedWhenTainted says whether a proposal made after reading text from
	// other people (calendar titles, mail) may be stored at all (S11). Additions
	// are allowed and labelled; anything riskier says false.
	AllowedWhenTainted() bool
	StepUp() StepUpLevel
	// Validate checks the raw input strictly and returns the canonical payload
	// that is stored, hashed and shown.
	Validate(raw []byte) (canonical []byte, err error)
	Card(canonical []byte) CardLines
	// Apply does the work on the Confirm transaction. It must not commit, must
	// use only tx for writes, and writes its own audit rows through tx.
	Apply(ctx context.Context, tx *sql.Tx, p Proposal) (Ref, error)
}

// Linker is an optional Action interface: where a created item lives in GYST.
type Linker interface{ RefURL(id int64) string }

// Errors. Their text is fixed and safe to show; none repeats input.
var (
	ErrExpired       = errors.New("This suggestion has expired. Ask again.")
	ErrUsed          = errors.New("This suggestion was already used.")
	ErrChanged       = errors.New("This suggestion changed, so nothing was done. Ask again.")
	ErrOff           = errors.New("The Secretary is off, so nothing was done.")
	ErrWithheld      = errors.New("That item contains a key or licence number, so I didn't use it. Open it in GYST.")
	ErrForbiddenKind = errors.New("That kind of suggestion is not allowed.")
	ErrCap           = errors.New("Too many suggestions are waiting. Confirm or dismiss some first.")
	ErrTainted       = errors.New("That kind of suggestion is not allowed after reading outside text.")
	ErrNoSession     = errors.New("Sign in again to confirm.")
	ErrStepUp        = errors.New("This suggestion needs an extra check that is not available yet.")
	ErrUnknown       = errors.New("That suggestion was not found.")
	ErrInvalid       = errors.New("That suggestion was not valid, so nothing was saved.")
	ErrUnavailable   = errors.New("Suggestions are unavailable right now.")
)
