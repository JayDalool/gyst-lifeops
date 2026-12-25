package guard

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-339: the dev-only scripted Secretary must not be reachable from a
// production build. These checks run in the plain build and with
// -tags devscripted, and read files only (no Go build is needed).

const (
	devscriptedImport = "lifeops-tracker/internal/devscripted"
	devscriptedTag    = "devscripted"
	devscriptedFlag   = "GYST_DEV_SCRIPTED_SECRETARY"
)

// buildLine returns the //go:build expression of a Go file ("" when it has none).
func buildLine(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "//go:build ") {
			return strings.TrimPrefix(line, "//go:build ")
		}
		if strings.HasPrefix(line, "package ") {
			return ""
		}
	}
	return ""
}

// onlyWithTag: the expression compiles the file only when the tag is set.
// Deliberately strict: exactly the tag, so "!devscripted" or an "||" never passes.
func onlyWithTag(expr string) bool { return strings.TrimSpace(expr) == devscriptedTag }

func goFiles(t *testing.T, root string, dirs ...string) []string {
	t.Helper()
	var out []string
	for _, d := range dirs {
		_ = filepath.WalkDir(filepath.Join(root, d), func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() && strings.HasSuffix(p, ".go") {
				out = append(out, p)
			}
			return nil
		})
	}
	return out
}

// No Go file outside the package may import it unless the file itself is built
// only with the tag, or the plain build would carry the scripted code.
func TestOnlyTaggedFilesImportTheScriptedPackage(t *testing.T) {
	root := filepath.Join("..", "..")
	found := 0
	// The root package (main.go and siblings) is scanned too, so an untagged
	// import there is refused by this test as well as by the compiler.
	rootFiles, _ := filepath.Glob(filepath.Join(root, "*.go"))
	for _, p := range append(goFiles(t, root, "cmd", "internal", "scripts"), rootFiles...) {
		if strings.Contains(filepath.ToSlash(p), "internal/devscripted/") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) != devscriptedImport {
				continue
			}
			found++
			if !onlyWithTag(buildLine(t, p)) {
				t.Errorf("%s imports internal/devscripted but is not built only with -tags devscripted", p)
			}
		}
	}
	if found == 0 {
		t.Error("no file imports internal/devscripted; the guard would pass vacuously")
	}
}

// The package itself has no file in the plain build, tests included.
func TestScriptedPackageHasNoPlainBuildFile(t *testing.T) {
	dir := filepath.Join("..", "devscripted")
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	if len(files) == 0 {
		t.Fatal("internal/devscripted has no Go file")
	}
	for _, p := range files {
		if !onlyWithTag(buildLine(t, p)) {
			t.Errorf("%s would compile in the plain build", p)
		}
	}
	if others, _ := filepath.Glob(filepath.Join(dir, "*")); len(others) != len(files) {
		t.Error("internal/devscripted holds a file that is not Go; keep the package to tagged Go files")
	}
}

// Build and deploy files never use the tag or the switch. check.yml may name
// the tag, on go vet and go test lines only, and never the switch.
func TestBuildAndDeployFilesNeverUseTheScriptedTagOrFlag(t *testing.T) {
	root := filepath.Join("..", "..")
	var files []string
	for _, name := range []string{"Dockerfile", "docker-compose.yml", "Makefile", "run.ps1", ".env.example"} {
		files = append(files, filepath.Join(root, name))
	}
	_ = filepath.WalkDir(filepath.Join(root, "scripts"), func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	if _, err := os.Stat(filepath.Join(root, "Dockerfile")); err != nil {
		t.Fatal("Dockerfile not found; the guard would pass vacuously")
	}
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue // not every repo checkout has every file (run.ps1, scripts)
		}
		text := strings.ToLower(string(raw))
		if strings.Contains(text, devscriptedTag) || strings.Contains(text, strings.ToLower(devscriptedFlag)) {
			t.Errorf("%s names the devscripted tag or the dev switch", p)
		}
	}
	// A .go file under scripts/ that mentions it is covered above (all files).
	ci, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "check.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(ci), "\n") {
		low := strings.ToLower(line)
		if strings.Contains(low, strings.ToLower(devscriptedFlag)) {
			t.Errorf("check.yml:%d names the dev switch", i+1)
		}
		if strings.Contains(low, devscriptedTag) && !strings.Contains(low, "go vet") && !strings.Contains(low, "go test") {
			t.Errorf("check.yml:%d names the devscripted tag outside a go vet or go test line", i+1)
		}
	}
}

// The scripted package never reaches the network by itself: it is an
// in-process transport only (c3). Selectors are read from the syntax tree, so a
// comment that names one is not a hit.
func TestScriptedPackageNeverDialsOrUsesDefaultClients(t *testing.T) {
	banned := map[string]map[string]bool{
		"net":  {"Dial": true, "DialTimeout": true, "DialTCP": true, "DialUDP": true, "Listen": true, "LookupHost": true, "LookupIP": true},
		"http": {"DefaultTransport": true, "DefaultClient": true, "Get": true, "Post": true, "Head": true, "PostForm": true, "ListenAndServe": true},
	}
	files, _ := filepath.Glob(filepath.Join("..", "devscripted", "*.go"))
	if len(files) == 0 {
		t.Fatal("no files to check")
	}
	for _, p := range files {
		if strings.HasSuffix(p, "_test.go") {
			continue // a test may swap the default transport to prove it is not used
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok && banned[x.Name][sel.Sel.Name] {
					t.Errorf("%s uses %s.%s", p, x.Name, sel.Sel.Name)
				}
			}
			return true
		})
	}
}

// The checks above must fail on a planted violation, or they guard nothing.
func TestScriptedGuardHelpersSeeViolations(t *testing.T) {
	if onlyWithTag("!devscripted") || onlyWithTag("") || onlyWithTag("devscripted || linux") {
		t.Fatal("a plain-build expression passed as tagged")
	}
	if !onlyWithTag("devscripted") {
		t.Fatal("the tagged expression was refused")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "x.go")
	if err := os.WriteFile(p, []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if buildLine(t, p) != "" {
		t.Fatal("an untagged file reported a build line")
	}
}

// GYST-323: the synthetic mail source exists only in the scripted build. These
// names must appear in no Go file that the plain build compiles, so no route,
// handler or tool list of a normal build can reach the fixture. The fixture
// file itself must carry exactly the devscripted tag. The scan reads syntax
// trees, so a comment that names one is not a hit.
func TestScriptedMailFixtureIsOnlyInTaggedFiles(t *testing.T) {
	root := filepath.Join("..", "..")
	names := map[string]bool{"devScriptedMail": true, "newDevScriptedMail": true, "UseDevScriptedMail": true}
	rootFiles, _ := filepath.Glob(filepath.Join(root, "*.go"))
	found := 0
	for _, p := range append(goFiles(t, root, "cmd", "internal", "scripts"), rootFiles...) {
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		hit := false
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && names[id.Name] {
				hit = true
			}
			return true
		})
		if !hit {
			continue
		}
		found++
		if !onlyWithTag(buildLine(t, p)) {
			t.Errorf("%s names the scripted mail fixture but is not built only with -tags devscripted", p)
		}
	}
	if found == 0 {
		t.Error("no file names the scripted mail fixture; the guard would pass vacuously")
	}
}
