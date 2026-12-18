package panicsafe

import (
	"errors"
	"strings"
	"testing"
)

const marker = "PLANTED-MARKER-9f3a"

type fieldStruct struct{ Secret string }

// capture runs f and returns Describe's answer for the panic f raises.
func capture(f func()) (typ, at string) {
	defer func() {
		r := recover()
		typ, at = Describe(r)
	}()
	f()
	return
}

func TestDescribeTypeAndPlaceNeverValue(t *testing.T) {
	var nilMap map[string]int
	idx := 5
	cases := map[string]struct {
		f       func()
		wantTyp string
	}{
		"string":     {func() { panic(marker) }, "string"},
		"error":      {func() { panic(errors.New(marker)) }, "*errors.errorString"},
		"struct":     {func() { panic(fieldStruct{Secret: marker}) }, "panicsafe.fieldStruct"},
		"nil map":    {func() { nilMap["a"] = 1 }, "runtime.plainError"},
		"index":      {func() { _ = []int{1}[idx] }, "runtime.boundsError"},
		"panic(nil)": {func() { panic(nil) }, "*runtime.PanicNilError"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			typ, at := capture(c.f)
			if name == "nil map" {
				// runtime wraps this one differently across Go versions; only the shape matters.
				if !strings.HasPrefix(typ, "runtime.") {
					t.Fatalf("type = %q", typ)
				}
			} else if typ != c.wantTyp {
				t.Fatalf("type = %q, want %q", typ, c.wantTyp)
			}
			if !strings.Contains(at, "panicsafe_test.go:") || !strings.Contains(at, "panicsafe.") {
				t.Fatalf("at = %q, want the panicking test line", at)
			}
			if strings.Contains(typ+at, marker) {
				t.Fatalf("value leaked: %q %q", typ, at)
			}
		})
	}
}
