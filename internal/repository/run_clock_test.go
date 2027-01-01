package repository

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
)

// GYST-202 R0. The counter, its triggers and the audit prune. Rows are made up;
// the wall clock is a plain string and the running time a fake monotonic reading.

type fakeMono struct{ at time.Duration }

func (f *fakeMono) read() time.Duration { return f.at }

func newClockRepo(t *testing.T) (*Repository, *fakeMono, *RunClock) {
	t.Helper()
	repo := testRepository(t)
	m := &fakeMono{}
	return repo, m, repo.NewRunClock(m.read)
}

func counter(t *testing.T, r *Repository) int64 {
	t.Helper()
	var s int64
	if err := r.db.QueryRow(`SELECT seconds FROM run_clock`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func tick(t *testing.T, k *RunClock, m *fakeMono, step time.Duration) {
	t.Helper()
	m.at += step
	if err := k.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// warp moves the counter forward by whole days without ticking through them (a
// real day is 96 capped ticks and made these tests take minutes). It drops
// run_clock_step on this test's own database; the trigger's refusals are tested
// in TestRunClockTriggersRefuse. The process then sees a foreign nonce for one
// tick, which counts nothing and records the marks.
func warp(t *testing.T, r *Repository, k *RunClock, days int) {
	t.Helper()
	if _, err := r.db.Exec(`DROP TRIGGER IF EXISTS run_clock_step`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`UPDATE run_clock SET seconds = seconds + ?, nonce = lower(hex(randomblob(16)))`, days*86400); err != nil {
		t.Fatal(err)
	}
	if err := k.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func atDay(days int) string {
	return clock.FormatInstant(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days))
}

func addAudit(t *testing.T, r *Repository, at string) {
	t.Helper()
	if _, err := r.db.Exec(`INSERT INTO audit_events (at, actor_type, actor_ref, ingress, action, outcome) VALUES (?, 'human', 'x', 'public', 'login.failed', 'denied')`, at); err != nil {
		t.Fatal(err)
	}
}

func auditCount(t *testing.T, r *Repository) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRunClockCountsMonotonicTimeOnlyAndCapsOneTick(t *testing.T) {
	r, m, k := newClockRepo(t)
	tick(t, k, m, 0) // baseline
	tick(t, k, m, 5*time.Minute)
	if got := counter(t, r); got != 300 {
		t.Fatalf("counter %d, want 300", got)
	}
	tick(t, k, m, 400*24*time.Hour) // a stopped or suspended process: capped
	if got := counter(t, r); got != 300+900 {
		t.Fatalf("counter %d after a huge gap, want 1200 (cap 15 min)", got)
	}
}

func TestRunClockKeepsTheSubSecondRest(t *testing.T) {
	r, m, k := newClockRepo(t)
	tick(t, k, m, 0)
	for i := 0; i < 4; i++ {
		tick(t, k, m, 1500*time.Millisecond)
	}
	if got := counter(t, r); got != 6 {
		t.Fatalf("counter %d, want 6 (4 x 1.5 s, none lost to rounding)", got)
	}
}

func TestRunClockTwoProcessesNeverCountTheSameTime(t *testing.T) {
	r, m1, k1 := newClockRepo(t)
	m2 := &fakeMono{}
	k2 := r.NewRunClock(m2.read)
	tick(t, k1, m1, 0)
	tick(t, k2, m2, 0)
	// Both run for the same 10 minutes and tick in turn. Without the nonce
	// check the counter would show 20 minutes.
	for i := 0; i < 2; i++ {
		tick(t, k1, m1, 5*time.Minute)
		tick(t, k2, m2, 5*time.Minute)
	}
	if got := counter(t, r); got > 600 {
		t.Fatalf("counter %d for 600 s of real time, two processes counted the same time", got)
	}
}

func TestRunClockLostRowComesBackNoHigherThanTheNewestMark(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	tick(t, k, m, 0)
	if _, err := r.db.Exec(`DROP TRIGGER run_clock_keep`); err != nil { // the test plays a lost row; production can't delete it
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`DELETE FROM run_clock`); err != nil {
		t.Fatal(err)
	}
	tick(t, k, m, time.Minute)
	if got := counter(t, r); got != 0 {
		t.Fatalf("a lost row came back at %d, want the newest mark (0)", got)
	}
}

func TestRunClockUnusableRowStopsTheCountAndThePrune(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	tick(t, k, m, 0)
	// A text value in the counter column is the other way to make it unusable.
	if _, err := r.db.Exec(`PRAGMA ignore_check_constraints = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`DROP TRIGGER run_clock_step`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`UPDATE run_clock SET seconds = 'abc'`); err != nil {
		t.Fatal(err)
	}
	m.at += time.Minute
	if err := k.Tick(context.Background()); err == nil {
		t.Fatal("a text counter was accepted")
	}
	n, err := r.PruneAuditBatches(context.Background(), atDay(1000), nil, false, 365*24*time.Hour, nil)
	if err == nil || n != 0 || auditCount(t, r) != 1 {
		t.Fatalf("prune with an unusable counter: deleted %d, err %v, rows %d", n, err, auditCount(t, r))
	}
}

func TestRunMarksOneIdMarkPerCountedDay(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	tick(t, k, m, 0) // first mark: nothing marked yet
	count := func() (n int) {
		r.db.QueryRow(`SELECT count(*) FROM run_marks WHERE type='audit'`).Scan(&n)
		return
	}
	if count() != 1 {
		t.Fatalf("first tick: %d marks, want 1", count())
	}
	addAudit(t, r, atDay(1))
	for i := 0; i < 20; i++ { // 100 minutes: not a day yet
		tick(t, k, m, 5*time.Minute)
	}
	if count() != 1 {
		t.Fatalf("%d marks inside one counted day, want 1", count())
	}
	for i := 0; i < 24*12; i++ { // a counted day
		tick(t, k, m, 5*time.Minute)
	}
	if count() != 2 {
		t.Fatalf("%d marks after a counted day with a new row, want 2", count())
	}
}

func TestRunMarkLosesIdsWhenARowIsStoredUnderACoveredId(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	addAudit(t, r, atDay(0))
	tick(t, k, m, 0)
	if _, err := r.db.Exec(`DELETE FROM audit_events WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	// An explicit id the mark already covers: that row is not old.
	if _, err := r.db.Exec(`INSERT INTO audit_events (id, at, actor_type, actor_ref, ingress, action, outcome) VALUES (2, ?, 'human', 'x', 'public', 'login.failed', 'denied')`, atDay(2)); err != nil {
		t.Fatal(err)
	}
	var top int64
	r.db.QueryRow(`SELECT max_id FROM run_marks WHERE type='audit'`).Scan(&top)
	if top != 1 {
		t.Fatalf("mark covers up to id %d after a row came back under id 2, want 1", top)
	}
}

func TestRunClockTriggersRefuse(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	if _, err := r.db.Exec(`INSERT INTO health_coach_messages (role, text, created_at) VALUES ('user', 'made-up', ?)`, atDay(0)); err != nil {
		t.Fatal(err)
	}
	tick(t, k, m, 0)
	tick(t, k, m, 5*time.Minute)
	cases := map[string]string{
		"run_clock_one":             `INSERT INTO run_clock (id, seconds, nonce) VALUES (1, 0, '00000000000000000000000000000002')`,
		"run_clock_keep":            `DELETE FROM run_clock`,
		"run_clock_step back":       `UPDATE run_clock SET seconds = 1, nonce = '00000000000000000000000000000003'`,
		"run_clock_step jump":       `UPDATE run_clock SET seconds = seconds + 901, nonce = '00000000000000000000000000000004'`,
		"run_clock_step same nonce": `UPDATE run_clock SET seconds = seconds + 1`,
		"run_marks_insert":          `INSERT INTO run_marks (type, seconds, max_id) VALUES ('audit', 999999, 99)`,
		"run_marks_step":            `UPDATE run_marks SET max_id = max_id + 1`,
		"chat_id_fixed":             `UPDATE health_coach_messages SET id = 99`,
		"chat_id_positive":          `INSERT INTO health_coach_messages (id, role, text, created_at) VALUES (-5, 'user', 'made-up', 'x')`,
		"audit_rows_fixed":          `UPDATE audit_events SET detail = 'x'`,
		"audit_rows_id":             `INSERT INTO audit_events (id, at, actor_type, ingress, action, outcome) VALUES (-3, '` + atDay(0) + `', 'human', 'public', 'login.failed', 'denied')`,
		"audit_rows_replace":        `INSERT OR REPLACE INTO audit_events (id, at, actor_type, ingress, action, outcome) VALUES (1, '` + atDay(0) + `', 'human', 'public', 'login.failed', 'denied')`,
	}
	for name, stmt := range cases {
		if _, err := r.db.Exec(stmt); err == nil {
			t.Errorf("%s: statement was accepted: %s", name, stmt)
		}
	}
	// What must keep working: audit rows still land, and the chat table too.
	addAudit(t, r, atDay(3))
	if _, err := r.db.Exec(`INSERT INTO health_coach_messages (role, text, created_at) VALUES ('user', 'made-up', ?)`, atDay(3)); err != nil {
		t.Fatal(err)
	}
}

func TestPruneTodayAWrongClockAloneDeletesNothing(t *testing.T) {
	r, m, k := newClockRepo(t)
	for i := 0; i < 50; i++ {
		addAudit(t, r, atDay(i))
	}
	tick(t, k, m, 0)
	// Host clock ten years ahead: every row is "old" by date, none by counter.
	n, err := r.PruneAuditBatches(context.Background(), atDay(3650), nil, false, 365*24*time.Hour, nil)
	if err != nil || n != 0 || auditCount(t, r) != 50 {
		t.Fatalf("wrong clock: deleted %d, err %v, rows left %d, want none deleted", n, err, auditCount(t, r))
	}
}

func TestPruneYearsDailyTicksDeleteByCounterAndDate(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	tick(t, k, m, 0) // mark: 1 row at 0 counted s
	days := 0
	deletedAt := -1
	for ; days < 800 && deletedAt < 0; days++ {
		warp(t, r, k, 1)
		cutoff := clock.FormatInstant(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days+1-365))
		n, err := r.PruneAuditBatches(context.Background(), cutoff, nil, false, 365*24*time.Hour, nil)
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			deletedAt = days + 1
		}
	}
	// The row is 365 days old by the wall at day 365 and the counter is within the
	// slack from 358: so it goes on day 365 at the latest, never before 358.
	if deletedAt < 358 || deletedAt > 366 {
		t.Fatalf("row deleted on counted day %d, want 358 to 366", deletedAt)
	}
}

// GYST-202 review: the slack path (id within the near mark AND at before the
// cutoff) is what bounds "never more than 8 days early". With the wall clock far
// ahead every row is old by date, so only the counter decides: the row goes at
// counted day 358 (365 less the 7 day slack), never at 357. With the wall saying
// the row is young, the near mark alone deletes nothing before day 365. Mutants
// that turn this red: a larger RunClockSlack, or the near branch removed.
func TestPruneSlackPathGoesAtCountedDay358AndNotBefore(t *testing.T) {
	const year = 365 * 24 * time.Hour
	for _, tc := range []struct {
		name   string
		days   int    // counted days after the row's first mark
		cutoff string // what the wall clock makes of "365 days ago"
		gone   bool
	}{
		{"wall ahead, day 357", 357, atDay(3650), false},
		{"wall ahead, day 358", 358, atDay(3650), true},
		{"wall says young, day 364", 364, atDay(0), false},
		{"wall says young, day 365", 365, atDay(0), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, m, k := newClockRepo(t)
			addAudit(t, r, atDay(0))
			tick(t, k, m, 0) // mark: the row at 0 counted s
			warp(t, r, k, tc.days)
			n, err := r.PruneAuditBatches(context.Background(), tc.cutoff, nil, false, year, nil)
			if err != nil {
				t.Fatal(err)
			}
			if gone := n == 1; gone != tc.gone || auditCount(t, r) != 1-int(n) {
				t.Fatalf("counted day %d, cutoff %s: deleted %d, want gone=%v", tc.days, tc.cutoff, n, tc.gone)
			}
		})
	}
}

func TestPruneCounterAloneDeletesAtPeriodWhateverTheDateSays(t *testing.T) {
	r, m, k := newClockRepo(t)
	addAudit(t, r, "2999-01-01T00:00:00.000000000Z") // a date in the far future
	tick(t, k, m, 0)
	warp(t, r, k, 365)
	n, err := r.PruneAuditBatches(context.Background(), atDay(0), nil, false, 365*24*time.Hour, nil)
	if err != nil || n != 1 {
		t.Fatalf("a row seen for 365 counted days: deleted %d, err %v, want 1", n, err)
	}
}

func TestPruneBatchesAndLifecycleList(t *testing.T) {
	r, m, k := newClockRepo(t)
	// 5,000 rows in one insert: three batches of at most 2,000.
	if _, err := r.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 5000)
INSERT INTO audit_events (at, actor_type, actor_ref, ingress, action, outcome) SELECT ?, 'human', 'x', 'public', 'login.failed', 'denied' FROM n`, atDay(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec(`INSERT INTO audit_events (at, actor_type, actor_ref, ingress, action, outcome) VALUES (?, 'human', 'keep', 'public', 'logout', 'success')`, atDay(0)); err != nil {
		t.Fatal(err)
	}
	tick(t, k, m, 0)
	warp(t, r, k, 181)
	// lifecycle pass: only the listed action, the 180 day rule.
	n, err := r.PruneAuditBatches(context.Background(), atDay(1), []string{"login.failed"}, true, 180*24*time.Hour, nil)
	if err != nil || n != 5000 {
		t.Fatalf("lifecycle pass deleted %d (err %v), want 5000", n, err)
	}
	if got := auditCount(t, r); got != 1 {
		t.Fatalf("%d rows left, want the one unlisted row", got)
	}
	// An empty list with include = true deletes nothing; an empty cutoff is refused.
	if n, err := r.PruneAuditBatches(context.Background(), atDay(1), nil, true, time.Hour, nil); n != 0 || err != nil {
		t.Fatalf("empty include list: %d %v", n, err)
	}
	if _, err := r.PruneAuditBatches(context.Background(), "", nil, false, time.Hour, nil); err == nil {
		t.Fatal("empty cutoff accepted")
	}
}

// A backlog of more than two batches is deleted with one pause after each full
// batch and none after the last short one (GYST-202 R0, Q506). The pause is
// counted, not timed, so a slow machine cannot fail it.
func TestPruneAuditBatchesPausesBetweenBatches(t *testing.T) {
	r, _, _ := newClockRepo(t)
	rows := 2*auditPruneBatch + 5
	if _, err := r.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO audit_events (at, actor_type, actor_ref, ingress, action, outcome)
		SELECT ?, 'human', 'x', 'public', 'login.failed', 'denied' FROM n`, rows, atDay(0)); err != nil {
		t.Fatal(err)
	}
	pauses := 0
	old := auditPrunePause
	auditPrunePause = func(context.Context) error { pauses++; return nil }
	t.Cleanup(func() { auditPrunePause = old })
	all := func(context.Context, *sql.Conn, string, time.Duration) (int64, int64, error) {
		return 1 << 40, 1 << 40, nil
	}
	n, err := r.PruneAuditBatches(context.Background(), atDay(1), nil, false, 365*24*time.Hour, all)
	if err != nil || n != int64(rows) || auditCount(t, r) != 0 {
		t.Fatalf("deleted %d of %d, err %v, left %d", n, rows, err, auditCount(t, r))
	}
	if pauses != 2 {
		t.Fatalf("%d pauses for 3 batches, want 2", pauses)
	}
}
