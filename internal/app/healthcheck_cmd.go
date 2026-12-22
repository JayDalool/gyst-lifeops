package app

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"lifeops-tracker/internal/config"
)

const (
	healthcheckTimeout = 3 * time.Second
)

// healthcheckRequested reports whether the process was invoked as
// `lifeops healthcheck`. Only the first argument counts.
func healthcheckRequested(args []string) bool {
	return len(args) > 1 && args[1] == "healthcheck"
}

// healthcheckTarget is the loopback /healthz address of this container's
// server, on the port the server itself would listen on (config.ListenPort).
func healthcheckTarget(getenv func(string) string) (string, error) {
	port, err := config.ListenPort(getenv)
	if err != nil {
		return "", err
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/healthz", nil
}

// RunHealthcheck GETs /healthz and returns nil only for HTTP 200. It opens no
// database, reads only PORT from the environment (and only when -url is
// omitted) and never prints the response body. Redirects
// are not followed. It exists because the runtime image has no curl or wget.
func RunHealthcheck(args []string) error { return runHealthcheck(args, os.Getenv) }

func runHealthcheck(args []string, getenv func(string) string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	url := fs.String("url", "", "healthz URL to probe (default: loopback on PORT)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *url == "" {
		target, err := healthcheckTarget(getenv)
		if err != nil {
			return err
		}
		*url = target
	}
	client := &http.Client{
		Timeout: healthcheckTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(*url)
	if err != nil {
		return errors.New("healthz request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned status %d", resp.StatusCode)
	}
	return nil
}

func runHealthcheckAndExit() {
	err := RunHealthcheck(os.Args[2:])
	switch {
	case err == nil:
		return
	case errors.Is(err, flag.ErrHelp):
		return
	default:
		fmt.Fprintf(os.Stderr, "unhealthy: %v\n", err)
		os.Exit(1)
	}
}
