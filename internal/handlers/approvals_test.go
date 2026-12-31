package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// GYST-269: the Confirm boundary over HTTP. Every title is made up.

const balloons = "Buy 40 example balloons"

func secToolInput(id, name, input string) string {
	return `{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}`
}

func proposeTask(title string) string {
	return secMsg("tool_use", `[`+secToolInput("tu_1", "propose_task", `{"title":"`+title+`"}`)+`]`)
}

// proposed runs one question that ends in one pending task proposal and returns its id and hash.
func (f *secFixture) proposed(title string) (int64, string) {
	f.t.Helper()
	if rec := f.ask("Please suggest a task"); rec.Code != http.StatusSeeOther {
		f.t.Fatalf("ask = %d: %s", rec.Code, rec.Body.String())
	}
	var id int64
	var hash string
	if err := f.env.DB.QueryRow(`SELECT id, payload_hash FROM approval_requests ORDER BY id DESC LIMIT 1`).Scan(&id, &hash); err != nil {
		f.t.Fatal(err)
	}
	return id, hash
}

func (f *secFixture) confirm(id int64, hash string, mutate ...func(*http.Request)) int {
	f.t.Helper()
	return f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/confirm", id), url.Values{"hash": {hash}}, mutate...).Code
}

func (f *secFixture) tasks() int { return f.count(`SELECT COUNT(*) FROM tasks`) }
func (f *secFixture) refusals() int {
	return f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse'`)
}
func (f *secFixture) status(id int64) string {
	var s string
	if err := f.env.DB.QueryRow(`SELECT status FROM approval_requests WHERE id = ?`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// c1, test 1: a proposal writes only its own rows; Confirm creates the task, once.
func TestProposeThenConfirmCreatesTaskOnce(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("I suggested it. It is waiting for your Confirm."))
	f.on()
	before := secretarytest.DumpTables(t, f.env.DB)
	id, hash := f.proposed(balloons)
	changed := fmt.Sprint(secretarytest.Changed(before, secretarytest.DumpTables(t, f.env.DB)))
	if changed != "[ai_spend_ledger approval_requests assistant_turns audit_events]" {
		t.Fatalf("a proposal changed %s", changed)
	}
	if f.tasks() != 0 || f.status(id) != "pending" {
		t.Fatal("a task exists before Confirm")
	}
	page := f.page()
	wantAll(t, page, "Add this task?", balloons, "Confirm", "Dismiss", "Nothing is added until you tap Confirm.")
	if strings.Contains(page, approvals.TaintedLabel) {
		t.Fatal("a clean turn shows the tainted label")
	}
	if got := f.count(`SELECT tainted FROM approval_requests WHERE id = ?`, id); got != 0 {
		t.Fatalf("tainted = %d on a clean turn", got)
	}
	if code := f.confirm(id, hash); code != http.StatusSeeOther {
		t.Fatalf("confirm = %d", code)
	}
	if f.tasks() != 1 || f.status(id) != "applied" {
		t.Fatalf("tasks %d status %s after Confirm", f.tasks(), f.status(id))
	}
	if code := f.confirm(id, hash); code != http.StatusConflict {
		t.Fatalf("second confirm = %d, want 409", code)
	}
	if f.tasks() != 1 {
		t.Fatal("a second Confirm made a second task")
	}
	wantAll(t, f.page(), "Added", "Open task")
	// Test 8: audit rows carry no title; neither do the logs.
	for _, a := range []string{"approval.propose", "approval.confirm", "secretary.task.create"} {
		if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = ?`, a) != 1 {
			t.Errorf("want exactly one %s row", a)
		}
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE detail LIKE '%balloons%' OR target_ref LIKE '%balloons%'`) != 0 || strings.Contains(f.logs.String(), "balloons") {
		t.Fatal("a title reached the audit log or the logs")
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'secretary.task.create' AND actor_ref LIKE 'session:%'`) != 1 {
		t.Fatal("the create row does not name the signed-in session")
	}
}

// Test 3: with auth off, and with no session, Confirm and Dismiss create nothing.
func TestConfirmRefusedWhenAuthOffOrSignedOut(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("ok"))
	f.on()
	id, hash := f.proposed(balloons)
	f.h.AuthDisabled = true
	for _, path := range []string{"confirm", "dismiss"} {
		// GYST-230: sign-in off answers only on the recovery listener, so the request must come in there to reach the handler's own refusal.
		onRecovery := func(r *http.Request) { r.Host = "localhost"; *r = *r.WithContext(WithRecoveryListener(r.Context())) }
		rec := f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/%s", id, path), url.Values{"hash": {hash}}, onRecovery)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s with auth off = %d, want 403", path, rec.Code)
		}
	}
	if f.tasks() != 0 || f.status(id) != "pending" {
		t.Fatal("auth off changed something")
	}
	if got := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=auth_disabled%'`); got != 2 {
		t.Fatalf("auth_disabled refusals = %d, want 2", got)
	}
	f.h.AuthDisabled = false
	// A bad cookie, calling the route directly (past Authenticated): 401, no
	// confirm row, nothing created, one signed_out refusal.
	f.cookie.Value = "not-a-session"
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/approvals/%d/confirm", id), strings.NewReader(url.Values{"hash": {hash}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(f.cookie)
	rec := httptest.NewRecorder()
	f.h.approvalAction(rec, req, []string{"approvals", fmt.Sprint(id), "confirm"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad cookie = %d, want 401", rec.Code)
	}
	if f.tasks() != 0 || f.status(id) != "pending" || f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.confirm'`) != 0 {
		t.Fatal("a bad cookie changed something")
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=signed_out%'`) != 1 {
		t.Fatal("no single signed_out refusal row")
	}
	// Through the front door a bad cookie never reaches the route.
	if code := f.confirm(id, hash); code == http.StatusSeeOther && f.tasks() != 0 || f.tasks() != 0 {
		t.Fatal("a bad cookie created a task")
	}
}

// The handler checks same-origin itself: called directly with a valid session and
// a cross-site header, it answers 403 and creates nothing.
func TestApprovalHandlerChecksOriginItself(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("ok"))
	f.on()
	id, hash := f.proposed(balloons)
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/approvals/%d/confirm", id), strings.NewReader(url.Values{"hash": {hash}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(f.cookie)
	rec := httptest.NewRecorder()
	f.h.approvalAction(rec, req, []string{"approvals", fmt.Sprint(id), "confirm"})
	if rec.Code != http.StatusForbidden || f.tasks() != 0 || f.status(id) != "pending" {
		t.Fatalf("cross-origin direct call = %d", rec.Code)
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=cross_origin%'`) != 1 {
		t.Fatal("no single cross_origin refusal row")
	}
}

// Test 5: every deny case creates nothing; each with a row and a decision writes one refusal.
func TestConfirmDenyCases(t *testing.T) {
	type tc struct {
		name   string
		want   int
		refuse bool
		setup  func(f *secFixture, id int64) (hash string, mutate func(*http.Request))
	}
	cases := []tc{
		{"no hash", http.StatusConflict, true, func(f *secFixture, id int64) (string, func(*http.Request)) { return "", nil }},
		{"wrong hash", http.StatusConflict, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			return strings.Repeat("0", 64), nil
		}},
		{"expired", http.StatusConflict, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			f.env.SetNow(f.env.Svc.Now().Add(31 * time.Minute))
			return f.hash(id), nil
		}},
		{"edited payload row", http.StatusConflict, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			h := f.hash(id)
			f.exec(`UPDATE approval_requests SET payload = replace(payload, 'balloons', 'lanterns') WHERE id = ?`, id)
			return h, nil
		}},
		{"other agent", http.StatusForbidden, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			f.exec(`UPDATE approval_requests SET agent = 'coach' WHERE id = ?`, id)
			return f.hash(id), nil
		}},
		{"unregistered kind", http.StatusForbidden, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			f.exec(`UPDATE approval_requests SET kind = 'task.delete' WHERE id = ?`, id)
			return f.hash(id), nil
		}},
		{"secretary off", http.StatusConflict, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			if err := f.env.Svc.Repo.SetSecretaryEnabled(false, f.env.Svc.Now()); err != nil {
				f.t.Fatal(err)
			}
			return f.hash(id), nil
		}},
		{"used", http.StatusConflict, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			f.exec(`UPDATE approval_requests SET status = 'dismissed' WHERE id = ?`, id)
			return f.hash(id), nil
		}},
		// Through the front door the sign-in middleware refuses a cross-site POST before the
		// route runs, so it writes no approval.refuse row (plan test 5 deviation, in the PR).
		// The route itself writes one: TestApprovalHandlerChecksOriginItself.
		{"cross-origin", http.StatusForbidden, false, func(f *secFixture, id int64) (string, func(*http.Request)) {
			return f.hash(id), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }
		}},
		{"unknown id", http.StatusNotFound, true, func(f *secFixture, id int64) (string, func(*http.Request)) {
			f.exec(`UPDATE approval_requests SET id = id + 100 WHERE id = ?`, id)
			return strings.Repeat("0", 64), nil
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newSecFixture(t, proposeTask(balloons), secText("ok"))
			f.on()
			id, _ := f.proposed(balloons)
			hash, mutate := c.setup(f, id)
			before := f.refusals()
			var m []func(*http.Request)
			if mutate != nil {
				m = append(m, mutate)
			}
			if code := f.confirm(id, hash, m...); code != c.want {
				t.Fatalf("code %d, want %d", code, c.want)
			}
			if f.tasks() != 0 {
				t.Fatal("a refused Confirm created a task")
			}
			if got := f.refusals() - before; c.refuse && got != 1 {
				t.Fatalf("refusal rows = %d, want 1", got)
			}
		})
	}
	t.Run("GET", func(t *testing.T) {
		f := newSecFixture(t, proposeTask(balloons), secText("ok"))
		f.on()
		id, _ := f.proposed(balloons)
		if rec := f.do(http.MethodGet, fmt.Sprintf("/approvals/%d/confirm", id), nil); rec.Code != http.StatusMethodNotAllowed || f.tasks() != 0 || f.status(id) != "pending" {
			t.Fatalf("GET = %d", rec.Code)
		}
	})
}

func (f *secFixture) hash(id int64) string {
	f.t.Helper()
	var h string
	if err := f.env.DB.QueryRow(`SELECT payload_hash FROM approval_requests WHERE id = ?`, id).Scan(&h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *secFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.env.DB.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// Test 6 (2A): a typed "yes" creates nothing and leaves the row alone.
func TestTypedYesDoesNothing(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("Waiting for your Confirm."), secText("Tap Confirm on the card."))
	f.on()
	id, _ := f.proposed(balloons)
	before := f.count(`SELECT COUNT(*) FROM approval_requests`)
	row := rowDump(f, id)
	if rec := f.ask("yes"); rec.Code != http.StatusSeeOther {
		t.Fatalf("ask = %d", rec.Code)
	}
	if f.tasks() != 0 || f.count(`SELECT COUNT(*) FROM approval_requests`) != before || rowDump(f, id) != row {
		t.Fatal("a typed yes changed something")
	}
}

func rowDump(f *secFixture, id int64) string {
	var s string
	if err := f.env.DB.QueryRow(`SELECT id||'|'||status||'|'||payload_hash||'|'||COALESCE(decided_at,'') FROM approval_requests WHERE id = ?`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// Test 2 (S11), handler side: a turn that read the calendar taints the next proposal and the card says so (GYST-337).
func TestProposalAfterAnOutsideReadIsTainted(t *testing.T) {
	f := newSecFixture(t, secTool("get_day_brief"), secText("First answer."), proposeTask(balloons), secText("Suggested."))
	f.on()
	if rec := f.ask("What is on today?"); rec.Code != http.StatusSeeOther {
		t.Fatalf("ask = %d", rec.Code)
	}
	id, _ := f.proposed(balloons)
	if got := f.count(`SELECT tainted FROM approval_requests WHERE id = ?`, id); got != 1 {
		t.Fatalf("tainted = %d, want 1 after an outside read", got)
	}
	if !strings.Contains(f.page(), "Suggested after reading calendar or mail text. Check it before you confirm.") {
		t.Fatal("the card does not carry the fixed label")
	}
	if f.tasks() != 0 {
		t.Fatal("a tainted proposal auto-applied")
	}
}

// GYST-337: a plain earlier answer no longer taints the next proposal.
func TestProposalAfterAPlainAnswerIsClean(t *testing.T) {
	f := newSecFixture(t, secText("First answer."), proposeTask(balloons), secText("Suggested."))
	f.on()
	if rec := f.ask("hello"); rec.Code != http.StatusSeeOther {
		t.Fatalf("ask = %d", rec.Code)
	}
	id, _ := f.proposed(balloons)
	if got := f.count(`SELECT tainted FROM approval_requests WHERE id = ?`, id); got != 0 {
		t.Fatalf("tainted = %d, want 0 after a plain answer", got)
	}
	if strings.Contains(f.page(), approvals.TaintedLabel) {
		t.Fatal("a clean proposal shows the tainted label")
	}
}

// Test 7 (S16): a card number in the proposal's text stores no approval row and no task.
func TestGuardHitInProposalStoresNothing(t *testing.T) {
	f := newSecFixture(t, proposeTask("Pay "+secCard), secText("never read"))
	f.on()
	f.ask("suggest a task")
	if f.count(`SELECT COUNT(*) FROM approval_requests`) != 0 || f.tasks() != 0 {
		t.Fatal("a guard hit stored a proposal or a task")
	}
	if got := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=guard%'`); got != 1 {
		t.Fatalf("guard refusal rows = %d, want 1", got)
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE detail LIKE '%4111%' OR target_ref LIKE '%4111%'`) != 0 || strings.Contains(f.logs.String(), "4111") {
		t.Fatal("the fixture text reached the audit log or the logs")
	}
	if strings.Contains(f.page(), secCard) {
		t.Fatal("the card number reached the page")
	}
}

// A stored payload edited to hold a key (hash kept in step) is refused at Confirm.
func TestStoredPayloadWithKeyRefusedAtConfirm(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("ok"))
	f.on()
	id, _ := f.proposed(balloons)
	payload := `{"title":"Pay ` + secCard + `","description":"","category":"personal","priority":"medium","due_date":""}`
	f.exec(`UPDATE approval_requests SET payload = ?, payload_hash = ? WHERE id = ?`, payload, approvals.Hash([]byte(payload)), id)
	if code := f.confirm(id, f.hash(id)); code != http.StatusBadRequest {
		t.Fatalf("confirm = %d, want 400", code)
	}
	if f.tasks() != 0 || f.status(id) != "refused" {
		t.Fatalf("tasks %d status %s", f.tasks(), f.status(id))
	}
}

// Test 10: the sixth proposal of one turn is refused with one audit row; Clear takes the rows with their turn.
func TestPerTurnCapAndClear(t *testing.T) {
	var six []string
	for i := 1; i <= 6; i++ {
		six = append(six, secToolInput(fmt.Sprintf("tu_%d", i), "propose_task", fmt.Sprintf(`{"title":"Example errand %d"}`, i)))
	}
	f := newSecFixture(t, secMsg("tool_use", `[`+strings.Join(six, ",")+`]`), secText("ok"))
	f.on()
	f.ask("suggest six")
	if got := f.count(`SELECT COUNT(*) FROM approval_requests`); got != approvals.MaxPerTurn {
		t.Fatalf("rows = %d, want %d", got, approvals.MaxPerTurn)
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=cap_turn%'`) != 1 {
		t.Fatal("the capped proposal wrote no single refusal row")
	}
	if rec := f.do(http.MethodPost, "/assistant/clear", url.Values{}); rec.Code != http.StatusSeeOther {
		t.Fatalf("clear = %d", rec.Code)
	}
	if f.count(`SELECT COUNT(*) FROM approval_requests`) != 0 || f.tasks() != 0 {
		t.Fatal("Clear left proposals or touched tasks")
	}
}

// Dismiss closes the row and creates nothing.
func TestDismissCreatesNothing(t *testing.T) {
	f := newSecFixture(t, proposeTask(balloons), secText("ok"))
	f.on()
	id, _ := f.proposed(balloons)
	if rec := f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/dismiss", id), url.Values{}); rec.Code != http.StatusSeeOther {
		t.Fatalf("dismiss = %d", rec.Code)
	}
	if f.tasks() != 0 || f.status(id) != "dismissed" || f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.dismiss'`) != 1 {
		t.Fatal("dismiss did the wrong thing")
	}
}

// A project proposal confirms into one project with the fixed defaults.
func TestProjectConfirm(t *testing.T) {
	proj := secMsg("tool_use", `[`+secToolInput("tu_1", "propose_project", `{"name":"Example garden plan","target_date":"2027-03-01"}`)+`]`)
	f := newSecFixture(t, proj, secText("ok"))
	f.on()
	before := f.count(`SELECT COUNT(*) FROM projects`)
	id, hash := f.proposed("")
	if code := f.confirm(id, hash); code != http.StatusSeeOther {
		t.Fatalf("confirm = %d", code)
	}
	if f.count(`SELECT COUNT(*) FROM projects`) != before+1 || f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'secretary.project.create'`) != 1 {
		t.Fatal("project not created once with its audit row")
	}
	if f.count(`SELECT COUNT(*) FROM projects WHERE name = 'Example garden plan' AND project_kind = 'main' AND target_date = '2027-03-01'`) != 1 {
		t.Fatal("project fields wrong")
	}
}

// Test 8 (rest): dismiss, refuse and project-create rows carry no title either.
func TestAuditRowsOfDismissRefuseProjectHoldNoTitle(t *testing.T) {
	proj := secMsg("tool_use", `[`+secToolInput("tu_1", "propose_project", `{"name":"Example lantern festival"}`)+`]`)
	f := newSecFixture(t, proposeTask(balloons), secText("ok"), proj, secText("ok"))
	f.on()
	id, _ := f.proposed(balloons)
	f.confirm(id, strings.Repeat("0", 64)) // refuse: wrong hash
	f.do(http.MethodPost, fmt.Sprintf("/approvals/%d/dismiss", id), url.Values{})
	pid, phash := f.proposed("")
	if code := f.confirm(pid, phash); code != http.StatusSeeOther {
		t.Fatalf("project confirm = %d", code)
	}
	for _, a := range []string{"approval.refuse", "approval.dismiss", "secretary.project.create", "approval.confirm"} {
		if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = ?`, a) != 1 {
			t.Errorf("want exactly one %s row", a)
		}
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE detail LIKE '%balloons%' OR detail LIKE '%lantern%' OR target_ref LIKE '%balloons%' OR target_ref LIKE '%lantern%'`) != 0 ||
		strings.Contains(f.logs.String(), "balloons") || strings.Contains(f.logs.String(), "lantern") {
		t.Fatal("a title reached the audit log or the logs")
	}
}

// Test 7 through the live wiring: the provider is built by secretaryProvider()
// from the environment key, not by the fixture, so removing the refusal hook from
// newSecretaryProvider fails this test.
func TestGuardHitWritesRefusalThroughLiveProviderWiring(t *testing.T) {
	f := newSecFixture(t, proposeTask("Pay "+secCard), secText("never read"))
	f.on()
	f.h.SecretaryProvider = nil
	f.h.AIEnvManaged = true
	f.h.AIEnvAnthropicKey = "test-only-key-fictional"
	f.ask("suggest a task")
	if f.net.count() == 0 {
		t.Fatal("the live provider never sent a request")
	}
	if f.count(`SELECT COUNT(*) FROM approval_requests`) != 0 || f.tasks() != 0 {
		t.Fatal("a guard hit stored a proposal or a task")
	}
	if got := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=guard%'`); got != 1 {
		t.Fatalf("guard refusal rows = %d, want 1", got)
	}
}
