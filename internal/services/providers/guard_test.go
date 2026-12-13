package providers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-217: every provider request goes through providers.go (guarded client,
// fixed errors). This scan fails if another non-test file in the package
// makes a request itself.
var bypassCalls = map[string]bool{"Do": true, "Get": true, "Head": true, "Post": true, "PostForm": true, "RoundTrip": true}

func bypasses(name, src string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return []string{"parse: " + err.Error()}
	}
	var found []string
	for _, imp := range file.Imports {
		if imp.Path.Value == `"net"` {
			found = append(found, "imports net")
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.CallExpr:
			if sel, ok := v.Fun.(*ast.SelectorExpr); ok && bypassCalls[sel.Sel.Name] {
				found = append(found, "calls "+sel.Sel.Name)
			}
		case *ast.SelectorExpr:
			if id, ok := v.X.(*ast.Ident); ok && id.Name == "http" && (v.Sel.Name == "DefaultClient" || v.Sel.Name == "DefaultTransport") {
				found = append(found, "uses http."+v.Sel.Name)
			}
		case *ast.CompositeLit:
			if sel, ok := v.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Client" {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "http" {
					found = append(found, "builds http.Client")
				}
			}
		}
		return true
	})
	return found
}

func TestOnlyProvidersGoMakesRequests(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal("no source files")
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "providers.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if found := bypasses(f, string(src)); len(found) > 0 {
			t.Errorf("%s bypasses the guarded client: %v", f, found)
		}
	}
}

func TestGuardFlagsPlantedBypass(t *testing.T) {
	const planted = `package providers
import ("net"; "net/http")
func x() { http.DefaultClient.Do(nil); _ = http.Client{}; _, _ = http.Get("x"); _ = net.IP{}; _ = http.DefaultTransport }`
	if found := bypasses("planted.go", planted); len(found) < 5 {
		t.Fatalf("planted bypass found only %v", found)
	}
}
