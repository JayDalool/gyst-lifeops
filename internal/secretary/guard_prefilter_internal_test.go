package secretary

// GYST-258: tests for the keyword prefilter. Synthetic text only.
//
// The oracle is the regexp-only path. It exists only here: oracleOf copies a
// kwSet without anchors (so mayMatch is always true), and withoutAnchors does
// the same for every set so guardKinds runs as it did before the prefilter.
// Production code has no switch for this (TestNoPrefilterSwitch).

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
	"unicode"
)

var testKWs = []struct {
	name string
	k    *kwSet
}{
	{"licence", licenceKW}, {"password", passwordKW}, {"otp", otpKW}, {"recovery", recoveryKW},
	{"bank", bankKW}, {"sin", sinKW}, {"ssn", ssnKW}, {"drivers", driversKW},
	{"passport", passportKW}, {"healthCard", healthCardKW},
}

const maxEnumerated = 10000

// enumerate lists every string the regexp can match as one lowercase string
// (a (?i) literal is one string, not every case variant). It fails on any
// regexp element it does not handle, so a new construct cannot slip past.
func enumerate(re *syntax.Regexp, limit int) ([]string, error) {
	out, err := enumerateOp(re, limit)
	if err == nil && len(out) > limit {
		return nil, fmt.Errorf("more than %d strings", limit)
	}
	return out, err
}

func enumerateOp(re *syntax.Regexp, limit int) ([]string, error) {
	switch re.Op {
	case syntax.OpEmptyMatch:
		return []string{""}, nil
	case syntax.OpLiteral:
		rs := make([]rune, len(re.Rune))
		for i, r := range re.Rune {
			rs[i] = unicode.ToLower(r)
		}
		return []string{string(rs)}, nil
	case syntax.OpCharClass:
		seen := map[string]bool{}
		var out []string
		for i := 0; i+1 < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				if len(seen) > 1000 {
					return nil, fmt.Errorf("char class too large")
				}
				s := string(unicode.ToLower(r))
				if !seen[s] {
					seen[s] = true
					out = append(out, s)
				}
			}
		}
		return out, nil
	case syntax.OpCapture:
		return enumerate(re.Sub[0], limit)
	case syntax.OpQuest:
		sub, err := enumerate(re.Sub[0], limit)
		if err != nil {
			return nil, err
		}
		return dedupe(append(sub, "")), nil
	case syntax.OpAlternate:
		var out []string
		for _, s := range re.Sub {
			sub, err := enumerate(s, limit)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
		return dedupe(out), nil
	case syntax.OpConcat:
		out := []string{""}
		for _, s := range re.Sub {
			sub, err := enumerate(s, limit)
			if err != nil {
				return nil, err
			}
			if len(out)*len(sub) > limit {
				return nil, fmt.Errorf("more than %d strings", limit)
			}
			var next []string
			for _, a := range out {
				for _, b := range sub {
					next = append(next, a+b)
				}
			}
			out = dedupe(next)
		}
		return out, nil
	}
	return nil, fmt.Errorf("unhandled regexp element %v", re.Op)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// enumerateKW is the language of a set's regexp, parsed from its source with
// the same flags regexp.MustCompile uses.
func enumerateKW(k *kwSet) ([]string, error) {
	re, err := syntax.Parse(k.re.String(), syntax.Perl)
	if err != nil {
		return nil, err
	}
	return enumerate(re, maxEnumerated)
}

// coverageProblems lists what is wrong with a set's anchors: no anchors, an
// unlistable regexp, or a pure-ASCII match holding none of them. Non-ASCII
// members (the (?i) folds U+017F and U+212A, accented letters) are exempt:
// non-ASCII text always runs the regexp.
func coverageProblems(k *kwSet) []string {
	var out []string
	if len(k.anchors) == 0 {
		out = append(out, "empty anchor list")
	}
	all, err := enumerateKW(k)
	if err != nil {
		return append(out, err.Error())
	}
	for _, s := range all {
		if s == "" || !isASCII(s) {
			continue
		}
		if !slices.ContainsFunc(k.anchors, func(a string) bool { return strings.Contains(s, a) }) {
			out = append(out, fmt.Sprintf("no anchor in %q", s))
		}
	}
	return out
}

func TestKeywordAnchorsCoverEveryMatch(t *testing.T) {
	if len(testKWs) != 10 {
		t.Fatalf("want 10 kwSets, have %d", len(testKWs))
	}
	for _, c := range testKWs {
		if probs := coverageProblems(c.k); len(probs) > 0 {
			t.Errorf("%s: %v", c.name, probs)
		}
		if c.k.re == nil || len(c.k.anchors) == 0 {
			t.Errorf("%s: no regexp or anchors", c.name)
		}
		for _, a := range c.k.anchors {
			if a != strings.ToLower(a) || !isASCII(a) {
				t.Errorf("%s: anchor %q must be lowercase ASCII", c.name, a)
			}
		}
	}
	// Every newKW call in guard.go is in testKWs, so a new set cannot skip this test.
	src, err := os.ReadFile("guard.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "= newKW(") + strings.Count(string(src), ":= newKW("); n != len(testKWs) {
		t.Errorf("guard.go builds %d kwSets, the test lists %d", n, len(testKWs))
	}
}

// oracleOf is the regexp-only path for one set.
func oracleOf(k *kwSet) *kwSet { return &kwSet{re: k.re} }

// oracleKinds runs guardKinds with every anchor list nil, so each regexp runs
// as it did before the prefilter, and puts the lists back. Not for parallel tests.
func oracleKinds(text string) []string {
	saved := make([][]string, len(testKWs))
	for i, c := range testKWs {
		saved[i] = c.k.anchors
		c.k.anchors = nil
	}
	defer func() {
		for i, c := range testKWs {
			c.k.anchors = saved[i]
		}
	}()
	return guardKinds(text, false)
}

func sameSpans(a, b []span) bool { return len(a) == len(b) && (len(a) == 0 || reflect.DeepEqual(a, b)) }

// checkSet compares findKW with the oracle on one text.
func checkSet(t *testing.T, name string, k *kwSet, text string) {
	t.Helper()
	p, ok := prepare(text)
	if !ok {
		return
	}
	got, want := findKW(k, p), findKW(oracleOf(k), p)
	if !sameSpans(got, want) {
		t.Errorf("%s: findKW %v, oracle %v on %q", name, got, want, text)
	}
}

const (
	fillA = "xq vz " // holds no anchor of any set
	tail  = " 482915637 and 1234 5678 9012"
)

func fill(n int) string { return strings.Repeat(fillA, n/len(fillA)+1)[:n] }

// placed puts w at the start, middle and end of a text of about size bytes.
func placed(w string, size int) []string {
	f := fill(size / 2)
	return []string{
		w + tail + " " + f,
		f + " " + w + tail + " " + f,
		f + " " + w + tail,
	}
}

func flip(w string, mode int) string {
	rs := []rune(w)
	for i, r := range rs {
		switch mode {
		case 0:
			rs[i] = unicode.ToUpper(r)
		case 1:
			rs[i] = unicode.ToLower(r)
		case 2:
			if i%2 == 0 {
				rs[i] = unicode.ToUpper(r)
			}
		case 3:
			if i%2 == 1 {
				rs[i] = unicode.ToUpper(r)
			}
		}
	}
	return string(rs)
}

func swapRune(w string, from, to rune) string {
	return strings.Map(func(r rune) rune {
		if unicode.ToLower(r) == from {
			return to
		}
		return r
	}, w)
}

func fullWidth(w string) string {
	return strings.Map(func(r rune) rune {
		if r >= '!' && r <= '~' {
			return r + 0xFEE0
		}
		return r
	}, w)
}

// variants are the evasion shapes of one keyword (synthetic, from the plan).
func variants(w string) []string {
	out := []string{w, flip(w, 0), flip(w, 1), flip(w, 2), flip(w, 3), fullWidth(w), flip(fullWidth(w), 0)}
	for _, pair := range [][2]rune{{'k', 0x212A}, {'s', 0x017F}, {'i', 0x0130}, {'i', 0x0131}, {'a', 0x0430}, {'e', 0x0435}, {'o', 0x043E}, {'c', 0x0441}} {
		if x := swapRune(w, pair[0], pair[1]); x != w {
			out = append(out, x, flip(x, 0))
		}
	}
	for _, h := range []string{"​", "­", "️"} {
		rs := []rune(w)
		for _, at := range []int{1, len(rs) / 2, len(rs) - 1} {
			if at > 0 && at < len(rs) {
				out = append(out, string(rs[:at])+h+string(rs[at:]))
			}
		}
	}
	for _, nb := range [][2]string{{"x", ""}, {"", "x"}, {"7", ""}, {"", "7"}, {"é", ""}, {"", "é"}, {"ß", ""}, {"", "ß"}, {"漢", ""}, {"", "漢"}, {"_", "_"}, {"-", "-"}} {
		out = append(out, nb[0]+w+nb[1])
	}
	return out
}

// listed is every keyword string of every set, from the regexp itself.
func listed(t testing.TB) map[string][]string {
	out := map[string][]string{}
	for _, c := range testKWs {
		all, err := enumerateKW(c.k)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for _, s := range all {
			if s != "" {
				out[c.name] = append(out[c.name], s)
			}
		}
	}
	return out
}

func TestFindKWMatchesOracle(t *testing.T) {
	kws := listed(t)
	for _, c := range testKWs {
		if len(kws[c.name]) == 0 {
			t.Fatalf("%s: no keywords listed", c.name)
		}
		for _, w := range kws[c.name] {
			// Start, middle and end, with the padding at the 4 KB ceiling.
			for _, text := range placed(w, 3500) {
				checkSet(t, c.name, c.k, text)
			}
			for _, v := range variants(w) {
				checkSet(t, c.name, c.k, "pay "+v+tail)
			}
		}
	}
}

// Words that both paths must miss: Turkish dotted and dotless i, Cyrillic
// look-alikes. They are missed today; the prefilter must not change that.
func TestLookAlikesMissInBothPaths(t *testing.T) {
	cases := []struct {
		k    *kwSet
		text string
	}{
		{bankKW, "İBAN 1234 5678"}, {bankKW, "bаnk 12345-678"}, {bankKW, "ınstitution 12345"},
		{passportKW, "pаssport AB123456"}, {passportKW, "passpоrt AB123456"},
		{otpKW, "оtp 482915"}, {ssnKW, "ѕsn 123-45-6789"}, {healthCardKW, "hеalth card 123456789"},
		{recoveryKW, "rеcovery code ABCD-EFGH"}, {licenceKW, "licenсe key ABCD-EFGH-IJKL-MNOP"},
	}
	for _, c := range cases {
		p, ok := prepare(c.text)
		if !ok {
			t.Fatalf("%q unreadable", c.text)
		}
		if got, want := findKW(c.k, p), findKW(oracleOf(c.k), p); len(got) != 0 || len(want) != 0 {
			t.Errorf("%q: prefilter %v, oracle %v, both should miss", c.text, got, want)
		}
	}
	// The folds the regexp does match are not look-alikes: Kelvin and long s hit
	// on both paths, and the prefilter must not lose them.
	for _, c := range []struct {
		k    *kwSet
		text string
	}{{licenceKW, "licen\u017Fe key ABCD"}, {passportKW, "pa\u017F\u017Fport AB123456"}, {ssnKW, "\u017F\u017Fn 123-45-6789"}, {bankKW, "ban\u212A 1234"}} {
		p, _ := prepare(c.text)
		got, want := findKW(c.k, p), findKW(oracleOf(c.k), p)
		if len(want) == 0 {
			t.Errorf("%q: the regexp should match this fold", c.text)
		}
		if !sameSpans(got, want) {
			t.Errorf("%q: prefilter %v, oracle %v", c.text, got, want)
		}
	}
}

func TestGuardKindsMatchOracle(t *testing.T) {
	kws := listed(t)
	check := func(text string) {
		t.Helper()
		got := guardKinds(text, false)
		if want := oracleKinds(text); !slices.Equal(got, want) {
			t.Errorf("guardKinds %v, oracle %v on %q", got, want, text)
		}
	}
	for _, c := range testKWs {
		for i, w := range kws[c.name] {
			for _, text := range placed(w, 800) {
				check(text)
			}
			if i%2 == 0 {
				for _, v := range variants(w) {
					check("pay " + v + tail)
				}
			}
		}
	}
}

// 4c: the prefilter decision on texts near the 1 MB limit. A full regexp pass
// over 1 MB takes about 15 s under -race, so the decision (the same mayMatch
// that findKW calls, on a text built by prepare) is checked for every set, and
// findKW itself runs end to end for the two cheapest sets.
func TestPrefilterDecisionOnOneMegabyteTexts(t *testing.T) {
	kws := listed(t)
	var words []string
	for _, c := range testKWs {
		for _, w := range kws[c.name] {
			if isASCII(w) {
				words = append(words, w)
			}
		}
	}
	block := strings.Join(words, " ") + " "
	size := maxGuardBytes - 4096
	pad := fill(size - len(block))
	texts := map[string]string{
		"start":  block + pad,
		"middle": pad[:len(pad)/2] + " " + block + pad[len(pad)/2:],
		"end":    pad + " " + block,
	}
	for where, text := range texts {
		if len(text) > maxGuardBytes {
			t.Fatalf("%s text is %d bytes, over the guard limit", where, len(text))
		}
		p, ok := prepare(text)
		if !ok || !p.flatASCII {
			t.Fatalf("%s: text not prepared as ASCII", where)
		}
		for _, c := range testKWs {
			if !c.k.mayMatch(p) {
				t.Errorf("%s/%s: prefilter would skip a text that holds its keywords", where, c.name)
			}
		}
		for _, c := range []struct {
			name string
			k    *kwSet
		}{{"passport", passportKW}, {"ssn", ssnKW}} {
			if len(findKW(c.k, p)) == 0 {
				t.Errorf("%s/%s: findKW found nothing in a 1 MB text that holds its keyword", where, c.name)
			}
		}
		// A span near the end of the text must be reachable, not truncated.
		if where == "end" {
			got := findKW(passportKW, p)
			if last := got[len(got)-1]; last.s < len(p.flat)-len(block) {
				t.Errorf("end: last passport match at %d, keyword block starts at %d", last.s, len(p.flat)-len(block))
			}
		}
	}
	// A 1 MB benign text holds no anchor: every regexp is skipped.
	p, ok := prepare(fill(size))
	if !ok {
		t.Fatal("padding not prepared")
	}
	for _, c := range testKWs {
		if c.k.mayMatch(p) || len(findKW(c.k, p)) != 0 {
			t.Errorf("%s: benign 1 MB text was not skipped", c.name)
		}
	}
}

// The self-test: an anchor list that misses a keyword is caught by both the
// coverage check and the equivalence check.
func TestCoverageAndEquivalenceCatchMissingAnchor(t *testing.T) {
	var kept []string
	for _, a := range bankKW.anchors {
		if a != "iban" {
			kept = append(kept, a)
		}
	}
	bad := &kwSet{re: bankKW.re, anchors: kept}
	probs := coverageProblems(bad)
	if !slices.ContainsFunc(probs, func(s string) bool { return strings.Contains(s, "iban") }) {
		t.Errorf("coverage did not report iban: %v", probs)
	}
	p, _ := prepare("IBAN 12345678")
	got, want := findKW(bad, p), findKW(oracleOf(bad), p)
	if sameSpans(got, want) {
		t.Errorf("equivalence did not catch the missing anchor: both gave %v", got)
	}
	if empty := coverageProblems(&kwSet{re: bankKW.re}); len(empty) == 0 {
		t.Error("an empty anchor list passed coverage")
	}
}

// emptyImporter gives every import an empty complete package: type-checking
// the real standard library costs seconds, too slow under -race. Names taken
// from an import then have no type, which switchProblems handles below.
type emptyImporter struct{ pkgs map[string]*types.Package }

func (e emptyImporter) Import(path string) (*types.Package, error) {
	if p, ok := e.pkgs[path]; ok {
		return p, nil
	}
	p := types.NewPackage(path, filepath.Base(path))
	p.MarkComplete()
	e.pkgs[path] = p
	return p, nil
}

// switchProblems type-checks the package files and lists every package-level
// variable whose underlying type is a function signature, and any
// package-level bool (a possible runtime switch). That catches any
// function-typed var however it is written: a func literal, an alias of a
// function (a renamed findKW), a method expression with or without
// parentheses, or a named func type set in init(). A var whose type comes
// from an import is unknown here, so one that merely names something
// (an identifier, a selector, a func literal) is reported too; calls,
// composite and basic literals are not.
func switchProblems(srcs map[string]string) []string {
	fset := token.NewFileSet()
	names := make([]string, 0, len(srcs))
	for n := range srcs {
		names = append(names, n)
	}
	slices.Sort(names)
	var files []*ast.File
	for _, n := range names {
		f, err := parser.ParseFile(fset, n, srcs[n], 0)
		if err != nil {
			return []string{err.Error()}
		}
		files = append(files, f)
	}
	conf := types.Config{
		Importer: emptyImporter{map[string]*types.Package{}},
		Error:    func(error) {}, // names from the empty imports are undefined
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}}
	pkg, _ := conf.Check("secretary", fset, files, info)
	if pkg == nil {
		return []string{"no package"}
	}
	var out []string
	for _, f := range files {
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.VAR {
				continue
			}
			for _, sp := range g.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, id := range vs.Names {
					v, ok := info.Defs[id].(*types.Var)
					if !ok {
						continue
					}
					if _, isFunc := v.Type().Underlying().(*types.Signature); isFunc {
						out = append(out, fmt.Sprintf("package-level var %s has function type %s", id.Name, v.Type()))
						continue
					}
					if b, isBasic := v.Type().Underlying().(*types.Basic); isBasic && b.Info()&types.IsBoolean != 0 {
						out = append(out, fmt.Sprintf("package-level bool %s: a flag could switch the prefilter", id.Name))
						continue
					}
					if b, isBasic := v.Type().Underlying().(*types.Basic); isBasic && b.Kind() == types.Invalid && i < len(vs.Values) {
						e := vs.Values[i]
						for {
							p, isParen := e.(*ast.ParenExpr)
							if !isParen {
								break
							}
							e = p.X
						}
						switch e.(type) {
						case *ast.Ident, *ast.SelectorExpr, *ast.FuncLit:
							out = append(out, fmt.Sprintf("package-level var %s names something of unknown type", id.Name))
						}
					}
				}
			}
		}
	}
	return out
}

// R4: no production switch for the prefilter, and nothing that replaces
// findKW or mayMatch with a variable.
func TestNoPrefilterSwitch(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	srcs := map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		srcs[f] = string(b)
	}
	for _, p := range switchProblems(srcs) {
		t.Errorf("package-level switch: %s", p)
	}
	for _, bad := range []string{"os.Getenv", "os.LookupEnv", "flag.", "prefilterOff", "noPrefilter", "usePrefilter"} {
		if strings.Contains(srcs["guard.go"], bad) {
			t.Errorf("guard.go holds %q: the prefilter must have no runtime switch", bad)
		}
	}
}

// Negative fixtures: the check must fail on each of these.
func TestNoPrefilterSwitchCatchesSwitches(t *testing.T) {
	const head = "package secretary\nimport \"strings\"\nvar _ = strings.ToLower(\"\")\ntype kwSet struct{}\nfunc (k *kwSet) mayMatch() bool { return true }\n"
	for name, body := range map[string]string{
		"method expression":           "var allowKW = (*kwSet).mayMatch\n",
		"parenthesised method expr":   "var allowKW = ((*kwSet).mayMatch)\n",
		"func literal":                "var scan = func() {}\n",
		"func typed":                  "var scan func()\n",
		"named func type set in init": "type scanFn func()\nvar scan scanFn\nfunc init() { scan = func() {} }\n",
		"renamed alias of findKW":     "func findKWImpl() {}\nvar findKW = findKWImpl\n",
		"function from an import":     "var up = strings.ToUpper\n",
	} {
		if len(switchProblems(map[string]string{"x.go": head + body})) == 0 {
			t.Errorf("%s: not caught", name)
		}
	}
	if probs := switchProblems(map[string]string{"x.go": head + "var ok = 3\nfunc findKW() {}\n"}); len(probs) != 0 {
		t.Errorf("clean source flagged: %v", probs)
	}
}

func TestEnumerateCapFailsOnOverflow(t *testing.T) {
	for name, pat := range map[string]string{
		"concat":    "[a-z][a-z][a-z]",
		"alternate": "ab|cd|ef|gh|ij",
		"quest":     "(?:ab|cd|ef|gh)?",
	} {
		re, err := syntax.Parse(pat, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		limit := 10000
		if name != "concat" {
			limit = 4
		}
		if _, err := enumerate(re, limit); err == nil {
			t.Errorf("%s: no error over the cap of %d", name, limit)
		}
		if _, err := enumerate(re, 100000); err != nil {
			t.Errorf("%s: failed under a large cap: %v", name, err)
		}
	}
}

// fuzzRunes: fold, hidden, full-width, Turkish and Cyrillic runes.
var fuzzRunes = []rune{0x212A, 0x017F, 0x200B, 0x00AD, 0xFE0F, 0xFF42, 0xFF41, 0x0130, 0x0131, 0x0430, 0x0435, 0x043E, 0x0441, 'é', 'ß', '漢', ' ', '-', ':'}

func buildFuzzText(kwIdx uint8, mask uint32, at uint16, runeIdx uint8, pad string) (*kwSet, string) {
	c := testKWs[int(kwIdx)%len(testKWs)]
	all, err := enumerateKW(c.k)
	if err != nil || len(all) == 0 {
		return c.k, pad
	}
	w := []rune(all[int(mask>>8)%len(all)])
	for i := range w {
		if mask>>(uint(i)%8)&1 == 1 {
			w[i] = unicode.ToUpper(w[i])
		}
	}
	if len(w) > 0 && runeIdx != 255 {
		i := int(at) % (len(w) + 1)
		w = append(w[:i], append([]rune{fuzzRunes[int(runeIdx)%len(fuzzRunes)]}, w[i:]...)...)
	}
	if len(pad) > 4096 {
		pad = pad[:4096]
	}
	cut := int(at) % (len(pad) + 1)
	return c.k, pad[:cut] + " " + string(w) + tail + " " + pad[cut:]
}

func FuzzKeywordPrefilter(f *testing.F) {
	pads := []string{"", fill(300), "Pick up the parcel on Tuesday", "café ß 漢"}
	for kw := 0; kw < len(testKWs); kw++ {
		for ri, pad := range pads {
			f.Add(uint8(kw), uint32(kw*7919), uint16(ri*3+kw), uint8(ri*5+kw), pad)
		}
		f.Add(uint8(kw), uint32(0xFFFFFFFF), uint16(2), uint8(255), "")
	}
	f.Fuzz(func(t *testing.T, kwIdx uint8, mask uint32, at uint16, runeIdx uint8, pad string) {
		k, text := buildFuzzText(kwIdx, mask, at, runeIdx, pad)
		checkSet(t, "fuzz", k, text)
		got := guardKinds(text, false)
		if want := oracleKinds(text); !slices.Equal(got, want) {
			t.Errorf("guardKinds %v, oracle %v on %q", got, want, text)
		}
	})
}
