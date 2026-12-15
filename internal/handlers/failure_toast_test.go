package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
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
