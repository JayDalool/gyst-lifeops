package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// GYST-199 review (code p8 #9): the guard also polices provider host literals.
// A host named in a string anywhere but its declared files is a second way to
// address a provider that the meter's routes and the adapters' pinned base URLs
// do not know about.
var providerHosts = []string{"api.anthropic.com", "api.openai.com"}

// hostDeclarations are the only production files that may name a provider host.
var hostDeclarations = map[string]bool{
	"internal/healthcoach/anthropic.go": true, // pinned Anthropic base URL
	"internal/healthcoach/openai.go":    true, // pinned OpenAI base URL
	"internal/spendmeter/meter.go":      true, // the meter's only routes
}

func hostViolations(rel string, src []byte) []string {
	if hostDeclarations[rel] {
		return nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		return []string{rel + ": does not parse"}
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, _ := strconv.Unquote(lit.Value)
		for _, h := range providerHosts {
			if strings.Contains(s, h) {
				out = append(out, rel+": names provider host "+h+" outside its declaration")
			}
		}
		return true
	})
	return out
}

func TestProviderHostsAreNamedOnlyWhereDeclared(t *testing.T) {
	root := repoRoot(t)
	files, err := guardedGoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, rel := range files {
		src, err := readFile(root + "/" + rel)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range hostViolations(rel, src) {
			t.Error(v)
		}
		seen[rel] = true
	}
	// A declaration that moved or vanished would leave the list stale.
	for rel := range hostDeclarations {
		if !seen[rel] {
			t.Errorf("declared host file %s is not in the walk", rel)
		}
	}
}

func TestHostGuardCatchesPlantedLiterals(t *testing.T) {
	for name, src := range map[string]string{
		"url":       `package x; var u = "https://api.openai.com/v1/responses"`,
		"host only": `package x; const h = "api.anthropic.com:443"`,
		"in a call": `package x; func f() { g("x", "https://api.anthropic.com") }`,
	} {
		if len(hostViolations("internal/services/x.go", []byte(src))) == 0 {
			t.Errorf("%s: planted host literal not caught", name)
		}
	}
	if len(hostViolations("internal/spendmeter/meter.go", []byte(`package x; var u = "api.openai.com"`))) != 0 {
		t.Error("a declared file was flagged")
	}
}
