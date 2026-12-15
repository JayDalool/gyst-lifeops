package handlers

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// GYST-232: .gyst-list clips overflow and has rounded corners, so the default outside focus ring was
// cut off on a row at the list edge. The ring must be drawn inside the row, and the first/last row must
// follow the list's inner corner radius so the ring is not clipped there either.
func TestListRowFocusRingInside(t *testing.T) {
	raw, err := os.ReadFile("../../web/static/css/ui-components.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(raw)
	ruleBody := func(selector string) string {
		t.Helper()
		m := regexp.MustCompile(regexp.QuoteMeta(selector) + `\s*\{([^}]*)\}`).FindStringSubmatch(css)
		if m == nil {
			t.Fatalf("no rule for %s", selector)
		}
		return m[1]
	}
	ring := ruleBody(".gyst-list > li > a.gyst-row:focus-visible")
	for _, want := range []string{"outline: 2px solid var(--gyst-blue)", "outline-offset: -2px"} {
		if !strings.Contains(ring, want) {
			t.Fatalf("row focus ring missing %q: %s", want, ring)
		}
	}
	first := ruleBody(".gyst-list > li:first-child > a.gyst-row:focus-visible")
	last := ruleBody(".gyst-list > li:last-child > a.gyst-row:focus-visible")
	for _, want := range []string{"border-top-left-radius: calc(var(--gyst-radius-md) - 1px)", "border-top-right-radius: calc(var(--gyst-radius-md) - 1px)"} {
		if !strings.Contains(first, want) {
			t.Fatalf("first row missing %q", want)
		}
	}
	for _, want := range []string{"border-bottom-left-radius: calc(var(--gyst-radius-md) - 1px)", "border-bottom-right-radius: calc(var(--gyst-radius-md) - 1px)"} {
		if !strings.Contains(last, want) {
			t.Fatalf("last row missing %q", want)
		}
	}
	// Rest and hover must stay unchanged: radius only under :focus-visible.
	if strings.Contains(ruleBody("a.gyst-row:hover"), "radius") {
		t.Fatal("hover rule must not change radius")
	}
}
