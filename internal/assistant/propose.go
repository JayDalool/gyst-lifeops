package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/secretary"
)

// proposer adapts approvals.Service to secretary.Proposer for chat turns
// (GYST-269). The question id comes from the running turn in ctx, never from the
// model; the origin is fixed to "chat".
type proposer struct{ a *approvals.Service }

// Proposer returns the secretary.Proposer for a Catalogue built for a chat turn,
// or nil when proposals are not wired (the propose tools are then not offered).
func (s *Service) Proposer() secretary.Proposer {
	if s == nil || s.Approvals == nil {
		return nil
	}
	return proposer{a: s.Approvals}
}

func (p proposer) Propose(ctx context.Context, kind string, payload []byte, tainted bool) (int64, error) {
	t, _ := ctx.Value(turnKey{}).(*turn)
	if t == nil {
		if kind == mailKind {
			p.a.RefuseProposal(ctx, kind, "secretary", "no_turn")
		}
		return 0, secretary.ErrProposalRefused
	}
	if kind == mailKind && !recipientsInQuestion(payload, t.question) {
		// M14: an address Jay did not type himself in this question is refused with
		// one approval.refuse row and no approval row.
		p.a.RefuseProposal(ctx, kind, "secretary", "recipient_not_asked")
		return 0, secretary.ErrProposalRefused
	}
	id, err := p.a.Propose(ctx, approvals.ProposeInput{
		Agent: "secretary", Kind: kind, Origin: "chat", QuestionID: t.id, Payload: payload, Tainted: tainted,
	})
	switch {
	case err == nil:
		return id, nil
	case errors.Is(err, approvals.ErrWithheld):
		return 0, secretary.ErrWithheld
	case errors.Is(err, approvals.ErrInvalid):
		return 0, secretary.ErrInvalidProposal
	}
	return 0, secretary.ErrProposalRefused
}

func (p proposer) Refuse(ctx context.Context, kind, reason string) {
	p.a.RefuseProposal(ctx, kind, "secretary", reason)
}

// RefusedToolInput is the provider's hook for a tool input the content check
// refused (S16). For a propose tool it writes the one approval.refuse row; no
// approval row exists and nothing is created. Any other tool is ignored.
func (s *Service) RefusedToolInput(ctx context.Context, tool string) {
	if s == nil || s.Approvals == nil {
		return
	}
	switch tool {
	case "propose_task":
		s.Approvals.RefuseProposal(ctx, "task.create", "secretary", "guard")
	case "propose_project":
		s.Approvals.RefuseProposal(ctx, "project.create", "secretary", "guard")
	case "propose_mail":
		s.Approvals.RefuseProposal(ctx, mailKind, "secretary", "guard")
	}
}

const mailKind = "zoho.mail.send"

var questionAddr = regexp.MustCompile(`[a-z0-9._%+'-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)+`)

// recipientsInQuestion is true only when every to, cc and bcc address appears
// in the question text of this turn. Anything that does not parse as the three
// lists is refused too; the approvals Action validates the rest.
func recipientsInQuestion(payload []byte, question string) bool {
	var p struct {
		To  []string `json:"to"`
		Cc  []string `json:"cc"`
		Bcc []string `json:"bcc"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return false
	}
	typed := map[string]bool{}
	for _, a := range questionAddr.FindAllString(strings.ToLower(question), -1) {
		typed[a] = true
	}
	n := 0
	for _, list := range [][]string{p.To, p.Cc, p.Bcc} {
		for _, a := range list {
			n++
			if !typed[strings.ToLower(strings.TrimSpace(a))] {
				return false
			}
		}
	}
	return n > 0
}
