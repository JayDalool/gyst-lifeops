package repository

import (
	"context"
	"database/sql"
)

// execer is satisfied by *sql.DB and *sql.Tx so multi-write helpers can run
// inside the caller's transaction: the project use cases (GYST-VN-038,
// GYST-085) and the roadmap write plus orphan adoption (GYST-076). One shared
// interface, because two files each declaring their own stopped the merged
// branch from building.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// immediateStatements lets statement helpers reuse the connection and
// cancellation context of an immediate transaction.
type immediateStatements struct {
	ctx  context.Context
	conn *sql.Conn
}

func (s immediateStatements) Exec(query string, args ...any) (sql.Result, error) {
	return s.conn.ExecContext(s.ctx, query, args...)
}

func (s immediateStatements) QueryRow(query string, args ...any) *sql.Row {
	return s.conn.QueryRowContext(s.ctx, query, args...)
}
