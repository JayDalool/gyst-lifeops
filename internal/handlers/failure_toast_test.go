package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// GYST-172: the message shown when a tracker save fails was dark text on a
// near-black fill (about 1.1:1 on every Look in light). It now reads the
// critical text and soft-fill tokens, which are checked here for every Look
// in light and dark. Values come from the parsed stylesheets, not from copies.

func isDarkBlock(r cssRule) bool {
	return strings.Contains(r.Selector, `[data-gyst-theme="dark"]`) || strings.Contains(r.Media, "prefers-color-scheme: dark")
}

func TestFailureMessageContrastEveryLookAndAccent(t *testing.T) {
	var toast cssRule
	for _, r := range parseCSS(readStatic(t, "css/styles.css")) {
		if r.Selector == ".lifeops-toast.failure-toast" && r.Media == "" && r.Decls["color"] != "" {
			toast = r
		}
	}
	if toast.Selector == "" {
		t.Fatal("no .lifeops-toast.failure-toast rule: the failure message keeps the near-black fill with dark text")
	}
	if toast.Decls["color"] != "var(--vn-crit-text)" || toast.Decls["background"] != "var(--vn-crit-soft)" {
		t.Fatalf("failure toast color/background = %q / %q, want var(--vn-crit-text) / var(--vn-crit-soft)", toast.Decls["color"], toast.Decls["background"])
	}
	// The fill must be opaque, or the page behind it changes the ratio.
	soft := map[bool]string{}
	for _, r := range parseCSS(readStatic(t, "css/ui-tokens.css")) {
		if v := r.Decls["--vn-crit-soft"]; v != "" {
			if !regexp.MustCompile(`^#[0-9a-fA-F]{6}$`).MatchString(v) {
				t.Fatalf("--vn-crit-soft %q is not an opaque #RRGGBB colour", v)
			}
			soft[isDarkBlock(r)] = v
		}
	}
	if soft[false] == "" || soft[true] == "" {
		t.Fatalf("--vn-crit-soft missing for a theme: %v", soft)
	}
	checked := map[bool]int{}
	for _, r := range parseCSS(readStatic(t, accentsPath)) {
		text := r.Decls["--vn-crit-text"]
		if text == "" {
			continue
		}
		if _, ok := r.Decls["--vn-crit-soft"]; ok {
			t.Errorf("%s redeclares --vn-crit-soft; the test reads it from ui-tokens.css", r.Selector)
		}
		dark := isDarkBlock(r)
		if ratio := contrastRatio(t, text, soft[dark]); ratio < 4.5 {
			t.Errorf("%s %s: --vn-crit-text %s on %s is %.2f:1, needs 4.5:1", r.Media, r.Selector, text, soft[dark], ratio)
		}
		checked[dark]++
	}
	// Four Looks, each with a light block, a system-dark block and an explicit-dark block.
	if checked[false] < 4 || checked[true] < 8 {
		t.Errorf("checked %d light and %d dark blocks, want at least 4 and 8 (four Looks)", checked[false], checked[true])
	}
}

// blendHex returns fg at pct percent over bg, as #RRGGBB (what color-mix(in srgb, fg pct, bg) gives).
func blendHex(t *testing.T, fg, bg string, pct float64) string {
	t.Helper()
	out := "#"
	for i := 1; i < 7; i += 2 {
		a, err1 := strconv.ParseUint(fg[i:i+2], 16, 8)
		b, err2 := strconv.ParseUint(bg[i:i+2], 16, 8)
		if err1 != nil || err2 != nil {
			t.Fatalf("bad colour %q or %q", fg, bg)
		}
		out += fmt.Sprintf("%02x", int(math.Round(float64(a)*pct/100+float64(b)*(100-pct)/100)))
	}
	return out
}

// GYST-172 c1: the other failure and warning messages (P2 to P6) stay at 4.5:1 or more for every Look,
// in light and dark, and P3 (links inside the warning banner) for every accent. Values are read from the
// stylesheets; the selectors are asserted so a rule that moves to other tokens fails here.
func TestOtherFailureMessagePairsContrast(t *testing.T) {
	rule := func(file, sel string) cssRule {
		for _, r := range parseCSS(readStatic(t, "css/"+file)) {
			if r.Selector == sel && r.Media == "" {
				return r
			}
		}
		t.Fatalf("%s: no rule %q", file, sel)
		return cssRule{}
	}
	if r := rule("ui-health-v3.css", ".hv3-banner.warn"); r.Decls["background"] != "var(--vn-warn-soft)" || r.Decls["color"] != "var(--vn-warn-text)" { // P2
		t.Errorf("P2 .hv3-banner.warn = %v", r.Decls)
	}
	if rule("ui-health-v3.css", ".hv3 a").Decls["color"] != "var(--vn-accent-text)" { // P3
		t.Error("P3 .hv3 a no longer uses --vn-accent-text")
	}
	if rule("ui-health-v3.css", ".hv3-s").Decls["color"] != "var(--vn-ink-2)" || rule("ui-health-v3.css", ".hv3-card").Decls["background"] != "var(--vn-surface)" { // P4
		t.Error("P4 .hv3-s or .hv3-card tokens moved")
	}
	if rule("ui-shell.css", ":root .gyst-command .command-help").Decls["color"] != "var(--gyst-text-secondary)" { // P5
		t.Error("P5 .command-help no longer uses --gyst-text-secondary")
	}
	if r := rule("ui-components.css", `.gyst-banner[data-state="crit"]`); r.Decls["background"] != "var(--vn-crit-soft)" || r.Decls["color"] != "var(--vn-crit-text)" { // P6
		t.Errorf("P6 crit banner = %v", r.Decls)
	}
	soft := map[bool]map[string]string{false: {}, true: {}}
	for _, r := range parseCSS(readStatic(t, "css/ui-tokens.css")) {
		for _, n := range []string{"--vn-warn-soft", "--vn-crit-soft"} {
			if v := r.Decls[n]; v != "" {
				if !regexp.MustCompile(`^#[0-9a-fA-F]{6}$`).MatchString(v) {
					t.Fatalf("%s %q is not opaque", n, v)
				}
				soft[isDarkBlock(r)][n] = v
			}
		}
	}
	pairs := 0
	check := func(label, fg, bg string) {
		t.Helper()
		pairs++
		if ratio := contrastRatio(t, fg, bg); ratio < 4.5 {
			t.Errorf("%s: %s on %s is %.2f:1, needs 4.5:1", label, fg, bg, ratio)
		}
	}
	looks, accents := 0, 0
	for _, r := range parseCSS(readStatic(t, accentsPath)) {
		dark := isDarkBlock(r)
		name := r.Media + " " + r.Selector
		if r.Decls["--vn-surface"] != "" { // a Look block
			looks++
			surf, ink, ink2 := r.Decls["--vn-surface"], r.Decls["--vn-ink"], r.Decls["--vn-ink-2"]
			check("P2 "+name, r.Decls["--vn-warn-text"], soft[dark]["--vn-warn-soft"])
			check("P4 "+name, ink2, surf)
			// #cam-find-note sits in .hv3-cam-find, which is filled with --vn-surface-2 (ui-health-v3.css).
			check("P4 on surface-2 "+name, ink2, r.Decls["--vn-surface-2"])
			check("P5 "+name, ink2, blendHex(t, ink, surf, 5.5))
			check("P6 "+name, r.Decls["--vn-crit-text"], soft[dark]["--vn-crit-soft"])
		}
		if strings.Contains(r.Selector, "[data-accent=") {
			// An accent block sets the four accent tokens and nothing else, so it cannot move a warning or critical colour.
			if got := strings.Join(r.Names, ","); got != "--vn-accent,--vn-accent-text,--vn-accent-soft,--vn-on-accent" {
				t.Errorf("%s sets %s, want only the four accent tokens", name, got)
			}
		}
		if r.Decls["--vn-accent-text"] != "" {
			accents++
			check("P3 "+name, r.Decls["--vn-accent-text"], soft[dark]["--vn-warn-soft"])
		}
	}
	// 4 Looks x 3 blocks, and 9 accents x 3 blocks (the default Look block also sets an accent).
	if looks != 12 {
		t.Errorf("checked %d Look blocks, want 12", looks)
	}
	if accents < 27 {
		t.Errorf("checked %d accent-text blocks, want at least 27", accents)
	}
	t.Logf("%d contrast pairs checked", pairs)
}

const accentsPath = "css/" + accentsCSS

// The tick-off toast with Undo keeps every declaration it had on ebacb61.
func TestCompletionToastRulesUnchanged(t *testing.T) {
	var parts []string
	for _, r := range parseCSS(readStatic(t, "css/styles.css")) {
		s := r.Selector
		if strings.HasPrefix(s, ".lifeops-toast") && !strings.Contains(s, "failure-toast") || strings.HasPrefix(s, ".completion-toast") || strings.HasPrefix(s, ":root[data-motion=\"reduced\"] .lifeops-toast.completion-toast") {
			var d []string
			for _, n := range r.Names {
				d = append(d, n+":"+r.Decls[n])
			}
			parts = append(parts, r.Media+"|"+s+"{"+strings.Join(d, ";")+"}")
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	got := hex.EncodeToString(sum[:])
	const want = "d93f3054af6742995f7cb0dc5e07b292443acf15a95d232a76bb86969ff54643"
	if got != want {
		t.Errorf("completion toast rules changed (%d rules): hash %s, want %s", len(parts), got, want)
	}
	layout, err := os.ReadFile("../../web/templates/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(layout), "/static/js/completion-toast.js?v=toast-1") {
		t.Error("layout no longer loads completion-toast.js?v=toast-1")
	}
}

func TestGalaxyHasNoTrackerForms(t *testing.T) {
	b, err := os.ReadFile("../../web/templates/galaxy.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"tracker-dot", "gym-day", "/toggle"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("galaxy.html contains %q: the failure message could appear on Galaxy", bad)
		}
	}
}
