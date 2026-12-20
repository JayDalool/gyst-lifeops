// Command leakscan reads a text file (a ticket, plan, handoff or test log) or
// stdin and exits 1 when it holds a planted fictional secret or key-shaped
// text. It prints the class, the form and the position, never the value
// (GYST-201 S1). A dev tool: it is not part of the image.
package main

import (
	"fmt"
	"io"
	"os"

	"lifeops-tracker/internal/leakscan"
)

const maxBytes = 64 << 20

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, out, errw io.Writer) int {
	var r io.Reader = stdin
	name := "stdin"
	if len(args) > 1 {
		fmt.Fprintln(errw, "usage: leakscan [file]")
		return 2
	}
	if len(args) == 1 {
		f, err := os.Open(args[0])
		if err != nil {
			fmt.Fprintln(errw, "leakscan: can't open the file")
			return 2
		}
		defer f.Close()
		r, name = f, "file"
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		fmt.Fprintln(errw, "leakscan: can't read the input, or it is over 64 MB")
		return 2
	}
	// A run that read nothing proves nothing: it fails (a fixture relies on it).
	if len(data) == 0 {
		fmt.Fprintln(errw, "leakscan: read 0 bytes")
		return 2
	}
	findings := leakscan.New(leakscan.Planted()).Scan(name, data)
	findings = append(findings, leakscan.ShapeFindings(name, data)...)
	for _, f := range findings {
		fmt.Fprintln(out, f.String())
	}
	if len(findings) > 0 {
		return 1
	}
	fmt.Fprintln(out, "leakscan: clean")
	return 0
}
