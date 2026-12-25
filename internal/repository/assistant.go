package repository

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"lifeops-tracker/internal/clock"
)

// Secretary chat memory and switch (GYST-256, Issue #349).

// AssistantTurn is one stored question or reply.
type AssistantTurn struct {
	ID         int64
	Role       string // "user" or "assistant"
	Text       string
	QuestionID int64 // replies only
	Kind       string
	LookedAt   []string
	LeftOut    int
	CreatedAt  string
	// Tainted: the reply's turn read outside text. A missing flag reads as true.
	Tainted bool
}

// ErrQuestionGone means the question a reply answers no longer exists (Clear or
// the prune ran): the reply is not saved.
var ErrQuestionGone = errors.New("the question is gone")

// GYST-337: COALESCE(tainted, 1) fails a row with no flag (written before the
// column existed) closed to tainted, in SQL, before Go sees it.
const assistantCols = `id, role, text, COALESCE(question_id, 0), kind, looked_at, left_out, created_at, COALESCE(tainted, 1)`

func scanAssistant(sc scanner) (AssistantTurn, error) {
	var t AssistantTurn
	var looked string
	var tainted int
	if err := sc.Scan(&t.ID, &t.Role, &t.Text, &t.QuestionID, &t.Kind, &looked, &t.LeftOut, &t.CreatedAt, &tainted); err != nil {
		return t, err
	}
	t.Tainted = tainted != 0
	if looked != "" {
		t.LookedAt = strings.Split(looked, ",")
	}
	return t, nil
}

// ListAssistantTurns returns the latest n rows, oldest first.
func (r *Repository) ListAssistantTurns(n int) ([]AssistantTurn, error) {
	rows, err := r.db.Query(`SELECT `+assistantCols+` FROM (
		SELECT * FROM assistant_turns ORDER BY id DESC LIMIT ?) ORDER BY id`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AssistantTurn{}
	for rows.Next() {
		t, err := scanAssistant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AddAssistantQuestion stores a typed question and returns its id.
func (r *Repository) AddAssistantQuestion(text string, at time.Time) (int64, error) {
	res, err := r.db.Exec(`INSERT INTO assistant_turns (role, text, kind, created_at) VALUES ('user', ?, 'answer', ?)`,
		text, clock.FormatInstant(at))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// AssistantQuestionExists reports whether the question row is still stored.
func (r *Repository) AssistantQuestionExists(id int64) (bool, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM assistant_turns WHERE id = ? AND role = 'user'`, id).Scan(&n)
	return n > 0, err
}

// AddAssistantReply stores a reply only if its question row still exists, in
// one statement: after Clear nothing can be written for an old question.
func (r *Repository) AddAssistantReply(questionID int64, text, kind string, looked []string, leftOut int, tainted bool, at time.Time) error {
	flag := 0
	if tainted {
		flag = 1
	}
	res, err := r.db.Exec(`INSERT INTO assistant_turns (role, text, question_id, kind, looked_at, left_out, tainted, created_at)
		SELECT 'assistant', ?, id, ?, ?, ?, ?, ? FROM assistant_turns WHERE id = ? AND role = 'user'`,
		text, kind, strings.Join(looked, ","), leftOut, flag, clock.FormatInstant(at), questionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrQuestionGone
	}
	return nil
}

// DeleteUnansweredAssistantQuestion removes a question that got no reply, after
// a refusal or an error, so a retry starts clean and the page shows no stray row.
func (r *Repository) DeleteUnansweredAssistantQuestion(id int64) error {
	_, err := r.db.Exec(`DELETE FROM assistant_turns WHERE id = ? AND role = 'user'
		AND NOT EXISTS (SELECT 1 FROM assistant_turns WHERE question_id = ?)`, id, id)
	return err
}

// ClearAssistantTurns deletes every stored turn. Ids are never reused.
func (r *Repository) ClearAssistantTurns() error {
	_, err := r.db.Exec(`DELETE FROM assistant_turns`)
	return err
}

// PruneAssistantTurns deletes questions (and their replies) created before cutoff.
func (r *Repository) PruneAssistantTurns(cutoff time.Time) (int64, error) {
	res, err := r.db.Exec(`DELETE FROM assistant_turns WHERE role = 'user' AND created_at < ?`, clock.FormatInstant(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneMailAssistantTurns deletes questions whose reply looked at list_mail and
// that were created before cutoff (GYST-323: mail-built replies are kept 48
// hours, Jay's Q485 answer). looked_at is a comma list, so the match is on the
// whole name between commas.
func (r *Repository) PruneMailAssistantTurns(cutoff time.Time) (int64, error) {
	res, err := r.db.Exec(`DELETE FROM assistant_turns WHERE role = 'user' AND created_at < ?
		AND id IN (SELECT question_id FROM assistant_turns WHERE role = 'assistant' AND (',' || looked_at || ',') LIKE '%,list_mail,%')`, clock.FormatInstant(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SecretaryEnabled reads the switch. A missing row is off.
func (r *Repository) SecretaryEnabled() (bool, error) {
	var on int
	err := r.db.QueryRow(`SELECT enabled FROM secretary_switch WHERE id = 1`).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return on == 1, err
}

// SetSecretaryEnabled writes the switch.
func (r *Repository) SetSecretaryEnabled(on bool, at time.Time) error {
	v := 0
	if on {
		v = 1
	}
	_, err := r.db.Exec(`INSERT INTO secretary_switch (id, enabled, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`, v, clock.FormatInstant(at))
	return err
}
