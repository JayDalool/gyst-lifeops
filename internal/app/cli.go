package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/handlers"
)

func Run() {
	// The subcommand is checked before any flag is defined: `lifeops backup`,
	// `lifeops config` and `lifeops passwordhash` take their own flag sets, and the server's
	// flags are not valid for them.
	// help and version come first: no config, data directory or boot code may run (GYST-318).
	if cmd := infoCommand(os.Args); cmd != "" {
		runInfo(os.Stdout, cmd)
		return
	}
	if backupRequested(os.Args) {
		runBackupAndExit()
		return
	}
	if foodsRequested(os.Args) {
		runFoodsAndExit()
		return
	}
	if jobsRequested(os.Args) {
		runJobsAndExit()
		return
	}
	if healthcheckRequested(os.Args) {
		runHealthcheckAndExit()
		return
	}
	if configRequested(os.Args) {
		runConfigAndExit()
		return
	}
	if passwordHashRequested(os.Args) {
		runPasswordHashAndExit()
		return
	}
	if credentialsRequested(os.Args) {
		runCredentialsAndExit()
		return
	}
	if tzinfoRequested(os.Args) {
		runTzinfoAndExit()
		return
	}

	// One JSON line per event on stdout (GYST-VN-015). Setting the default also
	// routes the remaining log.Printf lines through the same handler, so the
	// whole process logs one format. Only the server path is switched; backup
	// and passwordhash keep their plain output.
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	// The legacy -passwordhash flag needs no server settings, so it runs
	// before config.Load reads any variable or secret file.
	if passwordHashFlagRequested(os.Args[1:]) {
		runPasswordHashAndExit()
		return
	}

	getenv, readFile := config.OS()
	cfg, err := config.Load(os.Args[1:], getenv, readFile)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "usage: lifeops [-addr] [-db] [-migrations] [-seed-file] [-templates] [-static] [-seed]")
			fmt.Fprintln(os.Stderr, "       lifeops config | backup | foods | jobs | healthcheck | passwordhash | credentials")
			return
		}
		// Named errors only: they never contain a secret value.
		log.Fatalf("configuration error: %v", err)
	}

	for _, line := range cfg.Summary() {
		log.Printf("config: %s", line)
	}

	lifeOps, err := New(cfg)
	if err != nil {
		// GYST-111: log.Fatal goes through the default slog handler at INFO, so
		// a startup failure such as an unwritable data directory read like an
		// ordinary event. It is logged at ERROR before the same exit 1.
		slog.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}
	defer lifeOps.Close()

	log.Printf("LifeOps Tracker running at http://localhost%s", cfg.Addr)
	server, recovery := newServers(cfg, lifeOps.Handler)
	if err := listenStartServe(lifeOps, server, recovery); err != nil {
		log.Fatal(err)
	}
}

// newServers builds the normal server and, only with sign-in off, the recovery
// server (GYST-230). Both run the same handler; the recovery one marks every
// connection it accepts, so the handler knows which listener a request came in
// on without trusting any header. Sign-in on: recovery is nil.
func newServers(cfg Config, handler http.Handler) (server, recovery *http.Server) {
	// Timeouts bound slow or stalled clients. Photo upload (up to 8 MB over a
	// mobile link) plus one vision call (75 s) is the longest request, so the
	// read and write budgets are sized for it; headers must arrive quickly.
	build := func(addr string) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       2 * time.Minute,
			WriteTimeout:      4 * time.Minute,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    64 << 10,
		}
	}
	server = build(cfg.Addr)
	if cfg.AuthDisabled {
		recovery = build(cfg.RecoveryAddr)
		recovery.BaseContext = func(net.Listener) context.Context {
			return handlers.WithRecoveryListener(context.Background())
		}
	}
	return server, recovery
}

// listenStartServe binds the port first, starts the job lanes second and
// serves third (GYST-200 N12): a port that is already in use must not leave a
// second process sending beside the first.
func listenStartServe(a *App, server *http.Server, recovery ...*http.Server) error {
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	var extra []net.Listener
	for _, r := range recovery {
		if r == nil {
			continue
		}
		l, err := net.Listen("tcp", r.Addr)
		if err != nil {
			listener.Close()
			return err
		}
		extra = append(extra, l)
		// startLoop gives the goroutine the same panic rule as every other one
		// (TestEveryGoStatementIsGuarded); the group is local because the process
		// ends when the main server stops.
		startLoop(context.Background(), &sync.WaitGroup{}, slog.Default(), "recovery-listener", func(context.Context) {
			if err := r.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("recovery listener: %v", err)
			}
		})
	}
	if err := a.Start(context.Background()); err != nil {
		listener.Close()
		for _, l := range extra {
			l.Close()
		}
		return err
	}
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
