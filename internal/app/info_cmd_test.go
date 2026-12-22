package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInfoCommand(t *testing.T) {
	for arg, want := range map[string]string{"help": "help", "version": "version"} {
		if got := infoCommand([]string{"lifeops", arg}); got != want {
			t.Fatalf("%s: got %q", arg, got)
		}
	}
	for _, args := range [][]string{nil, {"lifeops"}, {"lifeops", "backup"}, {"lifeops", "-addr", "help"}} {
		if infoCommand(args) != "" {
			t.Fatalf("%v must not match", args)
		}
	}
}

func TestRunInfoText(t *testing.T) {
	var out bytes.Buffer
	runInfo(&out, "help")
	if !strings.HasPrefix(out.String(), "usage: lifeops") {
		t.Fatalf("help text: %q", out.String())
	}
	out.Reset()
	runInfo(&out, "version")
	if !strings.HasPrefix(out.String(), "lifeops (revision ") {
		t.Fatalf("version text: %q", out.String())
	}
}

// Re-runs the test binary as `lifeops <cmd>` with the data directory pointed
// at a path that does not exist, and checks that nothing is created there.
func TestHelpAndVersionDoNotBoot(t *testing.T) {
	if os.Getenv("GYST_318_CHILD") == "1" {
		os.Args = []string{"lifeops", os.Getenv("GYST_318_CMD")}
		Run()
		os.Exit(0)
	}
	for _, cmd := range []string{"help", "version"} {
		t.Run(cmd, func(t *testing.T) {
			missing := filepath.Join(t.TempDir(), "no-such-data-dir")
			c := exec.Command(os.Args[0], "-test.run=^TestHelpAndVersionDoNotBoot$")
			c.Env = append(os.Environ(),
				"GYST_318_CHILD=1", "GYST_318_CMD="+cmd,
				"GYST_DB_PATH="+filepath.Join(missing, "lifeops.db"),
				"GYST_DATA_DIR="+missing, "DB_PATH="+filepath.Join(missing, "lifeops.db"))
			var stdout, stderr bytes.Buffer
			c.Stdout, c.Stderr = &stdout, &stderr
			if err := c.Run(); err != nil {
				t.Fatalf("exit not 0: %v\n%s", err, stderr.String())
			}
			if stdout.Len() == 0 {
				t.Fatal("no text printed")
			}
			for _, bad := range []string{"config:", "Application timezone", "prune", "running at"} {
				if strings.Contains(stdout.String()+stderr.String(), bad) {
					t.Fatalf("boot output %q seen:\n%s%s", bad, stdout.String(), stderr.String())
				}
			}
			if _, err := os.Stat(missing); !os.IsNotExist(err) {
				t.Fatalf("data dir was created or touched: %v", err)
			}
		})
	}
}
