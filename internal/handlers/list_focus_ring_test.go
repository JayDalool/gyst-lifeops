package handlers

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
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
	selRing  = ".gyst-list > li > a.gyst-row:focus-visible"
	selFirst = ".gyst-list > li:first-child > a.gyst-row:focus-visible"
	selLast  = ".gyst-list > li:last-child > a.gyst-row:focus-visible"
	lfCSSPath  = "../../web/static/css/ui-components.css"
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
// (--vn-surface) and on hover or selection (--vn-accent-soft), for every Look, theme and accent choice.
func TestListRowRingContrast(t *testing.T) {
	rules := lfParse(t, "../../web/static/css/ui-accents.css")
	hexRe := regexp.MustCompile(`--vn-(surface|accent-text|accent-soft):\s*(#[0-9A-Fa-f]{6})`)
	type vals struct{ surface, text, soft string }
	read := func(r lfRule) (v vals) {
		for _, m := range hexRe.FindAllStringSubmatch(r.declText(), -1) {
			switch m[1] {
			case "surface":
				v.surface = m[2]
			case "accent-text":
				v.text = m[2]
			case "accent-soft":
				v.soft = m[2]
			}
		}
		return
	}
	isDark := func(sel string) bool { return strings.Contains(sel, `data-gyst-theme="dark"`) }
	looks := []string{"", `data-look="aurora"`, `data-look="sunrise"`, `data-look="lagoon"`}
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
	for _, look := range looks {
		for _, dark := range []bool{false, true} {
			var base vals
			for _, r := range rules {
				if strings.Contains(r.sel, ":not(") || strings.Contains(r.sel, "data-accent") || isDark(r.sel) != dark {
					continue
				}
				if (look == "" && strings.Contains(r.sel, "data-look")) || (look != "" && !strings.Contains(r.sel, look)) {
					continue
				}
				if v := read(r); v.surface != "" {
					base = v
				}
			}
			if base.surface == "" {
				t.Fatalf("no tokens for look %q dark=%v", look, dark)
			}
			check("look "+look, base.text, base.surface)
			check("look "+look+" hover", base.text, base.soft)
			for _, r := range rules {
				if !strings.Contains(r.sel, "data-accent") || strings.Contains(r.sel, ":not(") || isDark(r.sel) != dark {
					continue
				}
				v := read(r)
				if v.text == "" {
					continue
				}
				check(r.sel, v.text, base.surface)
				check(r.sel+" hover", v.text, v.soft)
			}
		}
	}
	if pairs < 64 {
		t.Fatalf("only %d pairs checked; the accent blocks were not parsed", pairs)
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
	linkRow := regexp.MustCompile(`<li>\s*(\{\{if \.URL\}\})?<a class="gyst-row"|\{\{template "gyst\.row"`)
	usesList := map[string]bool{"goals_list.html": true, "apps.html": true, "archive.html": true, "monthly.html": true, "ui_gallery.html": true}
	divOnly := map[string]bool{"analytics.html": true, "reminders.html": true}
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
		hasLink := linkRow.MatchString(s) || strings.Contains(s, `<li><a class="gyst-row"`) || strings.Contains(s, `{{template "gyst.row"`) || strings.Contains(s, `{{template "goal.row"`)
		switch {
		case usesList[name]:
			if !hasLink {
				t.Errorf("%s no longer renders link rows; update the inventory", name)
			}
		case divOnly[name]:
			if !strings.Contains(s, `<div class="gyst-row"`) || strings.Contains(s, `<a class="gyst-row"`) {
				t.Errorf("%s should hold only div rows; check it against the focus ring", name)
			}
		case name == "ui_components.html":
			// Defines the gyst.row template that ui_gallery uses; not a page.
		case strings.Contains(s, "gyst-list") && hasLink:
			t.Errorf("%s renders list link rows but is not in the GYST-232 inventory", name)
		}
	}
}
