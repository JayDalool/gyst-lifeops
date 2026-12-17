package assistant

import (
	"strings"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/secretary"
)

// ViewTurn is one line of the page.
type ViewTurn struct {
	Role    string // "user" or "assistant"
	Text    string
	Notice  bool   // a fixed sentence of the server, not the model's words
	Looked  string // "Looked at: Tasks, Prayer times", replies only
	LeftOut bool   // the reply left some items out
	Last    bool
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
	var out []ViewTurn
	for _, r := range rows {
		v := ViewTurn{Role: r.Role, Text: r.Text, Notice: r.Kind == "notice"}
		if secretary.Guard(r.Text) {
			v.Text, v.Notice = HiddenText, true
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
