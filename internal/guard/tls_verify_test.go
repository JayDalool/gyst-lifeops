package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// GYST-325 c2: outbound HTTPS is verified by Go's defaults with the system
// roots. No production file may turn verification off or build its own TLS
// configuration (a pinned pool, a custom verifier, a minimum version tweak that
// grows into one): a new need goes through review with a line here.

func tlsViolations(rel string, src []byte) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		return []string{rel + ": does not parse"}
	}
	var out []string
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, `"`) == "crypto/tls" {
			out = append(out, rel+": imports crypto/tls")
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if x.Name == "InsecureSkipVerify" || x.Name == "TLSClientConfig" || x.Name == "VerifyPeerCertificate" || x.Name == "VerifyConnection" {
				out = append(out, rel+": names "+x.Name)
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && id.Name == "tls" && x.Sel.Name == "Config" {
				out = append(out, rel+": names tls.Config")
			}
		}
		return true
	})
	return out
}

func TestNoProductionFileChangesTLSVerification(t *testing.T) {
	root := repoRoot(t)
	files, err := guardedGoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range files {
		src, err := readFile(root + "/" + rel)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range tlsViolations(rel, src) {
			t.Error(v)
		}
	}
}

func TestTLSGuardCatchesPlantedConfigs(t *testing.T) {
	for name, src := range map[string]string{
		"skip verify": `package x; import "net/http"; var _ = &http.Transport{}; var c = struct{ InsecureSkipVerify bool }{true}`,
		"tls config":  `package x; import "crypto/tls"; var c = &tls.Config{}`,
		"transport":   `package x; import "net/http"; var t = &http.Transport{TLSClientConfig: nil}`,
	} {
		if len(tlsViolations("x.go", []byte(src))) == 0 {
			t.Errorf("%s: not caught", name)
		}
	}
	if v := tlsViolations("x.go", []byte(`package x; import "net/http"; var c = &http.Client{}`)); len(v) != 0 {
		t.Errorf("plain client flagged: %v", v)
	}
}
