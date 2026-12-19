package repository

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-200 J1: the job tables refuse every hole the plan's review found,
// through the Go driver on the migrated file (recursive_triggers off, as in
// production). Each case runs on a fresh copy of one migrated database. The
// "refused" cases must fail on their LAST step, every step before must work;
// dropping any one trigger must turn at least one case red (TestJobSQLTriggersMatter).

const T0 = "2026-12-01T00:00:00.000000000Z"
const T1 = "2026-12-01T00:00:10.000000000Z"
const T9 = "2026-12-31T00:00:00.000000000Z"

// One case: each step runs on one fresh database; the last one must fail (or succeed when ok is true), all before must succeed.
type sc struct {
	name  string
	ok    bool
	steps []string
}

var tokA, tokB, ckA, ckB = strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("1", 32), strings.Repeat("2", 32)

func job(id, lane, class string) string {
	return `INSERT INTO jobs(id,kind,lane,class,dedupe_key,origin,state,due_at,next_at,created_at,expires_at) VALUES(` + id + `,'a','` + lane + `','` + class + `','k` + id + `','service','ready','` + T0 + `','` + T0 + `','` + T0 + `','` + T9 + `')`
}
func eff(j, key, att, ck, ad string) string {
	return `INSERT INTO job_effects(job_id,effect_key,attempt,client_key,adapter,state) VALUES(` + j + `,'` + key + `',` + att + `,'` + ck + `','` + ad + `','planned')`
}

var (
	claimA = `UPDATE jobs SET state='running', claim_token='` + tokA + `', lease_until='2026-12-01T00:00:30.000000000Z', attempts=attempts+1 WHERE id=1`
	seq    = `UPDATE job_state SET effect_seq=effect_seq+1`
	send   = `UPDATE job_effects SET state='sending', seq=(SELECT effect_seq FROM job_state), claim_token='` + tokA + `', sending_at='` + T1 + `' WHERE job_id=1 AND state='planned'`
)

func settle(st, code string) string {
	return `UPDATE job_effects SET state='` + st + `', code='` + code + `', settled_at='` + T1 + `' WHERE job_id=1 AND state IN ('planned','sending','unknown')`
}
func end(st string) string {
	return `UPDATE jobs SET state='` + st + `', claim_token=NULL, lease_until=NULL, finished_at='` + T1 + `' WHERE id=1`
}
func expire(id string) string {
	return `UPDATE jobs SET state='expired', finished_at='` + T1 + `' WHERE id=` + id
}

func cases() []sc {
	base := []string{job("1", "normal", "effect"), eff("1", "e", "1", ckA, "fake"), claimA}
	b := func(x ...string) []string { return append(append([]string{}, base...), x...) }
	sending := func(x ...string) []string { return append(b(seq, send), x...) }
	pushB := []string{job("1", "critical", "effect"), eff("1", "e", "1", ckA, "web_push"), claimA, seq, send}
	aiB := []string{job("1", "ai", "effect"), eff("1", "e", "1", ckA, "ai"), claimA, seq, send}
	ext := func(base []string, x ...string) []string { return append(append([]string{}, base...), x...) }
	wh := `INSERT INTO job_webhook_events(source,event_hash,event_at,received_at) VALUES('s','` + strings.Repeat("c", 64) + `','` + T0 + `','` + T0 + `')`
	rep := func(s string) string { return strings.Replace(s, "INSERT", "INSERT OR REPLACE", 1) }
	restore := `UPDATE job_state SET effect_seq=9, restored_at='` + T1 + `'`
	restoreF := `UPDATE job_state SET effect_seq=9, floor_seq=9, restored_at='` + T1 + `'`
	return []sc{
		// the three holes the lead named
		{"unknown to not_connected", false, sending(settle("unknown", "crash"), settle("not_sent", "not_connected"))},
		{"attempt 2 after unknown", false, sending(settle("unknown", "crash"), eff("1", "e", "2", ckA, "fake"))},
		{"done with a planned effect", false, b(end("done"))},
		{"done with a sending effect", false, sending(end("done"))},
		{"done with an unknown effect", false, sending(settle("unknown", "crash"), end("done"))},
		{"expired with a planned effect", false, []string{job("1", "normal", "effect"), eff("1", "e", "1", ckA, "fake"), expire("1")}},
		{"expired with a sending effect", false, sending(end("expired"))},
		{"expired with an unknown effect", false, sending(settle("unknown", "crash"), end("expired"))},
		{"failed with an unknown effect", false, sending(settle("unknown", "crash"), end("failed"))},
		{"held with an unknown effect", false, sending(settle("unknown", "crash"), end("held"))},
		{"held with a planned effect", false, b(end("held"))},
		{"expires_at moved", false, b(`UPDATE jobs SET expires_at='2027-01-31T00:00:00.000000000Z'`)},
		{"expires_at removed", false, b(`UPDATE jobs SET expires_at=NULL`)},
		// the rest of N4
		{"sending to absent", false, sending(settle("not_sent", "absent"))},
		{"sending to absent_keyed", false, sending(settle("not_sent", "absent_keyed"))},
		{"unknown to absent_keyed", false, sending(settle("unknown", "crash"), settle("not_sent", "absent_keyed"))},
		{"unknown to expired", false, sending(settle("unknown", "crash"), settle("not_sent", "expired"))},
		{"sending to expired", false, sending(settle("not_sent", "expired"))},
		{"planned to not_connected", false, b(settle("not_sent", "not_connected"))},
		{"planned to sent", false, b(settle("sent", "ok"))},
		{"not_sent changes its code", false, sending(settle("not_sent", "not_connected"), `UPDATE job_effects SET code='held'`)},
		{"unknown changes its code", false, sending(settle("unknown", "crash"), `UPDATE job_effects SET code='x'`)},
		{"another adapter on attempt 2", false, sending(settle("not_sent", "not_connected"), eff("1", "e", "2", ckA, "other"))},
		{"another client key on attempt 2", false, sending(settle("not_sent", "not_connected"), eff("1", "e", "2", ckB, "fake"))},
		{"attempt number skipped", false, sending(settle("not_sent", "not_connected"), eff("1", "e", "3", ckA, "fake"))},
		{"attempt 2 while planned", false, b(eff("1", "e", "2", ckA, "fake"))},
		{"attempt 2 while sending", false, sending(eff("1", "e", "2", ckA, "fake"))},
		{"attempt 2 after sent", false, sending(settle("sent", "ok"), eff("1", "e", "2", ckA, "fake"))},
		{"attempt 2 after absent", false, sending(settle("unknown", "crash"), settle("not_sent", "absent"), eff("1", "e", "2", ckA, "fake"))},
		{"attempt 2 after rejected", false, ext(pushB, settle("not_sent", "rejected"), eff("1", "e", "2", ckA, "web_push"))},
		{"attempt 2 after refused", false, ext(aiB, settle("not_sent", "refused"), eff("1", "e", "2", ckA, "ai"))},
		{"rejected for ai", false, ext(aiB, settle("not_sent", "rejected"))},
		{"rejected for another adapter", false, sending(settle("not_sent", "rejected"))},
		{"refused for push", false, ext(pushB, settle("not_sent", "refused"))},
		{"rejected from unknown", false, ext(pushB, settle("unknown", "timeout"), settle("not_sent", "rejected"))},
		{"another job takes the effect key", false, sending(settle("not_sent", "not_connected"), job("2", "normal", "effect"), eff("2", "e", "2", ckA, "fake"))},
		{"client key on another effect", false, b(eff("1", "f", "1", ckA, "fake"))},
		{"second effect key in a critical job", false, ext(pushB, eff("1", "f", "1", ckB, "web_push"))},
		{"effect under a DB-only job", false, []string{job("1", "normal", "internal"), eff("1", "e", "1", ckA, "fake")}},
		{"effect under a final job", false, sending(settle("sent", "ok"), end("done"), eff("1", "g", "1", ckB, "fake"))},
		{"delete a sent effect of a running job", false, sending(settle("sent", "ok"), `DELETE FROM job_effects`)},
		{"delete a not_sent effect of a running job", false, sending(settle("not_sent", "not_connected"), `DELETE FROM job_effects`)},
		{"delete an unknown effect", false, sending(settle("unknown", "crash"), `DELETE FROM job_effects`)},
		{"delete an unknown job", false, sending(settle("unknown", "crash"), end("unknown"), `DELETE FROM jobs`)},
		{"delete a running job", false, b(`DELETE FROM job_effects WHERE 0`, `DELETE FROM jobs`)},
		{"delete a ready job with no effects", false, []string{job("1", "normal", "internal"), `DELETE FROM jobs`}},
		{"delete a held job with no effects", false, []string{job("1", "normal", "internal"), `UPDATE jobs SET state='held', finished_at='` + T1 + `'`, `DELETE FROM jobs`}},
		{"unknown job without an unknown effect", false, sending(settle("sent", "ok"), end("unknown"))},
		{"unknown job with a planned sibling", false, b(eff("1", "f", "1", ckB, "fake"), seq, `UPDATE job_effects SET state='sending', seq=(SELECT effect_seq FROM job_state), claim_token='`+tokA+`', sending_at='`+T1+`' WHERE effect_key='e'`, `UPDATE job_effects SET state='unknown', code='crash', settled_at='`+T1+`' WHERE effect_key='e'`, end("unknown"))},
		{"unknown job back to ready", false, sending(settle("unknown", "crash"), end("unknown"), `UPDATE jobs SET state='ready', finished_at=NULL`)},
		{"unknown job to running", false, sending(settle("unknown", "crash"), end("unknown"), claimA)},
		{"running to ready with an unknown effect", false, sending(settle("unknown", "crash"), `UPDATE jobs SET state='ready', claim_token=NULL, lease_until=NULL`)},
		{"running to ready with a sending effect", false, sending(`UPDATE jobs SET state='ready', claim_token=NULL, lease_until=NULL`)},
		{"done to ready", false, sending(settle("sent", "ok"), end("done"), `UPDATE jobs SET state='ready', finished_at=NULL`)},
		{"held to running", false, []string{job("1", "normal", "effect"), `UPDATE jobs SET state='held', finished_at='` + T1 + `'`, claimA}},
		{"ready to done", false, []string{job("1", "normal", "internal"), `UPDATE jobs SET state='done', finished_at='` + T1 + `'`}},
		{"ready to failed", false, []string{job("1", "normal", "internal"), `UPDATE jobs SET state='failed', finished_at='` + T1 + `'`}},
		{"attempts fall", false, b(`UPDATE jobs SET attempts=0`)},
		{"attempts rise without a claim", false, b(`UPDATE jobs SET attempts=attempts+1`)},
		{"claim without an attempt", false, []string{job("1", "normal", "effect"), strings.Replace(claimA, "attempts+1", "attempts", 1)}},
		{"sending with another token", false, b(seq, strings.Replace(send, tokA, tokB, 1))},
		{"sending under a ready job", false, []string{job("1", "normal", "effect"), eff("1", "e", "1", ckA, "fake"), seq, send}},
		{"sending after expiry", false, b(seq, strings.Replace(send, T1, "2027-02-01T00:00:00.000000000Z", 1))},
		{"sending after the lease", false, b(seq, strings.Replace(send, T1, "2026-12-01T00:00:31.000000000Z", 1))},
		{"sending without taking a number", false, b(send)},
		{"sending with a number from before", false, b(seq, seq, strings.Replace(send, "(SELECT effect_seq FROM job_state)", "1", 1))},
		{"two effects on one number", false, b(eff("1", "f", "1", ckB, "fake"), seq, send)},
		{"seq changed later", false, sending(`UPDATE job_effects SET seq=7`)},
		{"sending_at changed later", false, sending(`UPDATE job_effects SET sending_at='` + T0 + `'`)},
		{"token changed later", false, sending(`UPDATE job_effects SET claim_token='` + tokB + `'`)},
		{"effect_seq jumps by two", false, []string{`UPDATE job_state SET effect_seq=2`}},
		{"effect_seq falls", false, []string{seq, `UPDATE job_state SET effect_seq=0`}},
		{"effect_seq falls with a restore", false, []string{restore, `UPDATE job_state SET effect_seq=3, restored_at='` + T9 + `'`}},
		{"effect_seq jumps with the old restore instant", false, []string{restore, `UPDATE job_state SET effect_seq=20, restored_at='` + T1 + `'`}},
		{"restored_at goes back", false, []string{restore, `UPDATE job_state SET restored_at='` + T0 + `'`}},
		{"restored_at removed", false, []string{restore, `UPDATE job_state SET restored_at=NULL`}},
		{"mark_id changed without a restore", false, []string{`UPDATE job_state SET mark_id='` + tokB + `'`, `UPDATE job_state SET mark_id='` + tokA + `'`}},
		{"mark_id first set", true, []string{`UPDATE job_state SET mark_id='` + tokB + `'`}},
		{"mark_id removed", false, []string{`UPDATE job_state SET mark_id='` + tokB + `', restored_at='` + T1 + `'`, `UPDATE job_state SET mark_id=NULL, restored_at='` + T9 + `'`}},
		{"second job_state row", false, []string{`INSERT INTO job_state(id,effect_seq) VALUES(2,0)`}},
		{"job_state deleted", false, []string{`DELETE FROM job_state`}},
		{"effect job due before the restore", false, []string{restore, job("1", "normal", "effect")}},
		{"webhook event from before the restore", false, []string{restore, wh}},
		{"same webhook event again", false, []string{wh, wh}},
		{"same webhook event, DO NOTHING hides nothing", false, []string{wh, wh + ` ON CONFLICT DO NOTHING`}},
		{"job id 0", false, []string{job("0", "normal", "effect")}},
		{"job id -1", false, []string{job("-1", "normal", "effect")}},
		{"job without expiry (effect)", false, []string{strings.Replace(job("1", "normal", "effect"), "'"+T9+"'", "NULL", 1)}},
		{"job inserted as done", false, []string{strings.Replace(job("1", "normal", "internal"), "'ready'", "'done'", 1)}},
		// REPLACE, on all four tables
		{"INSERT OR REPLACE job by id", false, []string{job("1", "normal", "effect"), rep(job("1", "ai", "effect"))}},
		{"INSERT OR REPLACE job by key", false, []string{job("1", "normal", "effect"), strings.Replace(rep(job("2", "ai", "effect")), "'k2'", "'k1'", 1)}},
		{"INSERT OR REPLACE effect", false, sending(rep(eff("1", "e", "1", ckA, "fake")))},
		{"INSERT OR REPLACE webhook", false, []string{wh, rep(wh)}},
		{"INSERT OR REPLACE job_state", false, []string{`INSERT OR REPLACE INTO job_state(id,effect_seq) VALUES(1,0)`}},
		{"UPDATE OR REPLACE job key", false, []string{job("1", "normal", "effect"), job("2", "normal", "effect"), `UPDATE OR REPLACE jobs SET dedupe_key='k1' WHERE id=2`}},
		{"UPDATE OR REPLACE job id", false, []string{job("1", "normal", "effect"), job("2", "normal", "effect"), `UPDATE OR REPLACE jobs SET id=1 WHERE id=2`}},
		{"UPDATE OR REPLACE effect seq", false, b(eff("1", "f", "1", ckB, "fake"), seq, strings.Replace(send, "job_id=1", "effect_key='e'", 1), strings.Replace(strings.Replace(send, "UPDATE", "UPDATE OR REPLACE", 1), "job_id=1", "effect_key='f'", 1))},
		{"UPDATE OR REPLACE effect key", false, b(eff("1", "f", "1", ckB, "fake"), `UPDATE OR REPLACE job_effects SET effect_key='e' WHERE effect_key='f'`)},
		{"UPDATE OR REPLACE effect rowid", false, b(eff("1", "f", "1", ckB, "fake"), `UPDATE OR REPLACE job_effects SET rowid=1 WHERE effect_key='f'`)},
		{"UPDATE OR REPLACE webhook", false, []string{wh, strings.Replace(wh, strings.Repeat("c", 64), strings.Repeat("d", 64), 1), `UPDATE OR REPLACE job_webhook_events SET event_hash='` + strings.Repeat("c", 64) + `' WHERE event_hash='` + strings.Repeat("d", 64) + `'`}},
		{"webhook rowid changed", false, []string{wh, `UPDATE job_webhook_events SET rowid=5`}},
		{"webhook REPLACE by id", false, []string{wh, strings.Replace(strings.Replace(rep(wh), "(source", "(id,source", 1), "VALUES('s','"+strings.Repeat("c", 64), "VALUES(1,'s','"+strings.Repeat("d", 64), 1)}},
		{"webhook UPDATE OR REPLACE rowid", false, []string{wh, strings.Replace(wh, strings.Repeat("c", 64), strings.Repeat("d", 64), 1), `UPDATE OR REPLACE job_webhook_events SET rowid=1 WHERE rowid=2`}},
		{"UPDATE OR REPLACE job_state", false, []string{`UPDATE OR REPLACE job_state SET id=1, effect_seq=5`}},
		// the review's C4, C5, C6 rules
		{"send with the number the restore raised to", false, b(restoreF, send)},
		{"floor above the counter", false, []string{`UPDATE job_state SET floor_seq=5`}},
		{"floor moves without a restore", false, []string{seq, `UPDATE job_state SET floor_seq=1`}},
		{"floor falls", false, []string{restoreF, `UPDATE job_state SET effect_seq=12, floor_seq=3, restored_at='` + T9 + `'`}},
		{"restored_at at the same instant with a new floor", false, []string{restoreF, `UPDATE job_state SET effect_seq=12, floor_seq=12, restored_at='` + T1 + `'`}},
		{"second key in an ai job", false, ext(aiB, eff("1", "f", "1", ckB, "ai"))},
		{"checks fall", false, sending(settle("unknown", "crash"), `UPDATE job_effects SET checks=checks+1`, `UPDATE job_effects SET checks=0`)},
		{"checks jump by two", false, sending(settle("unknown", "crash"), `UPDATE job_effects SET checks=checks+2`)},
		{"done with every key not sent (not_connected last)", false, sending(settle("not_sent", "not_connected"), end("done"))},
		{"done after one key sent, a second only planned", false, b(eff("1", "f", "1", ckB, "fake"), seq, strings.Replace(send, "job_id=1", "effect_key='e'", 1), `UPDATE job_effects SET state='sent', code='ok', settled_at='`+T1+`' WHERE effect_key='e'`, end("done"))},
		{"effect job done with no effect row", false, []string{job("1", "normal", "effect"), claimA, end("done")}},
		{"failures jump by two", false, b(`UPDATE jobs SET failures=failures+2`)},
		{"failures fall", false, b(`UPDATE jobs SET failures=failures+1`, `UPDATE jobs SET failures=0`)},
		{"seven failures", false, b(`UPDATE jobs SET failures=7`)},
		// must work
		{"send after a restore with a new number", true, b(restoreF, seq, send)},
		{"restored_at one nanosecond later with a new floor", true, []string{restoreF, `UPDATE job_state SET effect_seq=12, floor_seq=12, restored_at='2026-12-01T00:00:10.000000001Z'`}},
		{"failure counted", true, b(`UPDATE jobs SET failures=failures+1`)},
		{"checks rise by one", true, sending(settle("unknown", "crash"), `UPDATE job_effects SET checks=checks+1`, `UPDATE job_effects SET checks=checks+1`)},
		{"normal end", true, sending(settle("sent", "ok"), end("done"))},
		{"attempt 2 after not_connected", true, sending(settle("not_sent", "not_connected"), eff("1", "e", "2", ckA, "fake"))},
		{"attempt 2 sent", true, sending(settle("not_sent", "not_connected"), eff("1", "e", "2", ckA, "fake"), seq, send, settle("sent", "ok"), end("done"))},
		{"not connected, then failed", true, sending(settle("not_sent", "not_connected"), end("failed"))},
		{"rejected, then failed (push)", true, ext(pushB, settle("not_sent", "rejected"), end("failed"))},
		{"refused, then failed (ai)", true, ext(aiB, settle("not_sent", "refused"), end("failed"))},
		{"unknown, then found", true, sending(settle("unknown", "crash"), end("unknown"), settle("sent", "ok"))},
		{"unknown, then absent", true, sending(settle("unknown", "crash"), end("unknown"), settle("not_sent", "absent"))},
		{"checks counted on an unknown effect", true, sending(settle("unknown", "crash"), `UPDATE job_effects SET checks=checks+1`)},
		{"expired with the planned one closed first", true, []string{job("1", "normal", "effect"), eff("1", "e", "1", ckA, "fake"), settle("not_sent", "expired"), expire("1")}},
		{"lease renewed", true, b(`UPDATE jobs SET lease_until='2026-12-01T00:00:40.000000000Z'`)},
		{"claimed again by another owner", true, b(strings.Replace(claimA, tokA, tokB, 1))},
		{"back to ready after not_connected", true, sending(settle("not_sent", "not_connected"), `UPDATE jobs SET state='ready', claim_token=NULL, lease_until=NULL, next_at='`+T9+`'`)},
		{"prune a done job", true, sending(settle("sent", "ok"), end("done"), `DELETE FROM job_effects`, `DELETE FROM jobs`)},
		{"prune a done job with its webhook row kept", true, sending(strings.Replace(strings.Replace(wh, "received_at)", "received_at,job_id)", 1), "'"+T0+"','"+T0+"')", "'"+T0+"','"+T0+"',1)", 1), settle("sent", "ok"), end("done"), `DELETE FROM job_effects`, `DELETE FROM jobs`)},
		{"restore raise", true, []string{restore, `UPDATE job_state SET effect_seq=effect_seq+1`}},
		{"restore changes mark_id", true, []string{`UPDATE job_state SET mark_id='` + tokB + `', effect_seq=4, restored_at='` + T1 + `'`}},
		{"DB-only job due before the restore", true, []string{restore, job("1", "normal", "internal")}},
		{"webhook prune", true, []string{wh, `DELETE FROM job_webhook_events`}},
	}
}

var jobsTemplate struct {
	sync.Once
	path string
	err  error
}

// newJobsDB copies a once-migrated database so 150 cases do not migrate 150 times.
func newJobsDB(t *testing.T) *sql.DB {
	t.Helper()
	jobsTemplate.Do(func() {
		dir, err := os.MkdirTemp("", "jobs-template")
		if err != nil {
			jobsTemplate.err = err
			return
		}
		jobsTemplate.path = filepath.Join(dir, "t.db")
		d, err := db.Open(jobsTemplate.path)
		if err == nil {
			err = db.Migrate(d, filepath.Join("..", "..", "migrations"))
		}
		if err == nil {
			_, err = d.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		}
		if d != nil {
			d.Close()
		}
		jobsTemplate.err = err
	})
	if jobsTemplate.err != nil {
		t.Fatal(jobsTemplate.err)
	}
	b, err := os.ReadFile(jobsTemplate.path)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "case.db")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func n1(d *sql.DB, q string) int {
	var n int
	d.QueryRow(q).Scan(&n)
	return n
}

func TestJobSQLCases(t *testing.T) {
	refused, allowed := 0, 0
	for _, c := range cases() {
		d := newJobsDB(t)
		var err error
		for i, s := range c.steps {
			var r sql.Result
			r, err = d.Exec(s)
			last := i == len(c.steps)-1
			if err != nil && !last {
				t.Errorf("%s: step %d failed early: %v", c.name, i, err)
				break
			}
			if err == nil && last {
				if n, _ := r.RowsAffected(); n == 0 && !strings.HasPrefix(s, "DELETE FROM job_effects WHERE 0") {
					t.Errorf("%s: last step touched no row", c.name)
				}
			}
		}
		if (err == nil) != c.ok {
			t.Errorf("WRONG %s: ok wanted %v, got %v", c.name, c.ok, err)
		} else if c.ok {
			allowed++
		} else {
			refused++
		}
		d.Close()
	}
	t.Logf("JOB SQL: refused=%d allowed=%d", refused, allowed)
	if refused < 100 || allowed < 15 {
		t.Fatalf("the case table shrank: refused=%d allowed=%d", refused, allowed)
	}
}

// What a resolved job ends as: found is done, absent is failed and stays listed (C5).
func TestJobUnknownResolution(t *testing.T) {
	for _, tc := range []struct{ settle, want, code string }{
		{settle("sent", "ok"), "done", "resolved"},
		{settle("not_sent", "absent"), "failed", "absent"},
	} {
		d := newJobsDB(t)
		steps := []string{job("1", "normal", "effect"), eff("1", "e", "1", ckA, "fake"), claimA, seq, send, settle("unknown", "crash"), end("unknown"), tc.settle}
		for _, s := range steps {
			if _, err := d.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		var st, code string
		d.QueryRow(`SELECT state, code FROM jobs WHERE id = 1`).Scan(&st, &code)
		if st != tc.want || code != tc.code {
			t.Errorf("after %q the job is %s/%s, want %s/%s", tc.settle, st, code, tc.want, tc.code)
		}
		d.Close()
	}
}

// Dropping any one trigger must turn at least one case red: no trigger is dead weight.
func TestJobSQLTriggersMatter(t *testing.T) {
	d0 := newJobsDB(t)
	var names []string
	rows, _ := d0.Query(`SELECT name FROM sqlite_master WHERE type='trigger' AND name LIKE 'job%' ORDER BY 1`)
	for rows.Next() {
		var s string
		rows.Scan(&s)
		names = append(names, s)
	}
	rows.Close()
	d0.Close()
	if len(names) < 20 {
		t.Fatalf("expected the job triggers, found %d", len(names))
	}
	// One migrated copy per trigger, and every case runs in a transaction that is
	// rolled back (the trigger is dropped once, outside the case; a DROP inside every case made each one reload the schema), so a case starts
	// from the same clean database as before. A fresh copy per trigger and case
	// took 377 s under -race (GYST-200 CI); the assertions are unchanged.
	for _, tr := range names {
		broken := 0
		d := newJobsDB(t)
		d.SetMaxOpenConns(1)
		d.Exec("DROP TRIGGER " + tr)
		for _, c := range cases() {
			tx, err := d.Begin()
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range c.steps {
				if _, err = tx.Exec(s); err != nil {
					break
				}
			}
			if (err == nil) != c.ok {
				broken++
			} else if c.ok && strings.HasPrefix(c.name, "unknown, then") {
				var n int
				tx.QueryRow(`SELECT count(*) FROM jobs WHERE state='unknown'`).Scan(&n)
				if n != 0 {
					broken++
				}
			}
			tx.Rollback()
		}
		d.Close()
		if broken == 0 {
			t.Errorf("no case notices that trigger %s is gone", tr)
		}
		t.Logf("without %s: %d cases change", tr, broken)
	}
}
