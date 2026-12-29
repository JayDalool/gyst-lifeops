package app

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// GYST-218: the one rule for a panic in a background loop. Values are fictional.

type fakeLoopClock struct {
	t      time.Time
	waits  []time.Duration
	onWait func(ctx context.Context, n int) // called after each wait is recorded
}

func (f *fakeLoopClock) clock() loopClock {
	return loopClock{
		now: func() time.Time { return f.t },
		sleep: func(ctx context.Context, d time.Duration) {
			f.waits = append(f.waits, d)
			f.t = f.t.Add(d)
			if f.onWait != nil {
				f.onWait(ctx, len(f.waits))
			}
		},
	}
}

func loopLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestLoopPanicLogsTypeAndPlaceThenRestartsWithGrowingDelay(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, nil))
	fc := &fakeLoopClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	fc.onWait = func(_ context.Context, n int) {
		if n == 9 {
			cancel()
		}
	}
	runLoop(ctx, logger, "demo", func(context.Context) { runs++; panic("PLANTED-MARKER-loop") }, fc.clock())
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
		32 * time.Minute, time.Hour, time.Hour, time.Hour}
	if len(fc.waits) != len(want) {
		t.Fatalf("waits %v", fc.waits)
	}
	for i := range want {
		if fc.waits[i] != want[i] {
			t.Fatalf("waits %v, want %v", fc.waits, want)
		}
	}
	lines := loopLines(t, buf)
	if runs != 9 || len(lines) != 9 {
		t.Fatalf("runs %d, lines %d", runs, len(lines))
	}
	l := lines[0]
	if l["msg"] != "background loop panicked" || l["loop"] != "demo" || l["panic_type"] != "string" ||
		!strings.Contains(l["panic_at"].(string), "background_test.go:") {
		t.Fatalf("line %v", l)
	}
	if strings.Contains(buf.String(), "PLANTED-MARKER") {
		t.Fatal("the panic value reached the log")
	}
}

func TestLoopThatRanAsLongAsItsDelayResetsTheDelay(t *testing.T) {
	buf := &bytes.Buffer{}
	fc := &fakeLoopClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	runs := 0
	run := func(context.Context) {
		runs++
		if runs >= 4 { // the third run worked for a day first
			fc.t = fc.t.Add(24 * time.Hour)
		}
		panic("x")
	}
	fc.onWait = func(_ context.Context, n int) {
		if n == 5 {
			cancel()
		}
	}
	runLoop(ctx, slog.New(slog.NewJSONHandler(buf, nil)), "demo", run, fc.clock())
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, time.Minute, time.Minute}
	for i := range want {
		if fc.waits[i] != want[i] {
			t.Fatalf("waits %v, want %v", fc.waits, want)
		}
	}
}

func TestLoopStopsWaitingWhenShutdownStarts(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	startLoop(ctx, &wg, logger, "demo", func(context.Context) { panic("x") })
	time.Sleep(20 * time.Millisecond) // now in the real one-minute wait
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close would hang: the loop kept waiting after the context was cancelled")
	}
}

func TestLoopThatReturnsBeforeShutdownIsLoggedOnceNotRestarted(t *testing.T) {
	buf := &bytes.Buffer{}
	runs := 0
	fc := &fakeLoopClock{t: time.Now()}
	runLoop(context.Background(), slog.New(slog.NewJSONHandler(buf, nil)), "push", func(context.Context) { runs++ }, fc.clock())
	lines := loopLines(t, buf)
	if runs != 1 || len(lines) != 1 || lines[0]["msg"] != "background loop ended" || lines[0]["loop"] != "push" || len(fc.waits) != 0 {
		t.Fatalf("runs %d lines %v", runs, lines)
	}
	// a loop that returns because shutdown began says nothing
	buf.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	runLoop(ctx, slog.New(slog.NewJSONHandler(buf, nil)), "push", func(context.Context) { cancel() }, fc.clock())
	if buf.Len() != 0 {
		t.Fatalf("shutdown logged %q", buf.String())
	}
}

// Every goroutine the server starts must run under one written panic rule: startLoop's, or the Freshener's
// own recover (fresh.go). A new bare "go" statement would end the process on a panic again. Test files are
// skipped: they start goroutines of their own.
func TestEveryGoStatementIsGuarded(t *testing.T) {
	allowed := map[string]bool{
		"internal/app/background.go startLoop":                 true,
		"internal/secretary/fresh.go (*Freshener).EnsureFresh": true,
		// GYST-200: the lease renewal goroutine recovers and logs type and place only.
		"internal/services/jobs_engine.go (*JobEngine).Process": true,
		// GYST-200 J2: each entry names a whole function, so the test cannot tell WHICH go statement in it is
		// guarded; reviewers check by reading. Every goroutine they start recovers and logs type and place only:
		// Start -> scheduler, spawn -> worker, Close -> its wait goroutine, runOne -> the job goroutine.
		"internal/services/jobs_runner.go (*JobRunner).Start":  true,
		"internal/services/jobs_runner.go (*JobRunner).spawn":  true,
		"internal/services/jobs_runner.go (*JobRunner).Close":  true,
		"internal/services/jobs_runner.go (*JobRunner).runOne": true,
		// GYST-216: one goroutine per device send; it recovers, logs the panic type only, and sendPrayerPush joins them.
		"internal/services/push.go (*Service).sendPrayerPush": true,
	}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			return perr
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil {
				name = "(*" + recvName(fn.Recv.List[0].Type) + ")." + name
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if _, isGo := n.(*ast.GoStmt); isGo {
					key := "internal/" + filepath.ToSlash(strings.TrimPrefix(path, "../")) + " " + name
					if !allowed[key] {
						t.Errorf("unguarded go statement in %s", key)
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func recvName(e ast.Expr) string {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return "?"
}
