package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// GYST-201 K1: a sealbox.Secret prints as "[redacted]" everywhere, so the only
// way to read it is Reveal. Only these production files may call it; a new
// caller needs a line here and a reason in review. (K2 adds the scoped
// transport.)
var revealAllowed = map[string]bool{
	"internal/sealbox/sealbox.go":           true,
	"internal/services/credentials.go":      true,
	"internal/services/scoped_transport.go": true, // attaches the token to an allowed request, nowhere else
	"internal/services/ai_key_move.go":      true, // hands the saved AI key to the provider client, as AIEffective always did (K5)
}

func revealCallers(fset *token.FileSet, file *ast.File) []token.Pos {
	var out []token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Reveal" {
			out = append(out, sel.Pos())
		}
		return true
	})
	return out
}

func TestOnlyTheStoreRevealsASecret(t *testing.T) {
	root := filepath.Join("..", "..")
	var bad []string
	for _, dir := range []string{"cmd", "internal", "scripts"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, p, nil, 0)
			if perr != nil {
				t.Errorf("parse %s: %v", rel, perr)
				return nil
			}
			if !revealAllowed[rel] && len(revealCallers(fset, f)) > 0 {
				bad = append(bad, rel)
			}
			return nil
		})
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatalf("Secret.Reveal called outside the credential store: %v", bad)
	}
}

// The guard must fail on a planted caller, or it guards nothing.
func TestRevealGuardSeesAPlantedCall(t *testing.T) {
	src := "package x\nfunc f(s interface{ Reveal() []byte }) { _ = s.Reveal() }\n"
	dir := t.TempDir()
	p := filepath.Join(dir, "x.go")
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(revealCallers(fset, f)) != 1 {
		t.Fatal("a planted Reveal call was not seen")
	}
}
