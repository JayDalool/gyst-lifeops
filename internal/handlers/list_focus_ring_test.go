package handlers

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// GYST-232: .gyst-list clips overflow and has rounded corners, so the default outside focus ring was
// cut off on a row at the list edge. The ring is drawn inside the row, and the first/last row follow the
// list's inner corner radius so the ring is not clipped there either.
//
// These tests read PARSED declarations (comments stripped, one map per rule), so a rule that is only
// commented out, or sits under another selector, cannot satisfy them.

type lfRule struct {
	sel   string
	decls map[string]string
}

var (
	lfComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	lfRuleRe  = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)
)

func lfParse(t *testing.T, path string) []lfRule {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rules []lfRule
	for _, m := range lfRuleRe.FindAllStringSubmatch(lfComment.ReplaceAllString(string(raw), ""), -1) {
		r := lfRule{sel: strings.Join(strings.Fields(m[1]), " "), decls: map[string]string{}}
		for _, d := range strings.Split(m[2], ";") {
			if k, v, ok := strings.Cut(d, ":"); ok {
				r.decls[strings.TrimSpace(k)] = strings.Join(strings.Fields(v), " ")
			}
		}
		rules = append(rules, r)
	}
	return rules
}

// find returns the merged declarations of every rule whose selector is exactly sel (later wins).
func lfFind(rules []lfRule, sel string) (map[string]string, bool) {
	out, found := map[string]string{}, false
	for _, r := range rules {
		if r.sel == sel {
			found = true
			for k, v := range r.decls {
				out[k] = v
			}
		}
	}
	return out, found
}

const (
	selRing   = ".gyst-list > li > a.gyst-row:focus-visible"
	selFirst  = ".gyst-list > li:first-child > a.gyst-row:focus-visible"
	selLast   = ".gyst-list > li:last-child > a.gyst-row:focus-visible"
	lfCSSPath = "../../web/static/css/ui-components.css"
)

func TestListRowFocusRingInside(t *testing.T) {
	rules := lfParse(t, lfCSSPath)
	want := map[string]map[string]string{
		selRing: {"outline": "2px solid var(--gyst-blue)", "outline-offset": "-2px"},
		selFirst: {
			"border-top-left-radius":  "calc(var(--gyst-radius-md) - 1px)",
			"border-top-right-radius": "calc(var(--gyst-radius-md) - 1px)",
		},
		selLast: {
			"border-bottom-left-radius":  "calc(var(--gyst-radius-md) - 1px)",
			"border-bottom-right-radius": "calc(var(--gyst-radius-md) - 1px)",
		},
	}
	for sel, decls := range want {
		got, ok := lfFind(rules, sel)
		if !ok {
			t.Fatalf("no live rule for %s", sel)
		}
		for k, v := range decls {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", sel, k, got[k], v)
			}
		}
	}
}

// Rest, hover, colour, border, clipping and resting radius must not change: the new rules exist only
// under :focus-visible and set nothing but the outline and the edge-row corner radii.
func TestListLookUnchanged(t *testing.T) {
	rules := lfParse(t, lfCSSPath)
	exact := func(sel string, want map[string]string) {
		t.Helper()
		got, ok := lfFind(rules, sel)
		if !ok {
			t.Fatalf("no rule %s", sel)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", sel, k, got[k], v)
			}
		}
	}
	exact(".gyst-list", map[string]string{
		"list-style": "none", "padding": "0", "background": "var(--gyst-surface)",
		"border": "1px solid var(--gyst-border)", "border-radius": "var(--gyst-radius-md)", "overflow": "hidden",
	})
	exact(".gyst-list > li + li", map[string]string{"border-top": "1px solid var(--gyst-border)"})
	exact(".gyst-row", map[string]string{"min-height": "56px", "padding": "12px 16px", "color": "var(--gyst-text)"})
	exact("a.gyst-row:hover", map[string]string{"background": "var(--gyst-blue-soft)"})
	if hover, _ := lfFind(rules, "a.gyst-row:hover"); len(hover) != 1 {
		t.Errorf("hover must set only background: %v", hover)
	}
	// No resting radius on any row selector, and no focus rule touches colour, border or background.
	for _, r := range rules {
		if !strings.Contains(r.sel, "gyst-row") && !strings.Contains(r.sel, "gyst-list") {
			continue
		}
		focus := strings.HasSuffix(r.sel, ":focus-visible")
		if strings.Contains(r.sel, "gyst-list >") && strings.Contains(r.sel, "a.gyst-row") && !focus {
			t.Errorf("list-row rule %q is not under :focus-visible", r.sel)
		}
		for k := range r.decls {
			if strings.Contains(k, "radius") && strings.Contains(r.sel, "gyst-row") && !focus {
				t.Errorf("%s sets %s at rest", r.sel, k)
			}
			if focus && strings.Contains(r.sel, "gyst-list >") && (k == "background" || k == "color" || strings.HasPrefix(k, "border-") && !strings.HasSuffix(k, "-radius") || k == "overflow") {
				t.Errorf("%s changes %s", r.sel, k)
			}
		}
	}
}

func lfLum(t *testing.T, hex string) float64 {
	t.Helper()
	hex = strings.TrimPrefix(strings.ToUpper(hex), "#")
	var c [3]float64
	for i := range c {
		v, err := strconv.ParseUint(hex[i*2:i*2+2], 16, 8)
		if err != nil {
			t.Fatal(err)
		}
		f := float64(v) / 255
		if f <= 0.03928 {
			c[i] = f / 12.92
		} else {
			c[i] = math.Pow((f+0.055)/1.055, 2.4)
		}
	}
	return 0.2126*c[0] + 0.7152*c[1] + 0.0722*c[2]
}

func lfRatio(a, b float64) float64 {
	if a < b {
		a, b = b, a
	}
	return (a + 0.05) / (b + 0.05)
}

// The ring is --gyst-blue (= --vn-accent-text). It must keep 3:1 (WCAG 1.4.11) against the row at rest
// (--vn-surface) and on hover or selection (--vn-accent-soft), for every Look, accent and mode
// (light, explicit dark, system dark). Every combination is checked; none is skipped as a duplicate,
// so a block that drifts from its explicit-dark twin or a missing accent fails here.
func TestListRowRingContrast(t *testing.T) {
	// The rendered colours are the ones measured only while these aliases hold.
	var aliases map[string]string
	for _, r := range lfParse(t, "../../web/static/css/ui-tokens.css") {
		if _, ok := r.decls["--gyst-blue"]; ok {
			aliases = r.decls
		}
	}
	for k, v := range map[string]string{"--gyst-blue": "var(--vn-accent-text)", "--gyst-blue-soft": "var(--vn-accent-soft)", "--gyst-surface": "var(--vn-surface)"} {
		if aliases[k] != v {
			t.Fatalf("token alias %s = %q, want %q", k, aliases[k], v)
		}
	}
	comp := lfParse(t, lfCSSPath)
	if hv, _ := lfFind(comp, "a.gyst-row:hover"); hv["background"] != "var(--gyst-blue-soft)" {
		t.Fatalf("hover background = %q", hv["background"])
	}
	if sel, _ := lfFind(comp, `a.gyst-row[aria-current="true"]`); sel["background"] != "var(--vn-accent-soft)" {
		t.Fatalf("selected row background = %q, want var(--vn-accent-soft)", sel["background"])
	}
	if lst, _ := lfFind(comp, ".gyst-list"); lst["background"] != "var(--gyst-surface)" {
		t.Fatalf("list background = %q", lst["background"])
	}

	rules := lfParse(t, "../../web/static/css/ui-accents.css")
	hexRe := regexp.MustCompile(`--vn-(surface|accent-text|accent-soft):\s*(#[0-9A-Fa-f]{6})`)
	val := func(r lfRule, name string) string {
		for _, m := range hexRe.FindAllStringSubmatch(r.declText(), -1) {
			if m[1] == name {
				return m[2]
			}
		}
		return ""
	}
	mode := func(sel string) string {
		switch {
		case strings.Contains(sel, ":not("):
			return "system-dark"
		case strings.Contains(sel, `data-gyst-theme="dark"`):
			return "dark"
		}
		return "light"
	}
	accents := []string{"iris", "blue", "teal", "volt", "orchid", "ember", "graphite"}
	looks := []string{"", "aurora", "sunrise", "lagoon"}
	modes := []string{"light", "dark", "system-dark"}
	pairs, min := 0, 99.0
	check := func(who, fg, bg string) {
		pairs++
		r := lfRatio(lfLum(t, fg), lfLum(t, bg))
		if r < min {
			min = r
		}
		if r < 3 {
			t.Errorf("%s: ring %s on %s is %.2f:1, need 3:1", who, fg, bg, r)
		}
	}
	pick := func(match func(string) bool, m string) (lfRule, bool) {
		var found lfRule
		ok := false
		for _, r := range rules {
			if mode(r.sel) == m && match(r.sel) {
				found, ok = r, true
			}
		}
		return found, ok
	}
	for _, look := range looks {
		for _, m := range modes {
			base, ok := pick(func(sel string) bool {
				if strings.Contains(sel, "data-accent") {
					return false
				}
				if look == "" {
					return !strings.Contains(sel, "data-look")
				}
				return strings.Contains(sel, `data-look="`+look+`"`)
			}, m)
			if !ok || val(base, "surface") == "" {
				t.Fatalf("no surface tokens for look %q mode %s", look, m)
			}
			surface, text, soft := val(base, "surface"), val(base, "accent-text"), val(base, "accent-soft")
			check("look "+look+" "+m, text, surface)
			check("look "+look+" "+m+" hover", text, soft)
			for _, acc := range accents {
				r, ok := pick(func(sel string) bool { return strings.Contains(sel, `data-accent="`+acc+`"`) }, m)
				if !ok || val(r, "accent-text") == "" || val(r, "accent-soft") == "" {
					t.Fatalf("accent %s has no %s block", acc, m)
				}
				if val(r, "surface") != "" {
					t.Errorf("accent %s %s overrides the surface; the measured background would be wrong", acc, m)
				}
				check(look+" "+acc+" "+m, val(r, "accent-text"), surface)
				check(look+" "+acc+" "+m+" hover", val(r, "accent-text"), val(r, "accent-soft"))
			}
		}
	}
	// 4 looks x 7 accents x 3 modes, each against rest and hover, plus each look's own accent.
	if want := 4*7*3*2 + 4*3*2; pairs != want {
		t.Fatalf("checked %d pairs, want %d", pairs, want)
	}
	t.Logf("%d pairs, minimum %.2f:1", pairs, min)
}

func (r lfRule) declText() string {
	var b strings.Builder
	for k, v := range r.decls {
		b.WriteString(k + ": " + v + ";\n")
	}
	return b.String()
}

// Every template that renders list rows is named here, so a new page cannot join the list unchecked.
// The two pages built on divs have no link row, so the focus rule does not apply to them.
func TestListPagesInventory(t *testing.T) {
	usesList := []string{"goals_list.html", "apps.html", "archive.html", "monthly.html", "ui_gallery.html"}
	divOnly := []string{"analytics.html", "reminders.html"}
	known := map[string]string{}
	for _, n := range usesList {
		known[n] = "link"
	}
	for _, n := range divOnly {
		known[n] = "div"
	}
	linkRow := func(s string) bool {
		return strings.Contains(s, `<li><a class="gyst-row"`) || strings.Contains(s, `<a class="gyst-row"`) ||
			strings.Contains(s, `{{template "gyst.row"`) || strings.Contains(s, `{{template "goal.row"`)
	}
	files, err := filepath.Glob("../../web/templates/*.html")
	if err != nil || len(files) == 0 {
		t.Fatal("no templates", err)
	}
	for _, f := range files {
		name := filepath.Base(f)
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		mentions := strings.Contains(s, "gyst-list") || strings.Contains(s, `class="gyst-row"`) || strings.Contains(s, `{{template "gyst.row"`)
		kind, listed := known[name]
		switch {
		case listed:
			if kind == "link" && !linkRow(s) {
				t.Errorf("%s no longer renders link rows; update the inventory", name)
			}
			if kind == "div" && (!strings.Contains(s, `<div class="gyst-row"`) || strings.Contains(s, `<a class="gyst-row"`)) {
				t.Errorf("%s should hold only div rows; check it against the focus ring", name)
			}
		case name == "ui_components.html":
			// Defines the gyst.row template that ui_gallery uses; not a page.
		case name == "project_detail.html":
			// One standalone a.gyst-row outside any .gyst-list; the list rule does not match it.
			if strings.Contains(s, "gyst-list") {
				t.Errorf("%s now has a gyst-list; add it to the inventory", name)
			}
		case mentions:
			t.Errorf("%s renders list rows but is not in the GYST-232 inventory", name)
		}
	}
	// Count the templates that really contain a gyst-list wrapper and compare that set with the expected
	// seven, so removing or adding a wrapper fails even if the file name stays in the lists above.
	var withList []string
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		if strings.Contains(string(raw), "gyst-list") {
			withList = append(withList, filepath.Base(f))
		}
	}
	sort.Strings(withList)
	want := append(append([]string{}, usesList...), divOnly...)
	sort.Strings(want)
	if strings.Join(withList, ",") != strings.Join(want, ",") {
		t.Errorf("templates with a gyst-list are %v, want exactly %v", withList, want)
	}
	// Galaxy and its scripts must not render list rows, so the Galaxy page is unchanged by the ring.
	galaxy := []string{"../../web/templates/galaxy.html"}
	js, _ := filepath.Glob("../../web/static/js/*.js")
	for _, f := range append(galaxy, js...) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "gyst-list") || strings.Contains(string(raw), "gyst-row") {
			t.Errorf("%s mentions gyst-list or gyst-row; check it against the focus ring", f)
		}
	}
}
