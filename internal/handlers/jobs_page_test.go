package handlers

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-200 J5: the read-only job list. Fictional rows only; marker strings
// prove that no id, key or stored word reaches the page.

const (
	jT0 = "2026-12-01T00:00:00.000000000Z"
	jT1 = "2026-12-01T00:00:10.000000000Z"
	jT9 = "2026-12-31T00:00:00.000000000Z"
	jTA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	jCK = "11111111111111111111111111111111"
)

type fakeGate struct{ g services.SendsGate }

func (f fakeGate) Gate() services.SendsGate { return f.g }

func jobsHandler(t *testing.T) (*Handler, *sql.DB, *http.Cookie) {
	t.Helper()
	d := migratedTestDB(t)
	h := New(services.New(repository.New(d)), "../../web/templates")
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h.Auth = services.AuthConfig{PasswordHash: string(hash)}
	return h, d, signIn(t, h)
}

func jobsReq(t *testing.T, h *Handler, c *http.Cookie, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, nil)
	if c != nil {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.Authenticated().ServeHTTP(rec, r)
	return rec
}

func mustExec(t *testing.T, d *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := d.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// addJob inserts a ready job and walks it to state with the steps the
// triggers allow.
func addJob(t *testing.T, d *sql.DB, id int, kind, class, origin, state, code string, missed int) {
	t.Helper()
	mustExec(t, d, `INSERT INTO jobs(id,kind,lane,class,dedupe_key,subject_id,origin,state,due_at,next_at,created_at,expires_at,missed) VALUES(?,?,'normal',?,?,4242,?,'ready',?,?,?,?,?)`,
		id, kind, class, "marker-key-"+kind+"-"+string(rune(97+id)), origin, jT0, jT0, jT0, jT9, missed)
	end := func(st string) {
		mustExec(t, d, `UPDATE jobs SET state=?, code=?, claim_token=NULL, lease_until=NULL, finished_at=? WHERE id=?`, st, nullStr(code), jT1, id)
	}
	claim := func() {
		mustExec(t, d, `UPDATE jobs SET state='running', claim_token=?, lease_until=?, attempts=attempts+1 WHERE id=?`, jTA, jT9, id)
	}
	switch state {
	case "ready":
	case "running":
		claim()
	case "held", "expired":
		end(state)
	case "done", "failed":
		claim()
		end(state)
	case "unknown":
		claim()
		mustExec(t, d, `INSERT INTO job_effects(job_id,effect_key,attempt,client_key,adapter,state) VALUES(?,?,1,?,'fake','planned')`, id, "marker-effect-key-"+string(rune(97+id)), strings.Repeat(string(rune('0'+id)), 32))
		mustExec(t, d, `UPDATE job_state SET effect_seq=effect_seq+1`)
		mustExec(t, d, `UPDATE job_effects SET state='sending', seq=(SELECT effect_seq FROM job_state), claim_token=?, sending_at=? WHERE job_id=?`, jTA, jT1, id)
		mustExec(t, d, `UPDATE job_effects SET state='unknown', code='crash', settled_at=? WHERE job_id=?`, jT1, id)
		end("unknown")
	}
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func TestJobsPageNeedsSignIn(t *testing.T) {
	h, _, _ := jobsHandler(t)
	rec := jobsReq(t, h, nil, http.MethodGet, "/settings/jobs")
	if rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "/login") {
		t.Fatalf("signed out: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestJobsPageIsReadOnly(t *testing.T) {
	h, d, c := jobsHandler(t)
	addJob(t, d, 1, "recon.six_hour", "internal", "schedule", "failed", "error", 0)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		if rec := jobsReq(t, h, c, m, "/settings/jobs"); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d, want 405", m, rec.Code)
		}
	}
	sum := func() string {
		var s string
		d.QueryRow(`SELECT (SELECT group_concat(state||coalesce(code,'')||attempts||failures) FROM jobs)||(SELECT effect_seq FROM job_state)||(SELECT count(*) FROM job_effects)`).Scan(&s)
		return s
	}
	before := sum()
	rec := jobsReq(t, h, c, http.MethodGet, "/settings/jobs")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	content := rec.Body.String()
	content = content[strings.Index(content, `id="jobs-sends"`):]
	if k := strings.Index(content, "</main>"); k > 0 {
		content = content[:k] // the layout around the content has its own controls
	}
	if strings.Contains(content, "<form") || strings.Contains(content, "<button") || strings.Contains(strings.ToLower(content), `method="post"`) {
		t.Fatal("the page has a form or a button")
	}
	if sum() != before {
		t.Fatal("GET changed a row")
	}
	head := jobsReq(t, h, c, http.MethodHead, "/settings/jobs")
	// net/http drops the body of a HEAD response; the recorder does not, so only the status is pinned.
	if head.Code != 200 {
		t.Fatalf("HEAD: %d", head.Code)
	}
}

func TestJobsPageStatesAndFixedTexts(t *testing.T) {
	h, d, c := jobsHandler(t)
	h.Jobs = fakeGate{services.SendsGate{Open: true}}
	addJob(t, d, 1, "recon.six_hour", "internal", "catch_up", "done", "", 3)
	addJob(t, d, 2, "recon.six_hour", "internal", "schedule", "done", "", 0)
	addJob(t, d, 3, "probe.x", "effect", "service", "unknown", "unknown_effect", 0)
	addJob(t, d, 4, "probe.x", "internal", "service", "held", "restored", 0)
	addJob(t, d, 5, "probe.x", "internal", "service", "failed", "weird_stored_word", 0)
	addJob(t, d, 6, "probe.x", "internal", "service", "ready", "", 0)
	addJob(t, d, 7, "probe.x", "internal", "service", "expired", "", 0)
	body := jobsReq(t, h, c, http.MethodGet, "/settings/jobs").Body.String()
	for _, want := range []string{"Needs a look", "Waiting", "Six-hour runs", "Recent", "Caught up after downtime", "Runs missed before this one: 3", "On time",
		"A send may or may not have gone out", "The data was restored while this was open", "See the log for this job.", "Sends are open.", "1 send in doubt"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, never := range []string{"marker-key", "marker-effect", "4242", "weird_stored_word", strings.Repeat("3", 32), jTA, "jobs.mark", "data/", "probe.x"} {
		if strings.Contains(body, never) {
			t.Errorf("page shows %q", never)
		}
	}
}

func TestJobsPageAbsentStaysInNeedsALook(t *testing.T) {
	h, d, c := jobsHandler(t)
	addJob(t, d, 1, "probe.x", "effect", "service", "unknown", "unknown_effect", 0)
	mustExec(t, d, `UPDATE job_effects SET state='not_sent', code='absent'`)
	body := jobsReq(t, h, c, http.MethodGet, "/settings/jobs").Body.String()
	i := strings.Index(body, `id="jobs-needs-look"`)
	j := strings.Index(body, `id="jobs-waiting"`)
	if i < 0 || !strings.Contains(body[i:j], "the provider says it never got") {
		t.Fatal("an absent send is not under Needs a look")
	}
}

func TestJobsPageEmptyAndClosedStates(t *testing.T) {
	h, _, c := jobsHandler(t)
	body := jobsReq(t, h, c, http.MethodGet, "/settings/jobs").Body.String()
	for _, want := range []string{"Nothing needs a look.", "No jobs are waiting.", "No run yet.", "Nothing finished yet.", "the job runner has not started"} {
		if !strings.Contains(body, want) {
			t.Errorf("empty page missing %q", want)
		}
	}
	for reason, text := range jobsClosedText {
		if reason == "restored_clock" || reason == "not_started" {
			continue
		}
		h.Jobs = fakeGate{services.SendsGate{Open: false, Reason: reason}}
		got := jobsReq(t, h, c, http.MethodGet, "/settings/jobs").Body.String()
		// the text is HTML-escaped by the template; compare a distinctive fragment
		frag := strings.SplitN(text, ":", 2)[1][:30]
		if !strings.Contains(got, frag) || !strings.Contains(got, "restore runbook, Part E") || !strings.Contains(got, "still run") {
			t.Errorf("reason %s: closed text not shown", reason)
		}
		if strings.Contains(got, reason) {
			t.Errorf("reason code %q shown raw", reason)
		}
	}
	h.Jobs = fakeGate{services.SendsGate{Open: false, Reason: "something_new"}}
	if got := jobsReq(t, h, c, http.MethodGet, "/settings/jobs").Body.String(); !strings.Contains(got, "Sends are closed.") || strings.Contains(got, "something_new") {
		t.Error("unknown reason must fall back to a fixed sentence")
	}
	h.Jobs = fakeGate{services.SendsGate{Open: true, Held: true}}
	if got := jobsReq(t, h, c, http.MethodGet, "/settings/jobs").Body.String(); !strings.Contains(got, "will not be sent again") {
		t.Error("held restore not explained")
	}
}

func TestJobsPageEveryKnownCodeHasText(t *testing.T) {
	for code, text := range jobCodeText {
		if code != "" && text == "" {
			t.Errorf("code %q has no text", code)
		}
	}
	for _, code := range []string{"crash", "restored", "unknown_effect", "lost", "panic", "error", "store", "closed", "not_connected", "not_sent", "absent", "resolved", "mark", "late", "timeout", "status"} {
		if jobCodeText[code] == "" {
			t.Errorf("engine code %q has no fixed text", code)
		}
	}
	for s := range jobStateText {
		if jobStateText[s] == "" {
			t.Errorf("state %q", s)
		}
	}
}

func TestJobsPageReadError(t *testing.T) {
	h, d, c := jobsHandler(t)
	mustExec(t, d, `ALTER TABLE jobs RENAME TO jobs_gone`)
	rec := jobsReq(t, h, c, http.MethodGet, "/settings/jobs")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "The list could not be read") || strings.Contains(body, "jobs_gone") || strings.Contains(body, "no such table") {
		t.Fatalf("read error page: %d %.300s", rec.Code, body)
	}
	if strings.Contains(body, "Nothing needs a look") {
		t.Fatal("a read error was shown as an empty list")
	}
	if s := jobsReq(t, h, c, http.MethodGet, "/settings").Body.String(); !strings.Contains(s, "The job count could not be read.") {
		t.Fatal("Settings row hides a read error")
	}
}

func TestSettingsJobsRowCount(t *testing.T) {
	h, d, c := jobsHandler(t)
	row := func() string {
		s := jobsReq(t, h, c, http.MethodGet, "/settings").Body.String()
		i := strings.Index(s, `id="jobs-status"`)
		if i < 0 {
			t.Fatal("no jobs row on Settings")
		}
		return s[i : i+500]
	}
	if r := row(); !strings.Contains(r, "No send is in doubt.") || !strings.Contains(r, `href="/settings/jobs"`) {
		t.Fatalf("0: %s", r)
	}
	addJob(t, d, 1, "probe.x", "effect", "service", "unknown", "unknown_effect", 0)
	if r := row(); !strings.Contains(r, "<strong>1</strong> job has a send in doubt.") {
		t.Fatalf("1: %s", r)
	}
	addJob(t, d, 2, "probe.x", "effect", "service", "unknown", "unknown_effect", 0)
	if r := row(); !strings.Contains(r, "<strong>2</strong> jobs have a send in doubt.") {
		t.Fatalf("many: %s", r)
	}
}
