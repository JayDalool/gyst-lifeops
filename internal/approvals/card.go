package approvals

import (
	"context"
	"strconv"
	"strings"

	"lifeops-tracker/internal/clock"
)

// TaintedLabel is the fixed sentence on a card whose proposal was made after the
// turn read text written by other people (S11). It is never model text.
const TaintedLabel = "Suggested after reading calendar or mail text. Check it before you confirm."

// Card states the page shows.
const (
	StatePending   = "pending"
	StateExpired   = "expired"
	StateApplied   = "applied"
	StateDismissed = "dismissed"
	StateRefused   = "refused"
	StateOther     = "other"
	// Deferred sends (GYST-322).
	StateHolding  = "holding"  // confirmed, waiting out the hold; Cancel works
	StateSending  = "sending"  // hold over, the worker has not stamped it yet
	StateUnknown  = "unknown"  // attempted, outcome not known: check Sent
	StateFailed   = "failed"   // refused before or by the provider; nothing sent
	StateAskAgain = "askagain" // confirmed before a restart; confirm again
)

// Card is the view-model of one proposal for the chat page. Every field comes
// from a stored row or a fixed sentence; the only free text is the canonical
// payload's lines, which the template escapes.
type Card struct {
	ID         int64
	QuestionID int64
	Kind       string
	Heading    string
	Lines      []CardLine
	Tainted    bool
	Label      string // TaintedLabel when Tainted
	State      string
	Hash       string
	ConfirmURL string
	DismissURL string
	// NeedsPassword is true for a kind that needs the GYST password at Confirm;
	// CancelURL and HoldSeconds belong to a held send (GYST-322).
	NeedsPassword bool
	CancelURL     string
	HoldSeconds   int
	// AppliedURL and AppliedText link to the created item once confirmed.
	AppliedURL  string
	AppliedText string
}

// Cards returns the cards of the given questions. It only reads: expiry is
// worked out here from expires_at and never written.
func (s *Service) Cards(ctx context.Context, questionIDs []int64) ([]Card, error) {
	if !s.ready() || len(questionIDs) == 0 {
		return nil, nil
	}
	rows, err := s.Repo.ApprovalsForQuestions(ctx, questionIDs)
	if err != nil {
		return nil, err
	}
	now := clock.FormatInstant(s.Now())
	out := make([]Card, 0, len(rows))
	for _, r := range rows {
		act := s.action(r.Kind)
		if act == nil {
			continue
		}
		lines := act.Card([]byte(r.Payload))
		c := Card{ID: r.ID, QuestionID: r.QuestionID, Kind: r.Kind, Heading: lines.Heading, Lines: lines.Lines, Tainted: r.Tainted, Hash: r.PayloadHash,
			NeedsPassword: act.StepUp() == StepUpReauth}
		if r.Tainted {
			c.Label = TaintedLabel
		}
		switch r.Status {
		case "pending":
			c.State = StatePending
			if r.ExpiresAt <= now {
				c.State = StateExpired
			}
		case "applied":
			c.State = StateApplied
		case "dismissed":
			c.State = StateDismissed
		case "refused":
			c.State = StateRefused
		case "failed":
			c.State = StateFailed
		case "applying":
			c.State = StateSending
			switch {
			case r.AttemptAt != "":
				c.State = StateUnknown
			case s.restarted(r):
				c.State = StateAskAgain
				if r.ExpiresAt <= now {
					c.State = StateExpired
				} else {
					c.ConfirmURL = "/approvals/" + strconv.FormatInt(r.ID, 10) + "/confirm"
				}
			case r.SendAfter > now:
				c.State = StateHolding
				c.CancelURL = "/approvals/" + strconv.FormatInt(r.ID, 10) + "/cancel"
				if t, err := clock.ParseInstant(r.SendAfter); err == nil {
					c.HoldSeconds = int(t.Sub(s.Now()).Seconds()) + 1
				}
			}
		default:
			c.State = StateOther
		}
		if c.State == StatePending {
			c.ConfirmURL = "/approvals/" + strconv.FormatInt(r.ID, 10) + "/confirm"
			c.DismissURL = "/approvals/" + strconv.FormatInt(r.ID, 10) + "/dismiss"
		}
		if c.State == StateApplied {
			if typ, idText, ok := strings.Cut(r.TargetRef, ":"); ok {
				if id, err := strconv.ParseInt(idText, 10, 64); err == nil {
					if l, ok := act.(Linker); ok {
						c.AppliedURL = l.RefURL(id)
						c.AppliedText = "Open " + typ
					}
				}
			}
		}
		out = append(out, c)
	}
	return out, nil
}
