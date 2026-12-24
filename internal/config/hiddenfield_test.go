package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// fmt cannot call Format, String or LogValue on a value it reaches through an
// unexported struct field, so it prints that field by reflection and every
// string inside it in full. These tests keep the secret holders out of
// unexported fields. %p and %w on a non-error stay documented exceptions
// (see redact.go): fmt never hands those to Format.

const configImport = "lifeops-tracker/internal/config"

var secretHolders = []string{"Config", "Push", "Providers", "HealthAI"}

// hiddenHolderFields parses the given sources (file name to text) and returns
// "file: Struct.field" for every unexported struct field whose type reaches
// Config, Push, Providers or HealthAI, directly, through a pointer, slice,
// array, map, channel, alias, defined type or a wrapper struct that holds one.
func hiddenHolderFields(t *testing.T, sources map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
	type unit struct {
		pkg   string
		alias string // local name of the config import, "" if none
		file  *ast.File
		name  string
	}
	var units []unit
	for name, src := range sources {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		u := unit{pkg: f.Name.Name, file: f, name: name}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if path != configImport {
				continue
			}
			u.alias = "config"
			if imp.Name != nil {
				u.alias = imp.Name.Name
			}
		}
		units = append(units, u)
	}

	sensitive := map[string]bool{}
	for _, n := range secretHolders {
		sensitive["config."+n] = true
	}
	isSeed := func(u unit, e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.Ident:
			return u.pkg == "config" && slices.Contains(secretHolders, x.Name)
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			return ok && u.alias != "" && id.Name == u.alias && slices.Contains(secretHolders, x.Sel.Name)
		}
		return false
	}
	// refs walks type positions only (never field names or selectors' right side).
	var refs func(u unit, e ast.Expr) bool
	refs = func(u unit, e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.Ident:
			return sensitive[u.pkg+"."+x.Name]
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			return ok && u.alias != "" && id.Name == u.alias && sensitive["config."+x.Sel.Name]
		case *ast.StarExpr:
			// fmt prints a pointer below the top level as an address, so a pointer
			// to a wrapper is safe; a pointer to a holder itself is still refused.
			return isSeed(u, x.X)
		case *ast.ParenExpr:
			return refs(u, x.X)
		case *ast.ArrayType:
			return refs(u, x.Elt)
		case *ast.Ellipsis:
			return x.Elt != nil && refs(u, x.Elt)
		case *ast.ChanType:
			return refs(u, x.Value)
		case *ast.MapType:
			return refs(u, x.Key) || refs(u, x.Value)
		case *ast.IndexExpr:
			return refs(u, x.X) || refs(u, x.Index)
		case *ast.StructType:
			for _, f := range x.Fields.List {
				if refs(u, f.Type) {
					return true
				}
			}
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for _, u := range units {
			for _, d := range u.file.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, sp := range gd.Specs {
					ts, ok := sp.(*ast.TypeSpec)
					if !ok || sensitive[u.pkg+"."+ts.Name.Name] {
						continue
					}
					if refs(u, ts.Type) {
						sensitive[u.pkg+"."+ts.Name.Name] = true
						changed = true
					}
				}
			}
		}
	}

	var bad []string
	for _, u := range units {
		ast.Inspect(u.file, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok {
				return true
			}
			for _, fld := range st.Fields.List {
				if !refs(u, fld.Type) {
					continue
				}
				if len(fld.Names) == 0 { // embedded: the type name is the field name
					if name := embeddedName(fld.Type); name != "" && !isExportedName(name) {
						bad = append(bad, u.name+": embedded "+name)
					}
					continue
				}
				for _, nm := range fld.Names {
					if !nm.IsExported() {
						bad = append(bad, u.name+": field "+nm.Name)
					}
				}
			}
			return true
		})
	}
	sort.Strings(bad)
	return bad
}

func embeddedName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return embeddedName(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func isExportedName(s string) bool { return s != "" && unicode.IsUpper([]rune(s)[0]) }

func TestHiddenFieldGuardFindsUnsafeFixtures(t *testing.T) {
	// Synthetic sources only; no value of any kind appears in them.
	cases := map[string]string{
		"direct":    `package a; import "lifeops-tracker/internal/config"; type S struct{ cfg config.Config }`,
		"pointer":   `package a; import "lifeops-tracker/internal/config"; type S struct{ p *config.Push }`,
		"slice":     `package a; import "lifeops-tracker/internal/config"; type S struct{ l []config.Providers }`,
		"map":       `package a; import "lifeops-tracker/internal/config"; type S struct{ m map[string]config.HealthAI }`,
		"array":     `package a; import "lifeops-tracker/internal/config"; type S struct{ a [2]config.Config }`,
		"alias":     `package a; import "lifeops-tracker/internal/config"; type A = config.Config; type S struct{ a A }`,
		"defined":   `package a; import "lifeops-tracker/internal/config"; type A config.Providers; type S struct{ a A }`,
		"wrapper":   `package a; import "lifeops-tracker/internal/config"; type W struct{ Cfg config.Config }; type S struct{ w W }`,
		"nested":    `package a; import "lifeops-tracker/internal/config"; type W struct{ Cfg config.Config }; type V struct{ W W }; type S struct{ v []V }`,
		"embedded":  `package a; import "lifeops-tracker/internal/config"; type lower config.Config; type S struct{ lower }`,
		"renamed":   `package a; import cfg "lifeops-tracker/internal/config"; type S struct{ c cfg.Config }`,
		"inpackage": `package config; type S struct{ c Config }`,
	}
	for name, src := range cases {
		if got := hiddenHolderFields(t, map[string]string{name + ".go": src}); len(got) == 0 {
			t.Errorf("%s: the guard missed an unexported holder", name)
		}
	}
	safe := map[string]string{
		"exported":   `package a; import "lifeops-tracker/internal/config"; type S struct{ Cfg config.Config }`,
		"other":      `package a; type Config struct{}; type S struct{ c Config }`,
		"wrapperPtr": `package a; import "lifeops-tracker/internal/config"; type W struct{ Cfg config.Config }; type S struct{ w *W }`,
		"plain":      `package a; type S struct{ name string; n int }`,
	}
	for name, src := range safe {
		if got := hiddenHolderFields(t, map[string]string{name + ".go": src}); len(got) != 0 {
			t.Errorf("%s: false positive %v", name, got)
		}
	}
}

func TestNoUnexportedFieldHoldsTheConfigTypes(t *testing.T) {
	root := "../.."
	sources := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "artifacts":
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			raw, err := readSource(path)
			if err != nil {
				return err
			}
			sources[path] = raw
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) < 10 {
		t.Fatalf("scanned only %d files; the walk is broken", len(sources))
	}
	for _, b := range hiddenHolderFields(t, sources) {
		t.Errorf("an unexported field can print a secret holder in full: %s", b)
	}
}

// The holders themselves keep every value in an exported field, and every
// secret-named exported field is a plain string, so Format and LogValue on the
// holder are the only ways to print it.
func TestHoldersKeepSecretsInExportedPlainStrings(t *testing.T) {
	for _, v := range []any{Config{}, Push{}, Providers{}, HealthAI{}} {
		typ := reflect.TypeOf(v)
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				t.Errorf("%s.%s is unexported; fmt would print it in full", typ.Name(), f.Name)
				continue
			}
			lower := strings.ToLower(f.Name)
			for _, w := range []string{"key", "token", "hash"} {
				if strings.Contains(lower, w) && f.Type.Kind() == reflect.Bool {
					continue // a flag such as GeneratePasswordHash is not a value
				}
				if strings.Contains(lower, w) && f.Type.Kind() != reflect.String {
					t.Errorf("%s.%s holds a secret in a %s, not a plain string", typ.Name(), f.Name, f.Type)
				}
			}
		}
	}
}

func readSource(path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}
