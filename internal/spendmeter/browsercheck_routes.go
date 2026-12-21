//go:build browsercheck

package spendmeter

import (
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
)

// Browser-check meter routes (GYST-305). Compiled only with -tags browsercheck,
// which the Dockerfile, Makefile, compose file and CI never use. The adapter's
// browser-check hook (internal/healthcoach/anthropic_browsercheck.go) sends to
// a loopback fake; without a route for it the meter refuses that send as
// ErrNotRecognised and AI screens cannot be browser-tested. Nothing else in the
// meter changes: body allowlist, header allowlist, price table, worst-case
// reservation, gate and settlement all still run on a loopback send.
const browsercheckEnv = "GYST_BROWSERCHECK_ANTHROPIC_URL"

// Same anchored shape as the adapter's check. The port range is checked here
// as well because a route for port 0 or 65536 can never be the fake.
var loopbackURL = regexp.MustCompile(`^http://127\.0\.0\.1:([0-9]{1,5})/$`)

var browsercheckRoutes []Route

// LoopbackRoutes returns exactly the two loopback routes for raw, or an error
// when raw is anything but http://127.0.0.1:<port>/ with port 1-65535. The two
// routes are the Messages route and the beta=true route the Coach tool loop
// uses. The real provider routes are left out on purpose: a tagged build in
// browser-check mode must not be able to spend real money.
func LoopbackRoutes(raw string) ([]Route, error) {
	m := loopbackURL.FindStringSubmatch(raw)
	if m == nil {
		return nil, fmt.Errorf("%s must be http://127.0.0.1:<port>/ with a port from 1 to 65535", browsercheckEnv)
	}
	if port, err := strconv.Atoi(m[1]); err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("%s must be http://127.0.0.1:<port>/ with a port from 1 to 65535", browsercheckEnv)
	}
	host := "127.0.0.1:" + m[1]
	return []Route{
		{Provider: "anthropic", Scheme: "http", Host: host, Path: "/v1/messages"},
		{Provider: "anthropic", Scheme: "http", Host: host, Path: "/v1/messages", Query: "beta=true"},
	}, nil
}

// loadRoutes is init's decision, separate from the environment so tests can
// drive it. Unset gives nil, never an empty slice: an empty non-nil slice
// would make match() refuse every send, nil keeps DefaultRoutes.
func loadRoutes(raw string, set bool) ([]Route, error) {
	if !set {
		return nil, nil
	}
	return LoopbackRoutes(raw)
}

// BrowsercheckRoutes returns a copy, so a caller cannot widen the list.
func BrowsercheckRoutes() []Route {
	if browsercheckRoutes == nil {
		return nil
	}
	return append([]Route(nil), browsercheckRoutes...)
}

func init() {
	raw, set := os.LookupEnv(browsercheckEnv)
	routes, err := loadRoutes(raw, set)
	if err != nil {
		// Fixed message naming only the variable: the value is never echoed.
		panic(err.Error())
	}
	browsercheckRoutes = routes
	if set {
		// Fixed line, loopback host only: a tagged build must never be
		// mistaken for a production one.
		log.Printf("browsercheck build: spend meter routes limited to %s", routes[0].Host)
	}
}
