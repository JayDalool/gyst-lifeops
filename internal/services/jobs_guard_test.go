package services

import (
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-200 N9: adapter code outside the engine cannot make a Permit, and the
// repository's crash hook is set by tests only. The scan is a plain AST walk;
// the planted-code cases below prove it sees a call, an alias import, a
// dot import and a struct literal.

type guardHit struct{ file, what string }

func scanPermitMint(fset *gotoken.FileSet, name string, src any) []guardHit {
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return []guardHit{{name, "parse error"}}
	}
	var hits []guardHit
	alias := ""
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, `"`) != "lifeops-tracker/internal/services/jobpermit" {
			continue
		}
		alias = "jobpermit"
		if imp.Name != nil {
			if imp.Name.Name == "." {
				hits = append(hits, guardHit{name, "dot import of jobpermit"})
			}
			alias = imp.Name.Name
		}
	}
	if alias == "" {
		return hits
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if s, ok := x.Fun.(*ast.SelectorExpr); ok {
				if id, ok := s.X.(*ast.Ident); ok && id.Name == alias && s.Sel.Name == "Mint" {
					hits = append(hits, guardHit{name, "jobpermit.Mint call"})
				}
			}
		case *ast.CompositeLit:
			if s, ok := x.Type.(*ast.SelectorExpr); ok {
				if id, ok := s.X.(*ast.Ident); ok && id.Name == alias && s.Sel.Name == "Permit" {
					hits = append(hits, guardHit{name, "jobpermit.Permit literal"})
				}
			}
		}
		return true
	})
	return hits
}

func TestOnlyTheEngineMintsPermits(t *testing.T) {
	t.Parallel()
	fset := gotoken.NewFileSet()
	var hits []guardHit
	roots := []string{"../../internal", "../../cmd", "../../main.go"}
	for _, root := range roots {
		filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			if filepath.ToSlash(p) == "../../internal/services/jobs_engine.go" || strings.Contains(filepath.ToSlash(p), "services/jobpermit/") {
				return nil
			}
			hits = append(hits, scanPermitMint(fset, p, nil)...)
			return nil
		})
	}
	for _, h := range hits {
		t.Errorf("%s: %s (only jobs_engine.go may make a Permit)", h.file, h.what)
	}
}

func TestPermitGuardSeesPlantedCode(t *testing.T) {
	fset := gotoken.NewFileSet()
	for name, src := range map[string]string{
		"call": `package x
import "lifeops-tracker/internal/services/jobpermit"
func f() { _ = jobpermit.Mint(nil) }`,
		"alias": `package x
import jp "lifeops-tracker/internal/services/jobpermit"
func f() { _ = jp.Mint(nil) }`,
		"literal": `package x
import "lifeops-tracker/internal/services/jobpermit"
func f() { _ = &jobpermit.Permit{} }`,
		"dot": `package x
import . "lifeops-tracker/internal/services/jobpermit"
func f() {}`,
	} {
		if hits := scanPermitMint(fset, name+".go", src); len(hits) == 0 {
			t.Errorf("%s: planted code not seen", name)
		}
	}
	clean := `package x
import "lifeops-tracker/internal/services/jobpermit"
func f(p *jobpermit.Permit) error { return p.Use() }`
	if hits := scanPermitMint(fset, "clean.go", clean); len(hits) != 0 {
		t.Errorf("clean adapter code flagged: %v", hits)
	}
}

// Only test files set the repository's crash hook.
func TestJobsHookSetOnlyByTests(t *testing.T) {
	var offenders []string
	filepath.Walk("../..", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		if strings.HasSuffix(filepath.ToSlash(p), "internal/repository/jobs.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "SetJobsHook(") {
			offenders = append(offenders, p)
		}
		return nil
	})
	if len(offenders) > 0 {
		t.Fatalf("SetJobsHook called outside tests: %v", offenders)
	}
}
