package app

import (
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
)

// infoCommand returns "help" or "version" when the process was invoked as
// `lifeops help` or `lifeops version`, else "". Only the first argument counts.
func infoCommand(args []string) string {
	if len(args) > 1 && (args[1] == "help" || args[1] == "version") {
		return args[1]
	}
	return ""
}

const usageText = `usage: lifeops [-addr] [-db] [-migrations] [-seed-file] [-templates] [-static] [-seed]
       lifeops config | backup | foods | jobs | healthcheck | passwordhash | credentials | tzinfo
       lifeops help | version
`

// runInfo prints the text for help or version. It must stay free of config,
// data directory, database and boot code (GYST-318): both commands are run
// inside live containers where a boot would log config lines and prune.
func runInfo(out io.Writer, cmd string) {
	if cmd == "help" {
		fmt.Fprint(out, usageText)
		return
	}
	revision := "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				revision = s.Value
			}
		}
	}
	fmt.Fprintf(out, "lifeops (revision %s, %s)\n", revision, runtime.Version())
}
