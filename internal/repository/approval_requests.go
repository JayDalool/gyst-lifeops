package repository

import (
	"context"
	"database/sql"
	"errors"
)

// Storage for Secretary proposals (GYST-269). The rules live in
// internal/approvals; this file only reads and writes rows. Nothing here
// deletes a row: Clear removes them through the foreign key on the question.

// ApprovalRequest is one row of approval_requests.
type ApprovalRequest struct {
	ID          int64
	Agent       string
	Kind        string
	Origin      string
	QuestionID  int64 // 0 when the question is gone
	Payload     string
	PayloadHash string
	IdemKey     string
	Tainted     bool
	Status      string
	TargetRef   string
	CreatedAt   string
	ExpiresAt   string
	DecidedAt   string
}

const approvalCols = `id, agent, kind, origin, COALESCE(question_id, 0), payload, payload_hash, idem_key,
	tainted, status, COALESCE(target_ref, ''), created_at, expires_at, COALESCE(decided_at, '')`

func scanApproval(sc scanner) (ApprovalRequest, error) {
	var a ApprovalRequest
	var tainted int
	err := sc.Scan(&a.ID, &a.Agent, &a.Kind, &a.Origin, &a.QuestionID, &a.Payload, &a.PayloadHash, &a.IdemKey,
		&tainted, &a.Status, &a.TargetRef, &a.CreatedAt, &a.ExpiresAt, &a.DecidedAt)
	a.Tainted = tainted == 1
	return a, err
}

// BeginTx opens a transaction for a caller that must write several rows as one
// (the Confirm step).
func (r *Repository) BeginTx(ctx context.Context) (*sql.Tx, error) {
	return r.db.BeginTx(ctx, nil)
}

// AddApprovalTx inserts a pending row and returns its id. createdAt and
// expiresAt are canonical instants written by the caller.
func (r *Repository) AddApprovalTx(tx *sql.Tx, a ApprovalRequest) (int64, error) {
	var question any
	if a.QuestionID != 0 {
		question = a.QuestionID
	}
	tainted := 0
	if a.Tainted {
		tainted = 1
	}
	res, err := tx.Exec(`INSERT INTO approval_requests
		(agent, kind, origin, question_id, payload, payload_hash, idem_key, tainted, status, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		a.Agent, a.Kind, a.Origin, question, a.Payload, a.PayloadHash, a.IdemKey, tainted, a.CreatedAt, a.ExpiresAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ApprovalByID reads one row; sql.ErrNoRows when there is none.
func (r *Repository) ApprovalByID(ctx context.Context, id int64) (ApprovalRequest, error) {
	return scanApproval(r.db.QueryRowContext(ctx, `SELECT `+approvalCols+` FROM approval_requests WHERE id = ?`, id))
}

// ApprovalByIDTx reads one row through the caller's transaction.
func (r *Repository) ApprovalByIDTx(tx *sql.Tx, id int64) (ApprovalRequest, error) {
	return scanApproval(tx.QueryRow(`SELECT `+approvalCols+` FROM approval_requests WHERE id = ?`, id))
}

// ApprovalsForQuestions lists the rows of the given questions, oldest first.
func (r *Repository) ApprovalsForQuestions(ctx context.Context, questionIDs []int64) ([]ApprovalRequest, error) {
	if len(questionIDs) == 0 {
		return nil, nil
	}
	query := `SELECT ` + approvalCols + ` FROM approval_requests WHERE question_id IN (?` +
		repeatString(",?", len(questionIDs)-1) + `) ORDER BY id`
	args := make([]any, len(questionIDs))
	for i, id := range questionIDs {
		args[i] = id
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ApprovalRequest
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func repeatString(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
}

// CountPendingApprovals counts rows that are pending and not yet expired at now
// (a canonical instant), for the cap on open proposals.
func (r *Repository) CountPendingApprovals(ctx context.Context, now string) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approval_requests WHERE status = 'pending' AND expires_at > ?`, now).Scan(&n)
	return n, err
}

// CountApprovalsForQuestion counts every row a question proposed, for the cap
// per turn.
func (r *Repository) CountApprovalsForQuestion(ctx context.Context, questionID int64) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approval_requests WHERE question_id = ?`, questionID).Scan(&n)
	return n, err
}

// ErrApprovalNotClaimed means the row was not pending, expired, bound to another
// agent or carried another hash: nothing changed.
var ErrApprovalNotClaimed = errors.New("approval not claimed")

// ClaimApprovalTx flips pending -> applied for exactly this row, agent and
// payload hash while it has not expired, and reports whether it did. It is the
// single-use lock: two Confirms race on one UPDATE and only one wins.
func (r *Repository) ClaimApprovalTx(tx *sql.Tx, id int64, hash, agent, now string) error {
	res, err := tx.Exec(`UPDATE approval_requests SET status = 'applied', decided_at = ?
		WHERE id = ? AND status = 'pending' AND agent = ? AND expires_at > ? AND payload_hash = ?`,
		now, id, agent, now, hash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrApprovalNotClaimed
	}
	return nil
}

// SetApprovalRefTx records what a confirmed row created (for example "task:12").
func (r *Repository) SetApprovalRefTx(tx *sql.Tx, id int64, ref string) error {
	_, err := tx.Exec(`UPDATE approval_requests SET target_ref = ? WHERE id = ? AND status = 'applied'`, ref, id)
	return err
}

// DismissApprovalTx flips pending -> dismissed and reports whether it did.
func (r *Repository) DismissApprovalTx(tx *sql.Tx, id int64, agent, now string) (bool, error) {
	res, err := tx.Exec(`UPDATE approval_requests SET status = 'dismissed', decided_at = ?
		WHERE id = ? AND status = 'pending' AND agent = ? AND expires_at > ?`, now, id, agent, now)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetApprovalIdemTx sets the idempotency key once the row id is known.
func (r *Repository) SetApprovalIdemTx(tx *sql.Tx, id int64, key string) error {
	_, err := tx.Exec(`UPDATE approval_requests SET idem_key = ? WHERE id = ? AND status = 'pending'`, key, id)
	return err
}

// MarkApprovalRefused flips pending -> refused (a stored payload failed a check
// at Confirm) and reports whether it did.
func (r *Repository) MarkApprovalRefused(ctx context.Context, id int64, now string) (bool, error) {
	res, err := r.db.ExecContext(ctx, `UPDATE approval_requests SET status = 'refused', decided_at = ?
		WHERE id = ? AND status = 'pending'`, now, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}
