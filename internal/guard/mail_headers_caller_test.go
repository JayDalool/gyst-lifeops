package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// GYST-323, ADR 0017 section 9: the stored mail headers are for Jay's own request
// only. Two reads exist and each has a fixed set of callers, so no job, brief,
// export or log path can reach them:
//   - MailStore.ListHeaders is called only by ZohoMailSyncer.StoredHeaders and,
//     in a -tags devscripted build only, by the synthetic mail fixture, which
//     reads its own made-up rows back through the same store (the fixture file
//     is pinned to that tag by TestScriptedMailFixtureIsOnlyInTaggedFiles);
//   - ZohoMailSyncer.StoredHeaders is called only by the Secretary's list_mail
//     adapter in internal/handlers/assistant.go.
//
// A new caller needs a line here and a reason in review.
func TestStoredMailHeadersHaveOneReader(t *testing.T) {
	root := repoRoot(t)
	callers := map[string][]string{}
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "ListHeaders" || sel.Sel.Name == "StoredHeaders") {
					callers[sel.Sel.Name] = append(callers[sel.Sel.Name], filepath.ToSlash(rel))
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"ListHeaders":   {"internal/handlers/mail_devscripted.go", "internal/services/mail_sync.go"},
		"StoredHeaders": {"internal/handlers/assistant.go"},
	}
	for name, files := range want {
		got := callers[name]
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(files, ",") {
			t.Errorf("%s is called from %v, want only %v", name, got, files)
		}
	}
}
