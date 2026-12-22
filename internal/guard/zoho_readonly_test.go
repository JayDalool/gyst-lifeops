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

// GYST-308: the Zoho mail reader reads and sends nothing. The scoped profile is
// the first wall (no write operation exists in it); this is the second: the
// reader package holds no write method and no send, move, delete or mark word.
func TestZohoReaderHasNoWriteMethod(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "internal", "providers", "zoho")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		files++
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				switch x.Sel.Name {
				case "MethodPost", "MethodPut", "MethodPatch", "MethodDelete", "Post", "PostForm":
					t.Errorf("%s uses %s", e.Name(), x.Sel.Name)
				}
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					return true
				}
				s, _ := strconv.Unquote(x.Value)
				for _, w := range []string{"POST", "PUT", "PATCH", "DELETE", "/content", "/send", "/move", "/delete", "/markread", "/flags"} {
					if strings.Contains(s, w) {
						t.Errorf("%s holds the word %q", e.Name(), w)
					}
				}
			}
			return true
		})
	}
	if files == 0 {
		t.Fatal("the Zoho reader package was not found")
	}
}
