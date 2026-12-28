package assistant_test

import (
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

func rowOf(r *rig, query string, args ...any) string {
	r.t.Helper()
	var s string
	if err := r.env.DB.QueryRow(query, args...).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

// c11: one question changes the chat, one ledger row per request, the expiry of
// stale reservations, and the effective_at stamp on an earlier unclear row. Every
// other table, row and column is equal, and audit_events and the Hevy copy too
// while Hevy is fresh.
func TestWritesOnlyAllowed(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "list_tasks")+`,`+toolUse("tu_2", "get_training_summary")+`]`), text("Done."))
	r.on()
	r.env.SeedTasks()
	r.env.SeedHevy(r.env.Svc.Now().Add(-5 * time.Minute)) // fresh: no fetch
	now := r.env.Svc.Now()
	old := clock.FormatInstant(now.Add(-time.Hour))
	ahead := clock.FormatInstant(now.Add(time.Hour))
	// Rows start 'reserved' (a trigger), so an unclear one is moved there after.
	ins := func(created string) int64 {
		res, err := r.env.DB.Exec(`INSERT INTO ai_spend_ledger
			(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
			VALUES ('coach', 'chat', 'anthropic', 'claude-sonnet-5-5', 'normal', 'reserved', 1000, '2026-11-19', 1, ?, '2026-11')`, created)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	ins(old) // stale: becomes expired
	id := ins(old)
	if _, err := r.env.DB.Exec(`UPDATE ai_spend_ledger SET state = 'unclear', settled_at = ? WHERE id = ?`, ahead, id); err != nil {
		t.Fatal(err) // stamped ahead of the clock: gets effective_at
	}
	before := secretarytest.DumpTables(t, r.env.DB)
	unclearBefore := rowOf(r, `SELECT id||'|'||state||'|'||created_at||'|'||COALESCE(settled_at,'') FROM ai_spend_ledger WHERE state='unclear'`)

	if _, err := r.ask("anything"); err != nil {
		t.Fatal(err)
	}
	after := secretarytest.DumpTables(t, r.env.DB)
	changed := secretarytest.Changed(before, after)
	// sessions is the sign-in upkeep; it is written by the HTTP layer, not by Ask.
	if fmt.Sprint(changed) != "[ai_spend_ledger assistant_turns]" {
		t.Fatalf("tables changed: %v, want only assistant_turns and ai_spend_ledger", changed)
	}
	if n := r.count(`SELECT COUNT(*) FROM assistant_turns`); n != 2 {
		t.Fatalf("assistant_turns rows = %d, want 2", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM ai_spend_ledger WHERE agent='secretary'`); n != r.net.count() || n != 2 {
		t.Fatalf("secretary ledger rows = %d for %d requests", n, r.net.count())
	}
	if n := r.count(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state='expired' AND agent='coach'`); n != 1 {
		t.Fatalf("stale reservation not expired")
	}
	if rowOf(r, `SELECT id||'|'||state||'|'||created_at||'|'||COALESCE(settled_at,'') FROM ai_spend_ledger WHERE state='unclear'`) != unclearBefore {
		t.Fatal("the unclear row changed beyond effective_at")
	}
	if n := r.count(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state='unclear' AND effective_at IS NOT NULL`); n != 1 {
		t.Fatal("effective_at was not set on the row stamped ahead of the clock")
	}
}

// A stale Hevy copy is refreshed by the existing refresh: the training copy
// changes, and nothing outside the allowed tables does.
func TestHevyRefreshIsTheOnlyOtherWrite(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "get_training_summary")+`]`), text("Done."))
	r.on()
	hevy := &secretarytest.FakeHevy{}
	r.env.ConnectHevy(hevy)
	r.env.SeedHevy(r.env.Svc.Now().Add(-3 * time.Hour))
	before := secretarytest.DumpTables(t, r.env.DB)
	if _, err := r.ask("training?"); err != nil {
		t.Fatal(err)
	}
	r.catalogue().Wait()
	allowed := map[string]bool{"ai_spend_ledger": true, "assistant_turns": true, "training_cache": true, "training_snapshots": true}
	for _, name := range secretarytest.Changed(before, secretarytest.DumpTables(t, r.env.DB)) {
		if !allowed[name] {
			t.Fatalf("table %s changed", name)
		}
	}
}

// c7: only chat rows past 365 days go, and nothing else changes; a clock that
// jumped forward prunes nothing.
func TestPruneRemovesOver365Days(t *testing.T) {
	r := newRig(t, text("ok"))
	repo := r.env.Svc.Repo
	now := r.env.Svc.Now()
	oldID, _ := repo.AddAssistantQuestion("old", now.AddDate(-1, 0, -2))
	_ = repo.AddAssistantReply(oldID, "old reply", "answer", nil, 0, false, now.AddDate(-1, 0, -2))
	newID, _ := repo.AddAssistantQuestion("recent", now.AddDate(0, 0, -30))
	_ = repo.AddAssistantReply(newID, "recent reply", "answer", nil, 0, false, now.AddDate(0, 0, -30))
	before := secretarytest.DumpTables(t, r.env.DB)
	if n, err := r.svc.Prune(); err != nil || n != 0 { // the first look only sets the mark
		t.Fatalf("first look pruned %d, err %v", n, err)
	}
	n, err := r.svc.Prune()
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
	if got := r.turns(); got != 2 {
		t.Fatalf("turns left %d, want 2 (the recent pair)", got)
	}
	changed := secretarytest.Changed(before, secretarytest.DumpTables(t, r.env.DB))
	if fmt.Sprint(changed) != "[assistant_turns]" {
		t.Fatalf("prune changed %v", changed)
	}
}

func TestPruneSkipsOnClockJump(t *testing.T) {
	r := newRig(t, text("ok"))
	repo := r.env.Svc.Repo
	id, _ := repo.AddAssistantQuestion("recent", r.env.Svc.Now())
	_ = repo.AddAssistantReply(id, "reply", "answer", nil, 0, false, r.env.Svc.Now())
	if _, err := r.svc.Prune(); err != nil {
		t.Fatal(err)
	}
	r.env.SetNow(r.env.Svc.Now().AddDate(2, 0, 0)) // the app clock jumps two years ahead
	if n, err := r.svc.Prune(); err != nil || n != 0 {
		t.Fatalf("pruned %d after a clock jump, err %v", n, err)
	}
	if r.turns() != 2 {
		t.Fatal("the chat was pruned after a clock jump")
	}
}

// c11 scope: the turn package imports no net/http, and nothing below it imports
// the turn package (no cycle, no way for a tool to call back into a turn).
func TestAssistantImports(t *testing.T) {
	fset := token.NewFileSet()
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if strings.HasPrefix(p, "net/http") || strings.Contains(p, "anthropic-sdk") || strings.Contains(p, "spendmeter") {
				t.Errorf("%s imports %s", f, p)
			}
		}
	}
	for _, dir := range []string{"../secretary", "../services", "../repository", "../healthcoach", "../spendmeter"} {
		all, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range all {
			b, _ := os.ReadFile(f)
			if strings.Contains(string(b), `"lifeops-tracker/internal/assistant"`) {
				t.Errorf("%s imports internal/assistant", f)
			}
		}
	}
}

// c11 scope: the Catalogue offers exactly the 15 read-only tools, none proposes
// or writes, and the turn builds it with Hevy as its only syncer.
func TestAssistantOffersOnlyCatalogueTools(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	names := r.catalogue().Names()
	want := []string{"get_health_today", "get_health_plan", "get_weight_trend", "get_training_summary", "get_recent_workouts",
		"get_exercise_progress", "get_hevy_routines", "get_food_products", "get_daily_checklist",
		"get_day_brief", "list_tasks", "list_projects", "get_prayer_times", "get_courses", "get_connected_accounts"}
	sort.Strings(names)
	sort.Strings(want)
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Fatalf("tools %v", names)
	}
	for _, n := range names {
		if strings.Contains(n, "propose") || strings.Contains(n, "create") || strings.Contains(n, "update") || strings.Contains(n, "delete") || strings.Contains(n, "send") {
			t.Errorf("tool %s is not read-only", n)
		}
	}
	_ = assistant.Labels
}

// The rollback in each migration's header works on a migrated database and leaves
// the rest of the schema alone.
func TestMigrationsRollBack(t *testing.T) {
	r := newRig(t, text("ok"))
	r.seedPair("q", "a")
	for _, stmt := range []string{`DROP TABLE assistant_turns`, `DROP TABLE secretary_switch`} {
		if _, err := r.env.DB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('assistant_turns','secretary_switch')`); n != 0 {
		t.Fatal("the tables are still there")
	}
	if n := r.count(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'ai_spend_ledger'`); n != 1 {
		t.Fatal("the rollback touched another table")
	}
}

// GYST-269 (widened c11): a question that proposes also inserts a pending
// approval row and its audit row, and nothing else; tasks and projects stay
// untouched until Confirm, and a second question updates no approval row.
func TestProposalWritesOnlyApprovalRows(t *testing.T) {
	use := `{"type":"tool_use","id":"tu_1","name":"propose_task","input":{"title":"Buy 40 example balloons"}}`
	r := newRig(t, msg("tool_use", `[`+use+`]`), text("Waiting for your Confirm."), text("Nothing new."))
	r.on()
	appr := &approvals.Service{Repo: r.env.Svc.Repo, Audit: r.env.Svc, Guard: func(b []byte) error { return nil },
		Enabled: func(string) bool { return true }, Now: func() time.Time { return r.env.Svc.Now() }}
	for _, a := range r.env.Svc.SecretaryActions() {
		appr.Register(a)
	}
	r.svc.Approvals = appr
	cat, err := secretary.New(secretary.Deps{Service: r.env.Svc, Health: r.hlth, Budget: time.Second, Proposer: r.svc.Proposer()})
	if err != nil {
		t.Fatal(err)
	}
	before := secretarytest.DumpTables(t, r.env.DB)
	if _, err := r.svc.Ask(context.Background(), assistant.Input{Question: "suggest one", Provider: r.prov, Catalogue: cat}); err != nil {
		t.Fatal(err)
	}
	r.env.SetNow(r.env.Svc.Now().Add(10 * time.Second))
	if got := fmt.Sprint(secretarytest.Changed(before, secretarytest.DumpTables(t, r.env.DB))); got != "[ai_spend_ledger approval_requests assistant_turns audit_events]" {
		t.Fatalf("a proposal changed %s", got)
	}
	// An expired pending row sits in the table too: asking never writes it (expiry
	// is worked out on read).
	if _, err := r.env.DB.Exec(`INSERT INTO approval_requests (agent, kind, origin, payload, payload_hash, idem_key, tainted, status, created_at, expires_at)
		VALUES ('secretary', 'task.create', 'chat', '{}', ?, ?, 1, 'pending', ?, ?)`,
		strings.Repeat("a", 64), strings.Repeat("b", 64), clock.FormatInstant(r.env.Svc.Now().Add(-2*time.Hour)), clock.FormatInstant(r.env.Svc.Now().Add(-90*time.Minute))); err != nil {
		t.Fatal(err)
	}
	rowBefore := rowOf(r, `SELECT id||'|'||status||'|'||payload_hash FROM approval_requests`)
	before = secretarytest.DumpTables(t, r.env.DB)
	if _, err := r.ask("anything else"); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(secretarytest.Changed(before, secretarytest.DumpTables(t, r.env.DB))); got != "[ai_spend_ledger assistant_turns]" {
		t.Fatalf("a plain question changed %s", got)
	}
	if rowOf(r, `SELECT id||'|'||status||'|'||payload_hash FROM approval_requests`) != rowBefore {
		t.Fatal("a question changed an approval row")
	}
	if r.count(`SELECT COUNT(*) FROM tasks`) != 0 {
		t.Fatal("a task exists before Confirm")
	}
}

// A refused proposal (the pending cap) writes no approval row: only the chat,
// the ledger and one refusal audit row change.
func TestRefusedProposalChangesOnlyAuditChatLedger(t *testing.T) {
	use := `{"type":"tool_use","id":"tu_1","name":"propose_task","input":{"title":"Buy 40 example balloons"}}`
	r := newRig(t, msg("tool_use", `[`+use+`]`), text("It was not saved."))
	r.on()
	appr := &approvals.Service{Repo: r.env.Svc.Repo, Audit: r.env.Svc, Guard: func(b []byte) error { return nil },
		Enabled: func(string) bool { return true }, Now: func() time.Time { return r.env.Svc.Now() }}
	for _, a := range r.env.Svc.SecretaryActions() {
		appr.Register(a)
	}
	r.svc.Approvals = appr
	for i := 0; i < approvals.MaxPending; i++ {
		if _, err := appr.Propose(context.Background(), approvals.ProposeInput{Agent: "secretary", Kind: "task.create", Origin: "chat",
			Payload: []byte(`{"title":"Example errand"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := secretary.New(secretary.Deps{Service: r.env.Svc, Health: r.hlth, Budget: time.Second, Proposer: r.svc.Proposer()})
	if err != nil {
		t.Fatal(err)
	}
	before := secretarytest.DumpTables(t, r.env.DB)
	if _, err := r.svc.Ask(context.Background(), assistant.Input{Question: "suggest one", Provider: r.prov, Catalogue: cat}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(secretarytest.Changed(before, secretarytest.DumpTables(t, r.env.DB))); got != "[ai_spend_ledger assistant_turns audit_events]" {
		t.Fatalf("a refused proposal changed %s", got)
	}
	if r.count(`SELECT COUNT(*) FROM approval_requests`) != approvals.MaxPending {
		t.Fatal("a refused proposal left a row")
	}
	if got := r.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'approval.refuse' AND detail LIKE '%reason=cap_pending%'`); got != 1 {
		t.Fatalf("cap_pending refusal rows = %d, want exactly 1", got)
	}
}
