package assistant

import (
	"context"
	"strings"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/secretary"
)

// ViewTurn is one line of the page.
type ViewTurn struct {
	Role   string // "user" or "assistant"
	Text   string
	Notice bool   // a fixed sentence of the server, not the model's words
	Looked string // "Looked at: Tasks, Prayer times", replies only
	// Detail is display-only: for a withheld notice, which tool or request part
	// and which guard kind held it (GYST-313). Built from stored names; never part
	// of the notice text, the history sent to the AI, or a log.
	Detail  string
	LeftOut bool // the reply left some items out
	Last    bool
	// Cards are the proposals this reply made, from stored rows only (GYST-269).
	Cards      []approvals.Card
	QuestionID int64
}

// ShownTurns is how many stored rows the page shows.
const ShownTurns = 40

// View lists the latest stored turns for the page. It reads only: the page is a
// GET and never starts a sync. Every stored text passes the guard again, so a row
// written some other way that holds a key is replaced by a fixed line, and a
// question with no reply (a crash or a stop) is followed by one saying so.
func (s *Service) View() ([]ViewTurn, error) {
	rows, err := s.Store.ListAssistantTurns(ShownTurns)
	if err != nil {
		return nil, err
	}
	answered := map[int64]bool{}
	for _, r := range rows {
		if r.Role == "assistant" {
			answered[r.QuestionID] = true
		}
	}
	// Cards are read, never written: expiry is worked out on read.
	cardsByQuestion := map[int64][]approvals.Card{}
	if s.Approvals != nil {
		var qids []int64
		for _, r := range rows {
			if r.Role == "user" {
				qids = append(qids, r.ID)
			}
		}
		cards, err := s.Approvals.Cards(context.Background(), qids)
		if err != nil {
			return nil, err
		}
		for _, c := range cards {
			cardsByQuestion[c.QuestionID] = append(cardsByQuestion[c.QuestionID], c)
		}
	}
	var out []ViewTurn
	for _, r := range rows {
		v := ViewTurn{Role: r.Role, Text: r.Text, Notice: r.Kind == "notice", QuestionID: r.QuestionID}
		if r.Role == "assistant" {
			v.Cards = cardsByQuestion[r.QuestionID]
		}
		if secretary.Guard(r.Text) {
			v.Text, v.Notice = HiddenText, true
		}
		if r.Role == "assistant" && v.Notice && r.Text == secretary.ErrWithheld.Error() {
			v.Detail = withheldDetail(r)
		}
		if r.Role == "assistant" && !v.Notice {
			v.Looked = lookedLine(r)
			v.LeftOut = r.LeftOut > 0
		}
		out = append(out, v)
		if r.Role == "user" && !answered[r.ID] && !s.inFlight(r.ID) {
			out = append(out, ViewTurn{Role: "assistant", Text: NoAnswerText, Notice: true})
		}
	}
	if n := len(out); n > 0 {
		out[n-1].Last = true
	}
	return out, nil
}

func withheldDetail(r repository.AssistantTurn) string {
	var by, kind string
	for _, m := range r.LookedAt {
		switch {
		case strings.HasPrefix(m, markBy):
			by = strings.TrimPrefix(m, markBy)
		case strings.HasPrefix(m, markKind):
			kind = strings.TrimPrefix(m, markKind)
		}
	}
	if !markOK(by) || !markOK(kind) {
		return ""
	}
	return "Withheld by " + by + ": " + kind + "."
}

func lookedLine(r repository.AssistantTurn) string {
	var names []string
	for _, n := range r.LookedAt {
		if label, ok := Labels[n]; ok {
			names = append(names, label)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "Looked at: " + strings.Join(names, ", ")
}
