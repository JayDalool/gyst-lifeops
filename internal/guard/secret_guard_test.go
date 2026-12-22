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
	"internal/services/oauth_exchange.go":   true, // GYST-291: the refresh credential and client secret go to the token library, nowhere else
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

// The allowlist entry for internal/services/ai_key_move.go (K5) is a protected
// control: it exists for ONE Reveal that hands the saved AI key to the provider
// client. This test pins that: the file holds exactly one call, and a second
// call in any other file, or a second in that file, is caught by the same
// detector the guard uses.
func TestAIKeyMoveEntryIsOneRevealAndASecondIsCaught(t *testing.T) {
	const allowed = "internal/services/ai_key_move.go"
	if !revealAllowed[allowed] {
		t.Fatalf("%s is not in the allowlist: this test names the entry", allowed)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join("..", "..", allowed), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(revealCallers(fset, f)); n != 1 {
		t.Fatalf("%s has %d Reveal calls; the entry allows exactly one", allowed, n)
	}
	// The detector sees a Reveal in code that is not in the list.
	src := "package x\nfunc f(s interface{ Reveal() []byte }) { _ = s.Reveal() }\n"
	g, err := parser.ParseFile(token.NewFileSet(), "other.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(revealCallers(token.NewFileSet(), g)) != 1 {
		t.Fatal("the detector missed a Reveal call")
	}
	if revealAllowed["internal/services/other.go"] || revealAllowed["internal/handlers/ai_settings.go"] {
		t.Fatal("an unrelated file is allowed")
	}
}

// aiKeyText reveals the saved AI key. It opens the ai_key row itself, and only
// ai_settings.go may call it, so the allow-list line for ai_key_move.go stays as
// narrow as its comment (GYST-201 K4 review).
func TestOnlyAISettingsCallsAIKeyText(t *testing.T) {
	root := filepath.Join("..", "..")
	var bad []string
	_ = filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		f, perr := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if perr != nil {
			t.Errorf("parse %s: %v", rel, perr)
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "aiKeyText" && rel != "internal/services/ai_settings.go" {
					bad = append(bad, rel)
				}
			}
			return true
		})
		return nil
	})
	if len(bad) > 0 {
		t.Fatalf("aiKeyText called outside ai_settings.go: %v", bad)
	}
}
