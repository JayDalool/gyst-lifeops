// Package panicsafe describes a recovered panic without its value (GYST-218).
//
// A panic value can hold anything a request carried: a form field, a query, a
// token inside an error text. So the log gets the value's type and the code
// place only, never the value itself.
package panicsafe

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Describe returns the type of the recovered value v and the place the panic
// came from as "pkg.Func file.go:line". It never formats v. Call it from the
// deferred function that called recover, while the panicking stack is still
// live: it looks for the runtime.gopanic frame and takes the first frame after
// it that is not runtime code.
func Describe(v any) (typ, at string) {
	typ = fmt.Sprintf("%T", v)
	pcs := make([]uintptr, 64)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	seenPanic := false
	for {
		f, more := frames.Next()
		switch {
		case !seenPanic:
			seenPanic = f.Function == "runtime.gopanic"
		case !strings.HasPrefix(f.Function, "runtime.") && !strings.HasPrefix(f.Function, "internal/runtime/"):
			fn := f.Function
			if i := strings.LastIndex(fn, "/"); i >= 0 {
				fn = fn[i+1:]
			}
			return typ, fn + " " + filepath.Base(f.File) + ":" + strconv.Itoa(f.Line)
		}
		if !more {
			return typ, "unknown"
		}
	}
}
