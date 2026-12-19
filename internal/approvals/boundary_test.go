package approvals

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Test 11: the shared module reaches no model, no handler and no agent package,
// so nothing that approves can be driven from model text.
func TestApprovalsImportBoundary(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range file.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if strings.HasPrefix(p, "lifeops-tracker/") && p != "lifeops-tracker/internal/repository" && p != "lifeops-tracker/internal/clock" {
				t.Errorf("%s imports %s", f, p)
			}
			for _, bad := range []string{"net/http", "anthropic", "handlers", "assistant", "secretary", "providers"} {
				if strings.Contains(p, bad) {
					t.Errorf("%s imports %s", f, p)
				}
			}
		}
	}
}

// Test 9: nothing added by GYST-269 deletes, archives, completes or edits a task
// or project, and no Undo route exists.
func TestNothingDeletesOrEdits(t *testing.T) {
	banned := []string{"DELETE FROM", "UPDATE tasks", "UPDATE projects", "archived_at", "undo", "Undo"}
	for _, f := range []string{"action.go", "service.go", "card.go", "../repository/approval_requests.go", "../services/secretary_actions.go", "../secretary/propose.go", "../handlers/approvals.go", "../assistant/propose.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range banned {
			if strings.Contains(string(b), w) {
				t.Errorf("%s holds %q", f, w)
			}
		}
	}
}
