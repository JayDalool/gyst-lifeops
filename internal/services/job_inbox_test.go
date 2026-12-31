package services

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
)

// GYST-200 J3, c3: the same provider event delivered again and again is one
// stored id, one job, one run. Fictional ids only.

var inboxNow = time.Unix(1796020000, 0)

func newInbox(t *testing.T, env *jobsEnv) *JobInbox {
	t.Helper()
	in := NewJobInbox(env.Repo, func() time.Time { return inboxNow })
	if err := in.RegisterWebhookSource(WebhookSource{Name: "probe_src", Kind: "probe.internal", Lane: "normal", Class: "internal"}); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestInboxSameEventThreeTimesIsOneJobOneRun(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	env := newJobsEnv(t)
	in := newInbox(t, env)
	at := inboxNow.Add(-time.Minute)
	var first int64
	for i := 0; i < 3; i++ {
		id, accepted, err := in.AcceptWebhook(context.Background(), "probe_src", "evt-1", at, 0)
		if err != nil {
			t.Fatal(err)
		}
		if (i == 0) != accepted {
			t.Fatalf("delivery %d accepted=%v", i, accepted)
		}
		if i == 0 {
			first = id
		} else if id != first {
			t.Fatalf("delivery %d returned job %d, want %d", i, id, first)
		}
	}
	if n1(env.DB, `SELECT count(*) FROM job_webhook_events`) != 1 || n1(env.DB, `SELECT count(*) FROM jobs`) != 1 {
		t.Fatal("more than one id row or job")
	}
	// run it: one run
	e := NewJobEngine(env.Repo, env.Mark, func() time.Time { return inboxNow }, 30*time.Second)
	probeKinds(t, e, time.Minute)
	e.SetGate(env.Gate)
	for i := 0; i < 3; i++ {
		e.ClaimAndRun(context.Background(), repository.LaneNormal)
	}
	if n1(env.DB, `SELECT count(*) FROM probe_runs`) != 1 {
		t.Fatalf("runs: %d", n1(env.DB, `SELECT count(*) FROM probe_runs`))
	}
	// due is the signed time, never receipt
	var due string
	env.DB.QueryRow(`SELECT due_at FROM jobs`).Scan(&due)
	if due != at.UTC().Format("2006-01-02T15:04:05.000000000Z") {
		t.Fatalf("due %s", due)
	}
}

// Ten goroutines over two pools on one file.
func TestInboxConcurrentTwoPools(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	d2, err := db.Open(env.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	ins := []*JobInbox{newInbox(t, env), NewJobInbox(repository.New(d2), func() time.Time { return inboxNow })}
	ins[1].RegisterWebhookSource(WebhookSource{Name: "probe_src", Kind: "probe.internal", Lane: "normal", Class: "internal"})
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted, ids := 0, map[int64]bool{}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, ok, err := ins[i%2].AcceptWebhook(context.Background(), "probe_src", "evt-race", inboxNow.Add(-time.Second), 0)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[id] = true
			if ok {
				accepted++
			}
		}(i)
	}
	wg.Wait()
	if accepted != 1 || len(ids) != 1 || n1(env.DB, `SELECT count(*) FROM job_webhook_events`) != 1 || n1(env.DB, `SELECT count(*) FROM jobs`) != 1 {
		t.Fatalf("accepted %d ids %v", accepted, ids)
	}
}

func TestInboxRefusals(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	in := newInbox(t, env)
	ctx := context.Background()
	cases := []struct {
		name   string
		source string
		id     string
		at     time.Time
		want   error
	}{
		{"unregistered source", "other", "e", inboxNow.Add(-time.Second), ErrWebhookUnknownSource},
		{"no signed time", "probe_src", "e", time.Time{}, ErrWebhookNoSignedTime},
		{"future dated", "probe_src", "e", inboxNow.Add(time.Second), ErrWebhookFuture},
		{"empty id", "probe_src", "", inboxNow.Add(-time.Second), ErrWebhookBadEventID},
		{"control character", "probe_src", "a\nb", inboxNow.Add(-time.Second), ErrWebhookBadEventID},
		{"long id", "probe_src", strings.Repeat("x", 129), inboxNow.Add(-time.Second), ErrWebhookBadEventID},
	}
	for _, c := range cases {
		if _, _, err := in.AcceptWebhook(ctx, c.source, c.id, c.at, 0); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if n1(env.DB, `SELECT count(*) FROM job_webhook_events`)+n1(env.DB, `SELECT count(*) FROM jobs`) != 0 {
		t.Fatal("a refused event left a row")
	}
	// a restore: events signed before it are refused (typed), after it accepted
	if err := env.Repo.HoldJobs(ctx, inboxNow, env.Gate.ID, 0); err != nil {
		t.Fatal(err)
	}
	before := inboxNow.Add(-time.Hour)
	if _, _, err := in.AcceptWebhook(ctx, "probe_src", "old", before, 0); !errors.Is(err, repository.ErrWebhookBeforeRestore) {
		t.Fatalf("before restore: %v", err)
	}
	in.now = func() time.Time { return inboxNow.Add(time.Hour) }
	if _, ok, err := in.AcceptWebhook(ctx, "probe_src", "new", inboxNow.Add(time.Minute), 0); err != nil || !ok {
		t.Fatalf("after restore: %v %v", ok, err)
	}
}

// The SQL, not only the Go check, refuses a pre-restore event.
func TestInboxSQLRefusesPreRestoreEvent(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	env.Repo.HoldJobs(context.Background(), inboxNow, env.Gate.ID, 0)
	_, err := env.DB.Exec(`INSERT INTO job_webhook_events (source,event_hash,event_at,received_at) VALUES ('s',?,?,?)`,
		strings.Repeat("a", 64), "2026-01-01T00:00:00.000000000Z", "2026-12-19T00:00:00.000000000Z")
	if err == nil {
		t.Fatal("SQL accepted an event older than restored_at")
	}
}

// Only a hash is stored: the provider id appears in no table.
func TestInboxStoresOnlyAHash(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	in := newInbox(t, env)
	const marker = "PROVIDER-ID-MARKER-7731"
	if _, _, err := in.AcceptWebhook(context.Background(), "probe_src", marker, inboxNow.Add(-time.Second), 0); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT group_concat(source||event_hash||event_at||received_at) FROM job_webhook_events`, `SELECT group_concat(dedupe_key||kind||origin) FROM jobs`} {
		var s string
		env.DB.QueryRow(q).Scan(&s)
		if strings.Contains(s, marker) {
			t.Fatalf("provider id stored: %s", s)
		}
	}
	var h string
	env.DB.QueryRow(`SELECT event_hash FROM job_webhook_events`).Scan(&h)
	sum := sha256.Sum256([]byte("probe_src\x00" + marker))
	if len(h) != 64 || h != hex.EncodeToString(sum[:]) {
		t.Fatalf("hash %q", h)
	}
}

// An effect job from a webhook takes the signed time for due and expiry, not now.
func TestInboxEffectJobFollowsSignedTime(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	in := NewJobInbox(env.Repo, func() time.Time { return inboxNow })
	in.RegisterWebhookSource(WebhookSource{Name: "eff_src", Kind: "probe.effect", Lane: "normal", Class: "effect", Expiry: time.Hour,
		Effects: func(h string) []repository.EffectSpec {
			return []repository.EffectSpec{{Key: "wh:" + h[:20], Adapter: "fake", ClientKey: h[:32]}}
		}})
	at := inboxNow.Add(-10 * time.Minute)
	if _, ok, err := in.AcceptWebhook(context.Background(), "eff_src", "x1", at, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	var due, exp string
	env.DB.QueryRow(`SELECT due_at, expires_at FROM jobs`).Scan(&due, &exp)
	f := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }
	if due != f(at) || exp != f(at.Add(time.Hour)) {
		t.Fatalf("due %s exp %s", due, exp)
	}
}

// ---- crash and two-process cases ----

// Not parallel (GYST-329): child-process entry point, not a real test.
func TestInboxChild(t *testing.T) {
	if os.Getenv("GYST_INBOX_CHILD") != "1" {
		t.Skip("child process only")
	}
	n := 0
	if v := os.Getenv("JOBS_KILLN"); v != "" {
		n = 1
	}
	childKillN.Store(int64(n))
	d, err := db.Open(os.Getenv("JOBS_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repo := repository.New(d)
	repo.SetJobsHook(childPoint)
	in := NewJobInbox(repo, func() time.Time { return inboxNow })
	in.RegisterWebhookSource(WebhookSource{Name: "probe_src", Kind: "probe.internal", Lane: "normal", Class: "internal"})
	_, ok, err := in.AcceptWebhook(context.Background(), "probe_src", "evt-crash", inboxNow.Add(-time.Second), 0)
	println("CHILD accepted", ok, err == nil)
}

func spawnInboxChild(path string, extra ...string) *exec.Cmd {
	c := exec.Command(os.Args[0], "-test.run=^TestInboxChild$")
	c.Env = append(os.Environ(), "GYST_INBOX_CHILD=1", "JOBS_DB="+path)
	// The race runtime sleeps 1 s at every normal exit (GORACE atexit_sleep_ms);
	// each child paid that. The parent keeps the default and any CI GORACE options.
	c.Env = append(c.Env, "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	c.Env = append(c.Env, extra...)
	return c
}

// A kill before the commit leaves none; after it, both. The next delivery makes exactly one.
func TestInboxCrashIsNoneOrBoth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		point string
		rows  int
	}{{"in_webhook_tx_job", 0}, {"in_webhook_tx", 0}, {"after_webhook_commit", 1}} {
		env := newJobsEnv(t)
		err := spawnInboxChild(env.Path, "JOBS_KILL="+tc.point, "JOBS_KILLN=1").Run()
		if err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("%s: child not killed: %v", tc.point, err)
		}
		ev, jobs := n1(env.DB, `SELECT count(*) FROM job_webhook_events`), n1(env.DB, `SELECT count(*) FROM jobs`)
		if ev != tc.rows || jobs != tc.rows {
			t.Fatalf("%s: events %d jobs %d, want %d each", tc.point, ev, jobs, tc.rows)
		}
		in := newInbox(t, env)
		if _, _, err := in.AcceptWebhook(context.Background(), "probe_src", "evt-crash", inboxNow.Add(-time.Second), 0); err != nil {
			t.Fatal(err)
		}
		if n1(env.DB, `SELECT count(*) FROM job_webhook_events`) != 1 || n1(env.DB, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatalf("%s: not exactly one afterwards", tc.point)
		}
	}
}

// Two processes: the first is stopped inside its transaction (uncommitted);
// the second delivers the same event and waits for the write lock, then sees it.
func TestInboxTwoProcessesFirstUncommitted(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	a := spawnInboxChild(env.Path, "JOBS_PAUSE=in_webhook_tx")
	a.Start()
	time.Sleep(1200 * time.Millisecond)
	in := newInbox(t, env)
	type res struct {
		ok  bool
		err error
	}
	ch := make(chan res, 1)
	go func() {
		_, ok, err := in.AcceptWebhook(context.Background(), "probe_src", "evt-crash", inboxNow.Add(-time.Second), 0)
		ch <- res{ok, err}
	}()
	time.Sleep(300 * time.Millisecond)
	a.Process.Signal(syscall.SIGCONT)
	a.Wait()
	r := <-ch
	if r.err != nil || r.ok {
		t.Fatalf("second delivery: accepted=%v err=%v (the first one's commit should win)", r.ok, r.err)
	}
	if n1(env.DB, `SELECT count(*) FROM job_webhook_events`) != 1 || n1(env.DB, `SELECT count(*) FROM jobs`) != 1 {
		t.Fatal("not exactly one")
	}
}

// ---- guard: a route may call AcceptWebhook only in a package that registers a source ----

func scanInboxCallers(fset *gotoken.FileSet, name string, src any) (calls, registers int) {
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return 1, 0
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if s, ok := c.Fun.(*ast.SelectorExpr); ok {
				switch s.Sel.Name {
				case "AcceptWebhook":
					calls++
				case "RegisterWebhookSource":
					registers++
				}
			}
		}
		return true
	})
	return
}

func TestWebhookCallersRegisterASource(t *testing.T) {
	t.Parallel()
	fset := gotoken.NewFileSet()
	type pkgCount struct{ calls, regs int }
	pkgs := map[string]*pkgCount{}
	filepath.Walk("../..", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.HasSuffix(filepath.ToSlash(p), "services/job_inbox.go") {
			return nil
		}
		c, r := scanInboxCallers(fset, p, nil)
		d := filepath.Dir(p)
		if pkgs[d] == nil {
			pkgs[d] = &pkgCount{}
		}
		pkgs[d].calls += c
		pkgs[d].regs += r
		return nil
	})
	for d, c := range pkgs {
		if c.calls > 0 && c.regs == 0 {
			t.Errorf("%s calls AcceptWebhook but registers no source", d)
		}
	}
}

func TestWebhookGuardSeesPlantedCode(t *testing.T) {
	t.Parallel()
	fset := gotoken.NewFileSet()
	bad := `package x
func route(in interface{ AcceptWebhook() }) { in.AcceptWebhook() }`
	if c, r := scanInboxCallers(fset, "bad.go", bad); c != 1 || r != 0 {
		t.Fatalf("planted call not seen: %d %d", c, r)
	}
	ok := `package x
func setup(in interface{ RegisterWebhookSource() }) { in.RegisterWebhookSource() }`
	if c, r := scanInboxCallers(fset, "ok.go", ok); c != 0 || r != 1 {
		t.Fatalf("registration not seen: %d %d", c, r)
	}
}

// Today's /api/automation/events rule is pinned and left alone (c3 is record
// only there): the same event id three times is one stored row.
func TestAutomationDuplicateRuleStaysTheSame(t *testing.T) {
	t.Parallel()
	svc, _ := autoSvc(t)
	in := AutomationEventInput{EventID: "dup-1", WorkflowID: "wf_backup", Status: "started", OccurredAt: autoPinned.Format(time.RFC3339)}
	results := []string{}
	for i := 0; i < 3; i++ {
		r, _, err := svc.RecordAutomationEvent(in, autoWF)
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, r)
	}
	if results[0] != AutomationApplied || results[1] != AutomationDuplicate || results[2] != AutomationDuplicate {
		t.Fatalf("%v", results)
	}
	rows, _ := svc.Repo.AutomationEventsForWorkflows([]string{"wf_backup"})
	if len(rows) != 1 {
		t.Fatalf("rows %d", len(rows))
	}
}

var _ = sql.ErrNoRows
