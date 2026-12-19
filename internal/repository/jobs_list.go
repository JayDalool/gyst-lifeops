package repository

import (
	"context"
	"time"

	"lifeops-tracker/internal/clock"
)

// Read-only lists for the admin page (GYST-200 J5). A row carries code words,
// counts and instants only: no id, no subject, no dedupe key, no effect key.

// SlotKind is the six-hour reconciliation job's kind (J2 registers it).
const SlotKind = "recon.six_hour"

// JobRow is one line of the page.
type JobRow struct {
	Kind, Lane, State, Code, Origin string
	Missed, Attempts, Failures      int
	UnknownEffects, AbsentEffects   int
	DueAt, FinishedAt               time.Time
}

const jobRowColumns = `kind, lane, state, coalesce(code, ''), origin, missed, attempts, failures,
 (SELECT count(*) FROM job_effects e WHERE e.job_id = jobs.id AND e.state = 'unknown'),
 (SELECT count(*) FROM job_effects e WHERE e.job_id = jobs.id AND e.state = 'not_sent' AND e.code = 'absent'),
 due_at, coalesce(finished_at, '')`

func (r *Repository) listJobRows(ctx context.Context, where, order string, limit int) ([]JobRow, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+jobRowColumns+` FROM jobs WHERE `+where+` ORDER BY `+order+` LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobRow
	for rows.Next() {
		var j JobRow
		var due, fin string
		if err := rows.Scan(&j.Kind, &j.Lane, &j.State, &j.Code, &j.Origin, &j.Missed, &j.Attempts, &j.Failures, &j.UnknownEffects, &j.AbsentEffects, &due, &fin); err != nil {
			return nil, err
		}
		if j.DueAt, err = clock.ParseInstant(due); err != nil {
			return nil, err
		}
		if j.FinishedAt, err = parseOptional(fin); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListNeedsLook: unknown, held and failed jobs, newest first. A failed job
// whose effect the provider said was absent stays here (c4).
func (r *Repository) ListNeedsLook(ctx context.Context, limit int) ([]JobRow, error) {
	return r.listJobRows(ctx, `state IN ('unknown', 'held', 'failed')`, `coalesce(finished_at, due_at) DESC, id DESC`, limit)
}

// ListWaiting: ready and running jobs, next to run first.
func (r *Repository) ListWaiting(ctx context.Context, limit int) ([]JobRow, error) {
	return r.listJobRows(ctx, `state IN ('ready', 'running')`, `next_at, id`, limit)
}

// ListSlotRuns: the six-hour job's runs, newest slot first.
func (r *Repository) ListSlotRuns(ctx context.Context, limit int) ([]JobRow, error) {
	return r.listJobRows(ctx, `kind = '`+SlotKind+`'`, `due_at DESC, id DESC`, limit)
}

// ListRecent: finished well (done) or expired, newest first.
func (r *Repository) ListRecent(ctx context.Context, limit int) ([]JobRow, error) {
	return r.listJobRows(ctx, `state IN ('done', 'expired') AND kind <> '`+SlotKind+`'`, `finished_at DESC, id DESC`, limit)
}
