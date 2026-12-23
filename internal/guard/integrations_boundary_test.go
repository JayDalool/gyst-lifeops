package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// GYST-291 C1a: the OAuth flow's secrets stay on its side of the line. The
// Secretary, the assistant and approvals never import the credential seal, the
// OAuth library or a provider package, and never name the types that open a
// credential or make a provider call (the "mail text reaches the AI only under
// Jay's four conditions" rule starts here: no path from these packages to a
// token).

var boundaryPackages = []string{"internal/secretary", "internal/assistant", "internal/approvals"}

var boundaryImports = []string{
	"lifeops-tracker/internal/sealbox", "golang.org/x/oauth2", "lifeops-tracker/internal/providers/google", "lifeops-tracker/internal/providers/zoho", "lifeops-tracker/internal/providers/zohosend",
}

var boundaryNames = map[string]bool{
	"CredentialStore": true, "Integrations": true, "NewScopedClient": true, "OAuthProvider": true,
	"OAuthStates": true, "OAuthConnector": true, "ClientPair": true,
}

func boundaryViolations(t *testing.T, dir string) []string {
	t.Helper()
	var bad []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			for _, b := range boundaryImports {
				if path == b || strings.HasPrefix(path, b+"/") {
					bad = append(bad, e.Name()+" imports "+path)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && boundaryNames[id.Name] {
				bad = append(bad, e.Name()+" names "+id.Name)
			}
			return true
		})
	}
	return bad
}

func TestSecretaryAssistantAndApprovalsStayOutsideTheCredentialFlow(t *testing.T) {
	for _, p := range boundaryPackages {
		if bad := boundaryViolations(t, filepath.Join("..", "..", p)); len(bad) > 0 {
			t.Errorf("%s: %v", p, bad)
		}
	}
}

// The guard must fail on a planted import and a planted name.
func TestBoundaryGuardSeesAPlantedImportAndName(t *testing.T) {
	dir := t.TempDir()
	src := "package x\nimport _ \"golang.org/x/oauth2\"\nvar _ = CredentialStore{}\n"
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if bad := boundaryViolations(t, dir); len(bad) != 2 {
		t.Fatalf("violations = %v", bad)
	}
}

// The OAuth library is imported by exactly one production file, and only its
// core package: never oauth2/google, jws or jwt (the vet of GYST-291).
func TestOnlyTheTokenFilesImportTheOAuthLibrary(t *testing.T) {
	root := filepath.Join("..", "..")
	var importers []string
	for _, dir := range []string{"cmd", "internal", "scripts"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			f, perr := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
			if perr != nil {
				t.Errorf("parse %s: %v", p, perr)
				return nil
			}
			for _, imp := range f.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if strings.HasPrefix(path, "golang.org/x/oauth2") {
					rel, _ := filepath.Rel(root, p)
					importers = append(importers, filepath.ToSlash(rel)+" "+path)
				}
			}
			return nil
		})
	}
	want := map[string]bool{
		"internal/services/oauth_connect.go golang.org/x/oauth2":  true,
		"internal/services/oauth_exchange.go golang.org/x/oauth2": true,
	}
	for _, got := range importers {
		if !want[got] {
			t.Errorf("unexpected import of the OAuth library: %s", got)
		}
		delete(want, got)
	}
	for missing := range want {
		t.Errorf("expected import not found: %s", missing)
	}
}

// The match value and the exchange are the only files that may touch secrets
// of the flow: oauth_match.go reads the match key with the sealbox helpers and
// never calls Reveal.
func TestMatchFileNeverRevealsASecret(t *testing.T) {
	p := filepath.Join("..", "services", "oauth_match.go")
	f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(revealCallers(token.NewFileSet(), f)) != 0 {
		t.Error("oauth_match.go calls Reveal")
	}
	if !revealAllowed["internal/services/oauth_exchange.go"] || revealAllowed["internal/services/oauth_match.go"] || revealAllowed["internal/services/oauth_connect.go"] || revealAllowed["internal/services/oauth_probe.go"] {
		t.Error("the Reveal allow-list for the OAuth files changed")
	}
}

// GYST-291 C1a keeps the service-level Disconnect and the repository's
// DeleteAccount (the reviewer's orphan-row test and plan tests 7, 8, 10, 11
// exercise them), but no route or handler may reach them yet: the route, the
// picker, the label "second" and revokeFollowUp belong to C1b. Only the
// services' own Disconnect may call DeleteAccount, and nothing outside tests
// and the connector calls Disconnect.
func TestNoRouteOrHandlerReachesDisconnectOrDeleteAccountInC1a(t *testing.T) {
	root := filepath.Join("..", "..")
	allowed := map[string]bool{
		"internal/services/oauth_connect.go":             true, // defines Disconnect and calls DeleteAccount
		"internal/repository/integration_connections.go": true, // defines DeleteAccount
	}
	var bad []string
	for _, dir := range []string{"cmd", "internal", "scripts"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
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
				if id, ok := n.(*ast.Ident); ok && (id.Name == "Disconnect" || id.Name == "DeleteAccount") && !allowed[rel] {
					bad = append(bad, rel+" names "+id.Name)
				}
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "integrations/disconnect") {
					bad = append(bad, rel+" has a disconnect route")
				}
				return true
			})
			return nil
		})
	}
	if len(bad) > 0 {
		t.Fatalf("C1b work reached C1a: %v", bad)
	}
}
