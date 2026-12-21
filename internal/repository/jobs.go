package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"lifeops-tracker/internal/clock"
)

// Job engine storage (GYST-200 J1). Every instant is written by the caller
// (clock.FormatInstant); nothing here reads the SQL clock. Rows hold code
// words, ids, hashes, counters and instants only, never a title, text, name,
// address or provider error text.

// Job states and lanes, as the migration's CHECKs spell them.
const (
	JobReady   = "ready"
	JobRunning = "running"
	JobDone    = "done"
	JobFailed  = "failed"
	JobUnknown = "unknown"
	JobHeld    = "held"
	JobExpired = "expired"

	LaneCritical = "critical"
	LaneNormal   = "normal"
	LaneAI       = "ai"

	ClassInternal = "internal"
	ClassRead     = "read"
	ClassEffect   = "effect"

	EffectPlanned = "planned"
	EffectSending = "sending"
	EffectSent    = "sent"
	EffectNotSent = "not_sent"
	EffectUnknown = "unknown"
)

// MaxLostLeases ends a job that keeps losing its owner (C6); from
// LostSlowFrom on a reclaim waits LostSlowGap after the lease ended.
const (
	MaxLostLeases = 50
	LostSlowFrom  = 20
	LostSlowGap   = 10 * time.Minute
	// MaxFailures: six reported errors or panics end the job (c7).
	MaxFailures = 6
)

// retryBackoff is the wait after the first, second, ... reported failure.
var retryBackoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

// JobBackoff is the wait before the next try after failure number n (1-based).
func JobBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > len(retryBackoff) {
		n = len(retryBackoff)
	}
	return retryBackoff[n-1]
}

var (
	// ErrJobLost: the claim is not the job's current claim any more (the lease
	// ended and another owner took it, or recovery ended it). The caller must
	// stop and touch nothing else (C7).
	ErrJobLost = errors.New("job claim lost")
	// ErrNoPlannedEffect: the job has no planned effect left to send.
	ErrNoPlannedEffect = errors.New("no planned effect")
	// ErrEffectOpen: the job still has an effect that is planned or sending.
	ErrEffectOpen = errors.New("job has an open effect")
)

// SetJobsHook installs the crash-test hook. Only *_test.go files may call it
// (guard test in internal/services).
func (r *Repository) SetJobsHook(f func(point string)) { r.jobsHook = f }

func (r *Repository) hook(point string) {
	if h := r.jobsHook; h != nil {
		h(point)
	}
}

// EffectSpec is one planned external call of an effect job.
type EffectSpec struct {
	Key       string // effect_key, unique per intended call
	Adapter   string
	ClientKey string // 32 hex; the same for every attempt of the same key
}

// JobSpec is one job to enqueue. A duplicate DedupeKey is not an error: the
// existing job is returned (the same slot or event is never made twice).
type JobSpec struct {
	Kind, Lane, Class, DedupeKey, Origin string
	SubjectID                            int64
	Due, Now                             time.Time
	Expires                              time.Time // required for an effect job
	Missed                               int
	Effects                              []EffectSpec
}

// Job is a row of jobs.
type Job struct {
	ID                                   int64
	Kind, Lane, Class, DedupeKey, Origin string
	SubjectID                            int64
	State                                string
	Attempts, Failures, Missed           int
	DueAt, NextAt                        time.Time
	ExpiresAt                            time.Time
	ClaimToken                           string
	LeaseUntil                           time.Time
	Code                                 string
	CreatedAt                            time.Time
	FinishedAt                           time.Time
}

// Effect is a row of job_effects.
type Effect struct {
	ID, JobID, Seq       int64
	Key, Adapter, Client string
	Attempt, Checks      int
	State, Code          string
	SendingAt            time.Time
}

const jobColumns = `id, kind, lane, class, dedupe_key, coalesce(subject_id, 0), origin, state, attempts, failures, missed,
 due_at, next_at, coalesce(expires_at, ''), coalesce(claim_token, ''), coalesce(lease_until, ''), coalesce(code, ''), created_at, coalesce(finished_at, '')`

func parseOptional(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return clock.ParseInstant(s)
}

func scanJob(row scanner) (*Job, error) {
	var j Job
	var due, next, exp, lease, created, fin string
	if err := row.Scan(&j.ID, &j.Kind, &j.Lane, &j.Class, &j.DedupeKey, &j.SubjectID, &j.Origin, &j.State, &j.Attempts, &j.Failures, &j.Missed,
		&due, &next, &exp, &j.ClaimToken, &lease, &j.Code, &created, &fin); err != nil {
		return nil, err
	}
	var err error
	for _, p := range []struct {
		dst *time.Time
		src string
	}{{&j.DueAt, due}, {&j.NextAt, next}, {&j.ExpiresAt, exp}, {&j.LeaseUntil, lease}, {&j.CreatedAt, created}, {&j.FinishedAt, fin}} {
		if *p.dst, err = parseOptional(p.src); err != nil {
			return nil, err
		}
	}
	return &j, nil
}

// EnqueueJob makes the job (and its planned effects) in its own transaction.
func (r *Repository) EnqueueJob(ctx context.Context, spec JobSpec) (id int64, created bool, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		id, created, err = EnqueueJobTx(ctx, conn, spec)
		return err
	})
	return id, created, err
}

// EnqueueJobTx enqueues inside the caller's immediateTx connection, so a
// business change and its job commit together or not at all.
func EnqueueJobTx(ctx context.Context, conn *sql.Conn, spec JobSpec) (int64, bool, error) {
	if spec.Class == ClassEffect && spec.Expires.IsZero() {
		return 0, false, errors.New("an effect job needs an expiry")
	}
	if spec.Class != ClassEffect && len(spec.Effects) > 0 {
		return 0, false, errors.New("only an effect job has effects")
	}
	var existing int64
	err := conn.QueryRowContext(ctx, `SELECT id FROM jobs WHERE dedupe_key = ?`, spec.DedupeKey).Scan(&existing)
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	var expires any
	if !spec.Expires.IsZero() {
		expires = clock.FormatInstant(spec.Expires)
	}
	var subject any
	if spec.SubjectID > 0 {
		subject = spec.SubjectID
	}
	res, err := conn.ExecContext(ctx, `INSERT INTO jobs (kind, lane, class, dedupe_key, subject_id, origin, state, due_at, next_at, expires_at, missed, created_at)
 VALUES (?, ?, ?, ?, ?, ?, 'ready', ?, ?, ?, ?, ?)`,
		spec.Kind, spec.Lane, spec.Class, spec.DedupeKey, subject, spec.Origin,
		clock.FormatInstant(spec.Due), clock.FormatInstant(spec.Due), expires, spec.Missed, clock.FormatInstant(spec.Now))
	if err != nil {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	for _, e := range spec.Effects {
		if _, err := conn.ExecContext(ctx, `INSERT INTO job_effects (job_id, effect_key, attempt, client_key, adapter, state) VALUES (?, ?, 1, ?, ?, 'planned')`,
			id, e.Key, e.ClientKey, e.Adapter); err != nil {
			return 0, false, err
		}
	}
	return id, true, nil
}

// ClaimJob does the recovery and expiry steps for every kind (a binary that
// does not know a kind still ends its dead jobs, N8), then claims at most one
// job of this lane whose kind this binary knows. Attempts count only here.
func (r *Repository) ClaimJob(ctx context.Context, now time.Time, lane string, kinds []string, lease time.Duration, token string) (*Job, error) {
	var out *Job
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		r.hook("in_claim_tx_before")
		if err := recoverJobs(ctx, conn, now, lease); err != nil {
			return err
		}
		if len(kinds) == 0 {
			return nil
		}
		args := []any{clock.FormatInstant(now), clock.FormatInstant(now.Add(2 * lease)), clock.FormatInstant(now.Add(-LostSlowGap)), lane}
		for _, k := range kinds {
			args = append(args, k)
		}
		// A reclaim of a lost lease: a clock set back (lease beyond two
		// leases ahead) counts as lost too. From LostSlowFrom attempts the
		// reclaim waits LostSlowGap after the lease ended (C6).
		row := conn.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE lane = ?4 AND kind IN (`+marks5(len(kinds))+`)
 AND ((state = 'ready' AND next_at <= ?1)
   OR (state = 'running' AND (lease_until <= ?1 OR lease_until > ?2) AND (attempts < `+fmt.Sprint(LostSlowFrom)+` OR lease_until <= ?3 OR lease_until > ?2)))
 ORDER BY next_at, id LIMIT 1`, args...)
		j, err := scanJob(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `UPDATE jobs SET state = 'running', claim_token = ?, lease_until = ?, attempts = attempts + 1 WHERE id = ?`,
			token, clock.FormatInstant(now.Add(lease)), j.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("claim did not change one row")
		}
		j.State, j.ClaimToken, j.LeaseUntil, j.Attempts = JobRunning, token, now.Add(lease), j.Attempts+1
		r.hook("in_claim_tx")
		out = j
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.hook("after_claim_commit")
	return out, nil
}

// marks5 numbers the kind placeholders after the four fixed ones.
func marks5(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("?%d", 5+i)
	}
	return strings.Join(parts, ",")
}

// recoverJobs ends what a dead owner left, for every kind. Order matters: an
// effect in doubt makes the job unknown before expiry, failure or the lost
// lease limit can end it (N6), and its planned siblings become not_sent first.
func recoverJobs(ctx context.Context, conn *sql.Conn, now time.Time, lease time.Duration) error {
	n, far := clock.FormatInstant(now), clock.FormatInstant(now.Add(2*lease))
	stale := `state = 'running' AND (lease_until <= ?1 OR lease_until > ?2)`
	inDoubt := `EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id = jobs.id AND e.state = 'unknown')`
	over := `(expires_at IS NOT NULL AND expires_at <= ?1)`
	steps := []string{
		// A sending row of a lost owner: the call may or may not have gone out.
		`UPDATE job_effects SET state = 'unknown', code = 'crash', settled_at = ?1 WHERE state = 'sending'
 AND job_id IN (SELECT id FROM jobs WHERE ` + stale + `)`,
		`UPDATE job_effects SET state = 'not_sent', code = 'cancelled', settled_at = ?1 WHERE state = 'planned' AND ?2 <> ''
 AND job_id IN (SELECT id FROM jobs WHERE ` + stale + ` AND ` + inDoubt + `)`,
		`UPDATE jobs SET state = 'unknown', claim_token = NULL, lease_until = NULL, finished_at = ?1, code = 'crash' WHERE ` + stale + ` AND ` + inDoubt,
		// Expiry beats a retry. An effect job that expired never sends late.
		`UPDATE job_effects SET state = 'not_sent', code = 'expired', settled_at = ?1 WHERE state = 'planned' AND ?2 <> ''
 AND job_id IN (SELECT id FROM jobs WHERE ` + over + ` AND (state = 'ready' OR (` + stale + `)))`,
		`UPDATE jobs SET state = 'expired', claim_token = NULL, lease_until = NULL, finished_at = ?1 WHERE ?2 <> '' AND ` + over + ` AND (state = 'ready' OR (` + stale + `))`,
		// Too many lost leases end the job (C6).
		`UPDATE job_effects SET state = 'not_sent', code = 'cancelled', settled_at = ?1 WHERE state = 'planned' AND ?2 <> ''
 AND job_id IN (SELECT id FROM jobs WHERE attempts >= ` + fmt.Sprint(MaxLostLeases) + ` AND ` + stale + `)`,
		`UPDATE jobs SET state = 'failed', claim_token = NULL, lease_until = NULL, finished_at = ?1, code = 'lost' WHERE attempts >= ` + fmt.Sprint(MaxLostLeases) + ` AND ?2 <> '' AND ` + stale,
	}
	for _, s := range steps {
		if _, err := conn.ExecContext(ctx, s, n, far); err != nil {
			return fmt.Errorf("job recovery: %w", err)
		}
	}
	return nil
}

// RenewJob extends the lease of the claim. false: the claim is not the job's
// claim any more, and the owner must stop (C7).
func (r *Repository) RenewJob(ctx context.Context, id int64, token string, now time.Time, lease time.Duration) (bool, error) {
	ok := false
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE jobs SET lease_until = ? WHERE id = ? AND state = 'running' AND claim_token = ?`,
			clock.FormatInstant(now.Add(lease)), id, token)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n == 1
		r.hook("in_renew_tx")
		return nil
	})
	return ok, err
}

// BeginSend commits the next planned effect as 'sending' with a new number
// from the counter. The caller writes jobs.mark AFTER this commit and sends
// only after the mark (N2); a crash in between leaves 'sending', which
// recovery turns into 'unknown'.
func (r *Repository) BeginSend(ctx context.Context, jobID int64, token string, now time.Time) (*Effect, error) {
	var out *Effect
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		var e Effect
		err := conn.QueryRowContext(ctx, `SELECT id, job_id, effect_key, attempt, client_key, adapter, checks FROM job_effects
 WHERE job_id = ? AND state = 'planned' ORDER BY id LIMIT 1`, jobID).Scan(&e.ID, &e.JobID, &e.Key, &e.Attempt, &e.Client, &e.Adapter, &e.Checks)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoPlannedEffect
		}
		if err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, `UPDATE job_state SET effect_seq = effect_seq + 1 WHERE id = 1 RETURNING effect_seq`).Scan(&e.Seq); err != nil {
			return err
		}
		// The WHERE ties the step to the claim: a lost owner changes 0 rows.
		res, err := conn.ExecContext(ctx, `UPDATE job_effects SET state = 'sending', seq = ?, claim_token = ?, sending_at = ?
 WHERE id = ? AND EXISTS (SELECT 1 FROM jobs WHERE id = ? AND state = 'running' AND claim_token = ?)`,
			e.Seq, token, clock.FormatInstant(now), e.ID, jobID, token)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrJobLost
		}
		e.State, e.SendingAt = EffectSending, now
		r.hook("in_sending_tx")
		out = &e
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.hook("after_sending_commit")
	return out, nil
}

// SettleEffect records how a 'sending' effect ended. Only sending rows of this
// claim move; a row recovery already made 'unknown' stays so (never guessed).
func (r *Repository) SettleEffect(ctx context.Context, effectID int64, token, state, code string, now time.Time) (bool, error) {
	ok := false
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE job_effects SET state = ?, code = ?, settled_at = ? WHERE id = ? AND claim_token = ? AND state = 'sending'`,
			state, nullIfEmpty(code), clock.FormatInstant(now), effectID, token)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n == 1
		r.hook("in_settle_tx")
		return nil
	})
	if err == nil {
		r.hook("after_settle")
	}
	return ok, err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// NewEffectAttempt plans one more attempt of a key whose last attempt ended
// not_connected (the call never reached the provider). The same job, key,
// adapter and client_key are required by the migration's trigger.
func (r *Repository) NewEffectAttempt(ctx context.Context, jobID int64, token string, prev Effect) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		var live int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE id = ? AND state = 'running' AND claim_token = ?`, jobID, token).Scan(&live); err != nil {
			return err
		}
		if live != 1 {
			return ErrJobLost
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO job_effects (job_id, effect_key, attempt, client_key, adapter, state) VALUES (?, ?, ?, ?, ?, 'planned')`,
			jobID, prev.Key, prev.Attempt+1, prev.Client, prev.Adapter)
		return err
	})
}

// FinishEffectJob ends a running effect job by the end rule (N6): any unknown
// effect makes it unknown (its planned siblings first become not_sent), else
// done when every key's last attempt is sent, else failed. An effect that is
// still planned or sending is an error: the owner must settle it first.
func (r *Repository) FinishEffectJob(ctx context.Context, id int64, token string, now time.Time) (string, error) {
	state := ""
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		// The claim comes first: a lost owner learns it from 0 rows, not from
		// effects that are now the new owner's (C7).
		var mine int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE id = ? AND state = 'running' AND claim_token = ?`, id, token).Scan(&mine); err != nil {
			return err
		}
		if mine != 1 {
			return ErrJobLost
		}
		var unk, sent, sending, planned int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE state = 'unknown'), count(*) FILTER (WHERE state = 'sent'),
 count(*) FILTER (WHERE state = 'sending'), count(*) FILTER (WHERE state = 'planned') FROM job_effects WHERE job_id = ?`, id).Scan(&unk, &sent, &sending, &planned); err != nil {
			return err
		}
		if sending > 0 {
			return ErrEffectOpen
		}
		n := clock.FormatInstant(now)
		code := any(nil)
		switch {
		case unk > 0:
			state, code = JobUnknown, "unknown_effect"
		case planned > 0:
			return ErrEffectOpen
		default:
			var notSent int
			if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM job_effects e WHERE e.job_id = ? AND e.state <> 'sent'
 AND e.attempt = (SELECT max(attempt) FROM job_effects WHERE effect_key = e.effect_key)`, id).Scan(&notSent); err != nil {
				return err
			}
			if sent > 0 && notSent == 0 {
				state = JobDone
			} else {
				state, code = JobFailed, "not_sent"
			}
		}
		if unk > 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE job_effects SET state = 'not_sent', code = 'cancelled', settled_at = ? WHERE job_id = ? AND state = 'planned'`, n, id); err != nil {
				return err
			}
		}
		res, err := conn.ExecContext(ctx, `UPDATE jobs SET state = ?, code = ?, claim_token = NULL, lease_until = NULL, finished_at = ? WHERE id = ? AND state = 'running' AND claim_token = ?`,
			state, code, n, id, token)
		if err != nil {
			return err
		}
		if c, _ := res.RowsAffected(); c != 1 {
			return ErrJobLost
		}
		r.hook("in_finish_tx")
		return nil
	})
	if err == nil {
		r.hook("after_finish")
	}
	return state, err
}

// CompleteJob finishes a DB-only or read job as done. For a DB-only job fn
// does its writes in the same transaction as the end of the job, so the work
// happens exactly once even when the owner loses its lease (the fence is the
// claim token: a lost owner changes 0 rows and everything rolls back).
func (r *Repository) CompleteJob(ctx context.Context, id int64, token string, now time.Time, fn func(ctx context.Context, conn *sql.Conn) error) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE jobs SET state = 'done', claim_token = NULL, lease_until = NULL, finished_at = ? WHERE id = ? AND state = 'running' AND claim_token = ?`,
			clock.FormatInstant(now), id, token)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrJobLost
		}
		if fn != nil {
			if err := fn(ctx, conn); err != nil {
				return err
			}
		}
		r.hook("in_internal_tx")
		return nil
	})
}

// FailJobTry records a reported error or panic (code is a code word). The job
// goes back to ready after the backoff, or ends failed at the sixth failure
// or when a send is in doubt (never retried blind). expired wins over retry.
func (r *Repository) FailJobTry(ctx context.Context, id int64, token, code string, now time.Time) (state string, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		var failures int
		var expires string
		var inDoubt int
		err := conn.QueryRowContext(ctx, `SELECT failures, coalesce(expires_at, ''), (SELECT count(*) FROM job_effects WHERE job_id = jobs.id AND state IN ('sending', 'unknown'))
 FROM jobs WHERE id = ? AND state = 'running' AND claim_token = ?`, id, token).Scan(&failures, &expires, &inDoubt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobLost
		}
		if err != nil {
			return err
		}
		if inDoubt > 0 {
			return ErrEffectOpen
		}
		failures++
		n := clock.FormatInstant(now)
		next := now.Add(JobBackoff(failures))
		switch {
		case expires != "" && expires <= n:
			state = JobExpired
		case failures >= MaxFailures:
			state = JobFailed
		default:
			state = JobReady
		}
		if state != JobReady {
			if _, err := conn.ExecContext(ctx, `UPDATE job_effects SET state = 'not_sent', code = ?, settled_at = ? WHERE job_id = ? AND state = 'planned'`,
				map[string]string{JobExpired: "expired", JobFailed: "cancelled"}[state], n, id); err != nil {
				return err
			}
		}
		var res sql.Result
		if state == JobReady {
			res, err = conn.ExecContext(ctx, `UPDATE jobs SET state = 'ready', failures = ?, code = ?, next_at = ?, claim_token = NULL, lease_until = NULL WHERE id = ? AND claim_token = ?`,
				failures, code, clock.FormatInstant(next), id, token)
		} else {
			res, err = conn.ExecContext(ctx, `UPDATE jobs SET state = ?, failures = ?, code = ?, claim_token = NULL, lease_until = NULL, finished_at = ? WHERE id = ? AND claim_token = ?`,
				state, failures, code, n, id, token)
		}
		if err != nil {
			return err
		}
		if c, _ := res.RowsAffected(); c != 1 {
			return ErrJobLost
		}
		return nil
	})
	return state, err
}

// ReleaseJob gives a claimed job back to ready, due at next, without counting
// a failure and without touching its planned effects. GYST-286: a gate read
// that failed is not a revoke, so it must not cost the job a failure either.
// A send in doubt is not released (ErrEffectOpen): recovery owns it.
func (r *Repository) ReleaseJob(ctx context.Context, id int64, token string, next time.Time) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		var inDoubt int
		err := conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM job_effects WHERE job_id = jobs.id AND state IN ('sending', 'unknown'))
 FROM jobs WHERE id = ? AND state = 'running' AND claim_token = ?`, id, token).Scan(&inDoubt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJobLost
		}
		if err != nil {
			return err
		}
		if inDoubt > 0 {
			return ErrEffectOpen
		}
		res, err := conn.ExecContext(ctx, `UPDATE jobs SET state = 'ready', next_at = ?, claim_token = NULL, lease_until = NULL WHERE id = ? AND claim_token = ?`,
			clock.FormatInstant(next), id, token)
		if err != nil {
			return err
		}
		if c, _ := res.RowsAffected(); c != 1 {
			return ErrJobLost
		}
		return nil
	})
}

// UnknownEffects lists the effects in doubt, oldest first, with the count of
// checks made (a provider query may answer them, c4).
func (r *Repository) UnknownEffects(ctx context.Context) ([]Effect, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, job_id, effect_key, attempt, client_key, adapter, checks, coalesce(code, ''), coalesce(seq, 0), coalesce(sending_at, '')
 FROM job_effects WHERE state = 'unknown' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Effect
	for rows.Next() {
		var e Effect
		var at string
		if err := rows.Scan(&e.ID, &e.JobID, &e.Key, &e.Attempt, &e.Client, &e.Adapter, &e.Checks, &e.Code, &e.Seq, &at); err != nil {
			return nil, err
		}
		e.State = EffectUnknown
		if e.SendingAt, err = parseOptional(at); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RecordEffectCheck claims one provider query on an unknown effect: it counts
// the check only if the row still has the count the caller read. claimed is
// false when another caller (the six-hour step and a recheck job can run at
// once) already took this check, so the same check is not asked or counted
// twice (GYST-200 security LOW).
func (r *Repository) RecordEffectCheck(ctx context.Context, effectID int64, seen int) (claimed bool, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE job_effects SET checks = checks + 1 WHERE id = ? AND state = 'unknown' AND checks = ?`, effectID, seen)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		claimed = n == 1
		return nil
	})
	return claimed, err
}

// AnswerUnknownEffect settles an effect in doubt from a provider's answer:
// found means sent, absent means not_sent 'absent' and no new attempt ever.
// raise is called inside the transaction BEFORE the row changes, so a failed
// mark raise writes no answer (N2): the row stays unknown and is asked again.
func (r *Repository) AnswerUnknownEffect(ctx context.Context, effectID int64, found bool, now time.Time, raise func(seq int64) error) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		var seq int64
		if err := conn.QueryRowContext(ctx, `SELECT coalesce(seq, 0) FROM job_effects WHERE id = ? AND state = 'unknown'`, effectID).Scan(&seq); err != nil {
			return err
		}
		if raise != nil {
			if err := raise(seq); err != nil {
				return err
			}
		}
		state, code := EffectSent, any(nil)
		if !found {
			state, code = EffectNotSent, "absent"
		}
		_, err := conn.ExecContext(ctx, `UPDATE job_effects SET state = ?, code = ?, settled_at = ? WHERE id = ? AND state = 'unknown'`,
			state, code, clock.FormatInstant(now), effectID)
		return err
	})
}

// JobStateRow is the single job_state row.
type JobStateRow struct {
	EffectSeq, FloorSeq int64
	MarkID              string
	RestoredAt          time.Time
}

// JobsStartFacts is what the start check compares with data/jobs.mark.
type JobsStartFacts struct {
	JobStateRow
	EffectJobs int
	// AboveFile counts effect rows with a number above fileSeq that are not
	// sending or unknown: a settled send the file never heard of (restore).
	AboveFile int
}

// ReadJobsStart reads the facts. It runs on a plain read: the start check
// reads the file first, then this (C2), so a send that lands between the two
// reads can only make the database look ahead of the file, which is normal.
func (r *Repository) ReadJobsStart(ctx context.Context, fileSeq int64) (JobsStartFacts, error) {
	var f JobsStartFacts
	var mark, restored sql.NullString
	if err := r.db.QueryRowContext(ctx, `SELECT effect_seq, floor_seq, mark_id, restored_at FROM job_state WHERE id = 1`).Scan(&f.EffectSeq, &f.FloorSeq, &mark, &restored); err != nil {
		return f, err
	}
	f.MarkID = mark.String
	if restored.Valid {
		t, err := clock.ParseInstant(restored.String)
		if err != nil {
			return f, err
		}
		f.RestoredAt = t
	}
	if err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE class = 'effect'`).Scan(&f.EffectJobs); err != nil {
		return f, err
	}
	if err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM job_effects WHERE seq > ? AND state NOT IN ('sending', 'unknown')`, fileSeq).Scan(&f.AboveFile); err != nil {
		return f, err
	}
	return f, nil
}

// SetJobsMarkID records the id of the mark file this database belongs to.
func (r *Repository) SetJobsMarkID(ctx context.Context, markID string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE job_state SET mark_id = ? WHERE id = 1 AND (mark_id IS NULL OR mark_id = ?)`, markID, markID)
		return err
	})
}

// HoldJobs is the restore hold, in one transaction (N3, C4): what was
// sending becomes unknown, what was planned becomes not_sent 'held', every
// open effect job becomes held or unknown (also one with no effect rows), the
// counter goes to max(database, file) and restored_at to max(now, old+1ns).
// Afterwards SQL refuses an effect job due, or a webhook event signed, before
// restored_at. markID is the id the database will carry from now on.
func (r *Repository) HoldJobs(ctx context.Context, now time.Time, markID string, fileSeq int64) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		n := clock.FormatInstant(now)
		var old sql.NullString
		var seq int64
		if err := conn.QueryRowContext(ctx, `SELECT restored_at, effect_seq FROM job_state WHERE id = 1`).Scan(&old, &seq); err != nil {
			return err
		}
		at := now
		if old.Valid {
			prev, err := clock.ParseInstant(old.String)
			if err != nil {
				return err
			}
			if !at.After(prev) {
				at = prev.Add(time.Nanosecond)
			}
		}
		for _, s := range []string{
			`UPDATE job_effects SET state = 'unknown', code = 'restored', settled_at = ?1 WHERE state = 'sending'`,
			`UPDATE job_effects SET state = 'not_sent', code = 'held', settled_at = ?1 WHERE state = 'planned'`,
			`UPDATE jobs SET state = 'unknown', code = 'restored', claim_token = NULL, lease_until = NULL, finished_at = ?1
 WHERE state IN ('ready', 'running') AND class = 'effect' AND EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id = jobs.id AND e.state = 'unknown')`,
			`UPDATE jobs SET state = 'held', code = 'restored', claim_token = NULL, lease_until = NULL, finished_at = ?1 WHERE state IN ('ready', 'running') AND class = 'effect'`,
		} {
			if _, err := conn.ExecContext(ctx, s, n); err != nil {
				return err
			}
		}
		raised := max(seq, fileSeq)
		_, err := conn.ExecContext(ctx, `UPDATE job_state SET effect_seq = ?, floor_seq = ?, mark_id = ?, restored_at = ? WHERE id = 1`,
			raised, raised, markID, clock.FormatInstant(at))
		r.hook("in_hold_tx")
		return err
	})
}

// JobStateCounts feeds the page and the Settings row.
type JobStateCounts struct {
	Unknown, Held, Failed, Waiting, Running int
}

// CountJobStates reads the counts of jobs by state.
func (r *Repository) CountJobStates(ctx context.Context) (JobStateCounts, error) {
	var c JobStateCounts
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE state = 'unknown'), count(*) FILTER (WHERE state = 'held'),
 count(*) FILTER (WHERE state = 'failed'), count(*) FILTER (WHERE state = 'ready'), count(*) FILTER (WHERE state = 'running') FROM jobs`).
		Scan(&c.Unknown, &c.Held, &c.Failed, &c.Waiting, &c.Running)
	return c, err
}

// GetJob reads one job by id.
func (r *Repository) GetJob(ctx context.Context, id int64) (*Job, error) {
	return scanJob(r.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
}

// JobByDedupeKey reads one job by its dedupe key.
func (r *Repository) JobByDedupeKey(ctx context.Context, key string) (*Job, error) {
	return scanJob(r.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE dedupe_key = ?`, key))
}

// PermitStillValid is the re-check of Permit.Use (N10): the job is running
// under this token, its lease and its expiry are still ahead of wall time. A
// read error is a no.
func (r *Repository) PermitStillValid(ctx context.Context, jobID int64, token string, now time.Time) (bool, error) {
	n := clock.FormatInstant(now)
	var c int
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE id = ? AND state = 'running' AND claim_token = ? AND lease_until > ? AND expires_at > ?`,
		jobID, token, n, n).Scan(&c)
	return c == 1, err
}

// NewestJobOfKind returns the due time of the newest job of a kind (the six-hour
// slot chain uses it to count what was missed). ok is false when there is none.
func (r *Repository) NewestJobOfKind(ctx context.Context, kind string) (due time.Time, ok bool, err error) {
	var s sql.NullString
	if err := r.db.QueryRowContext(ctx, `SELECT max(due_at) FROM jobs WHERE kind = ?`, kind).Scan(&s); err != nil {
		return time.Time{}, false, err
	}
	if !s.Valid {
		return time.Time{}, false, nil
	}
	t, err := clock.ParseInstant(s.String)
	return t, err == nil, err
}

// Retention of finished jobs and webhook ids (plan): done and expired jobs 30
// days, failed 180 days, webhook ids 30 days. Unknown and held jobs are never
// pruned: they wait for a person.
const (
	RetainDone    = 30 * 24 * time.Hour
	RetainFailed  = 180 * 24 * time.Hour
	RetainWebhook = 30 * 24 * time.Hour
)

// ErrClockBehind: the clock is more than a day behind the newest row, so a
// prune could delete what is not old. Nothing is deleted.
var ErrClockBehind = errors.New("clock is behind the newest job row")

// PruneJobs deletes finished jobs (with their effects) and old webhook ids by
// the retention above. It keeps the newest job of keepKind (the slot chain's
// memory) and every webhook id whose job is still open, and refuses to run
// when the clock is behind the data (a clock set far back would prune nothing
// old but look as if it should).
func (r *Repository) PruneJobs(ctx context.Context, now time.Time, keepKind string) (jobs, events int, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		var newest sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT max(created_at) FROM jobs`).Scan(&newest); err != nil {
			return err
		}
		if newest.Valid {
			t, err := clock.ParseInstant(newest.String)
			if err != nil {
				return err
			}
			if now.Add(24 * time.Hour).Before(t) {
				return ErrClockBehind
			}
		}
		doneBefore, failedBefore := clock.FormatInstant(now.Add(-RetainDone)), clock.FormatInstant(now.Add(-RetainFailed))
		eligible := `(SELECT id FROM jobs WHERE ((state IN ('done', 'expired') AND finished_at < ?1) OR (state = 'failed' AND finished_at < ?2))
 AND NOT (kind = ?3 AND id = (SELECT id FROM jobs WHERE kind = ?3 ORDER BY due_at DESC, id DESC LIMIT 1)))`
		if _, err := conn.ExecContext(ctx, `DELETE FROM job_effects WHERE job_id IN `+eligible, doneBefore, failedBefore, keepKind); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `DELETE FROM jobs WHERE id IN `+eligible, doneBefore, failedBefore, keepKind)
		if err != nil {
			return err
		}
		c, _ := res.RowsAffected()
		jobs = int(c)
		res, err = conn.ExecContext(ctx, `DELETE FROM job_webhook_events WHERE received_at < ? AND (job_id IS NULL OR job_id IN (SELECT id FROM jobs WHERE state IN ('done', 'failed', 'expired')))`,
			clock.FormatInstant(now.Add(-RetainWebhook)))
		if err != nil {
			return err
		}
		c, _ = res.RowsAffected()
		events = int(c)
		return nil
	})
	return jobs, events, err
}

// EndJobsOfKinds ends the open jobs of the given kinds because the integration
// they depend on is switched off (GYST-201 K4). It is its OWN transaction, never
// part of the revoke: the revoke commits only the gate, the rows and the audit
// (plan review C4), and this runs after it and again until it succeeds.
//
// What it does, per job, with no open effect left behind (jobs_end refuses it):
//   - planned effects become not_sent 'held' (SQL allows only expired, cancelled
//     or held there; 'gate_closed' would roll the whole transaction back);
//   - a ready job, or a running job with no call in flight, becomes 'held' and
//     loses its claim, so its owner stops with ErrJobLost and touches nothing;
//   - a running job whose effect is already 'unknown' becomes 'unknown'.
//
// A running job with an effect 'sending' is left alone on purpose: its call may
// be on the wire. It loses renewal, so its lease ends within one lease and
// recoverJobs turns the sending effect into 'unknown' (never sent again).
// Nothing here ever re-opens a job: turning the integration on again leaves
// every held job held.
func (r *Repository) EndJobsOfKinds(ctx context.Context, kinds []string, now time.Time) (int, error) {
	if len(kinds) == 0 {
		return 0, nil
	}
	ended := 0
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		args := []any{clock.FormatInstant(now)}
		marks := make([]string, len(kinds))
		for i, k := range kinds {
			args = append(args, k)
			marks[i] = fmt.Sprintf("?%d", i+2)
		}
		in := strings.Join(marks, ",")
		// Open jobs of the kinds, minus any with a call that may be in flight.
		open := `SELECT id FROM jobs WHERE kind IN (` + in + `) AND state IN ('ready', 'running')
 AND NOT EXISTS (SELECT 1 FROM job_effects s WHERE s.job_id = jobs.id AND s.state = 'sending')`
		steps := []string{
			`UPDATE job_effects SET state = 'not_sent', code = 'held', settled_at = ?1 WHERE state = 'planned' AND job_id IN (` + open + `)`,
			`UPDATE jobs SET state = 'unknown', code = 'gate_closed', claim_token = NULL, lease_until = NULL, finished_at = ?1
 WHERE id IN (` + open + `) AND EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id = jobs.id AND e.state = 'unknown')`,
			`UPDATE jobs SET state = 'held', code = 'gate_closed', claim_token = NULL, lease_until = NULL, finished_at = ?1
 WHERE id IN (` + open + `)`,
		}
		for i, s := range steps {
			res, err := conn.ExecContext(ctx, s, args...)
			if err != nil {
				return fmt.Errorf("end jobs of a switched-off integration: %w", err)
			}
			if i > 0 {
				n, _ := res.RowsAffected()
				ended += int(n)
			}
		}
		return nil
	})
	return ended, err
}

// OpenJobsOfKinds counts the ready and running jobs of the kinds (the engine
// asks it so a closed integration costs one read per tick, not one write).
func (r *Repository) OpenJobsOfKinds(ctx context.Context, kinds []string) (int, error) {
	if len(kinds) == 0 {
		return 0, nil
	}
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = k
	}
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE state IN ('ready', 'running')
 AND NOT EXISTS (SELECT 1 FROM job_effects s WHERE s.job_id = jobs.id AND s.state = 'sending')
 AND kind IN (`+strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")+`)`, args...).Scan(&n)
	return n, err
}
