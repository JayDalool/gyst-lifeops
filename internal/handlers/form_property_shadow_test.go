package handlers

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A form control named "method" or "action" shadows form.method / form.action
// (the property returns the control, not the attribute). The Settings prayer
// form has a select named "method", so reading form.method threw on save.
// Scripts must use getAttribute. Vendored libraries are not ours to scan.
func TestChartScriptsDoNotReadShadowableFormProperties(t *testing.T) {
	settings, err := os.ReadFile("../../web/templates/settings.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(settings), `<select name="method">`) {
		t.Fatal("fixture assumption changed: settings form no longer has a field named method; update this test")
	}
	read := regexp.MustCompile(`\b[A-Za-z_]*[fF]orm\.(method|action)\b\s*(?:[^=\s]|==|$|\)|\|)`)
	assign := regexp.MustCompile(`\b[A-Za-z_]*[fF]orm\.(method|action)\s*=[^=]`)
	files, err := filepath.Glob("../../web/static/js/*.js")
	if err != nil || len(files) == 0 {
		t.Fatalf("no scripts found: %v", err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if assign.MatchString(line) {
				continue // writing a property on a form we just created is safe
			}
			if read.MatchString(line) {
				t.Errorf("%s:%d reads a shadowable form property; use getAttribute: %s", filepath.Base(file), i+1, strings.TrimSpace(line))
			}
		}
	}
	charts, _ := os.ReadFile("../../web/static/js/charts.js")
	if !strings.Contains(string(charts), `form.getAttribute("method")`) {
		t.Error("charts.js scroll memory must read the method via getAttribute")
	}
}
