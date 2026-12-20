package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/leakscan"
)

func TestExitCodes(t *testing.T) {
	planted := leakscan.Planted()[0].Value
	for name, tc := range map[string]struct {
		in   string
		want int
	}{
		"clean":   {"a plain ticket note with GYST-201 and sha 3949809", 0},
		"planted": {"handoff: used " + planted, 1},
		"shape":   {"log: sk-ant-" + strings.Repeat("a1B2", 8), 1},
		"empty":   {"", 2},
	} {
		var out, errw bytes.Buffer
		got := run(nil, strings.NewReader(tc.in), &out, &errw)
		if got != tc.want {
			t.Errorf("%s: exit %d want %d", name, got, tc.want)
		}
		if strings.Contains(out.String()+errw.String(), planted) {
			t.Errorf("%s: output holds the value", name)
		}
	}
	// A file argument, and a missing file.
	p := filepath.Join(t.TempDir(), "note.txt")
	os.WriteFile(p, []byte("x "+planted), 0o600)
	var out, errw bytes.Buffer
	if got := run([]string{p}, nil, &out, &errw); got != 1 {
		t.Errorf("file: exit %d", got)
	}
	if got := run([]string{p + ".none"}, nil, &out, &errw); got != 2 {
		t.Errorf("missing file: exit %d", got)
	}
}
